package call

import (
	"context"
	"fmt"
	"wacalls/internal/voip/core"
	"wacalls/internal/voip/media"
	"wacalls/internal/voip/signaling"
	"wacalls/internal/voip/wanode"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"
)

func (m *CallManager) HandleCallOffer(ctx context.Context, node *waBinary.Node, peerJid types.JID) {
	info := signaling.ExtractNodeInfo(node)
	if info == nil {
		return
	}
	callID := info.CallID
	creator := wanode.AttrString(info.InnerNode.Attrs, "call-creator")
	if creator == "" {
		creator = peerJid.String()
	}
	isVideo := hasChildTag(info.InnerNode, "video")

	callKey, err := signaling.DecryptCallKeyInNode(ctx, m.sock, info.InnerNode, peerJid)
	if err != nil {
		m.log.Error("offer decrypt call key", "err", err)
	}
	relays := signaling.ExtractRelayEndpoints(info.InnerNode)
	var structured *signaling.ParsedRelayAck
	if len(relays) == 0 {
		// The offer may carry relays in the structured <relay><te2> form (the
		// same encoding acks use) rather than as <relay ip=.. token=..>
		// attributes. ExtractRelayEndpoints only reads the attribute form, so
		// fall back to the structured parser before giving up.
		if parsed := signaling.ParseRelayFromAck(info.InnerNode); len(parsed.Relays) > 0 {
			relays = parsed.Relays
			structured = &parsed
			m.log.Info("offer relays parsed via structured (te2) format", "call_id", callID, "relays", len(relays))
		}
	}
	// Diagnostic: show the offer's child structure so we can see whether relays
	// are present (and in which form) or genuinely arrive later.
	m.log.Debug("offer inner node structure", "call_id", callID, "children", childTagSummary(info.InnerNode))

	mediaType := core.CallMediaTypeAudio
	if isVideo {
		mediaType = core.CallMediaTypeVideo
	}

	m.mu.Lock()
	call := NewIncomingCall(callID, peerJid.String(), creator, "", mediaType)
	if callKey != nil {
		call.EncryptionKey = callKey
	}
	if len(relays) > 0 {
		rd := &core.RelayData{Endpoints: relays}
		if structured != nil {
			// Carry the full structured data so SRTP/SSRC setup has participants.
			rd.ParticipantJids = structured.ParticipantJids
			rd.UUID = structured.UUID
			rd.SelfPid = structured.SelfPid
			rd.PeerPid = structured.PeerPid
			rd.HbhKey = structured.HbhKey
		}
		call.RelayData = rd
	}
	m.currentCall = call
	m.initialTransportSent = false

	selfJid := m.sock.OwnLID()
	sj := selfJid.String()
	if selfJid.IsEmpty() {
		sj = m.sock.OwnPN().String()
	}
	m.selfSsrc = media.GenerateSecureSsrc(callID, sj, 0)
	m.rtpSession = media.NewWhatsAppOpusSession(m.selfSsrc)
	m.peerSsrcs = []uint32{media.GenerateSecureSsrc(callID, peerJid.String(), 0)}
	m.initCodec()
	m.mu.Unlock()

	preaccept := signaling.BuildPreacceptStanza(peerJid, callID, wanode.MustJID(creator))
	if err := m.sock.SendNode(ctx, preaccept); err != nil {
		m.log.Error("send preaccept", "err", err)
	}

	if m.OnIncoming != nil {
		m.OnIncoming(call)
	}
	m.mu.Lock()
	m.emitState()
	m.mu.Unlock()
	m.log.Info("incoming call", "call_id", callID, "peer", peerJid.String(), "video", isVideo, "relays", len(relays))
}

func (m *CallManager) HandleCallAccept(ctx context.Context, node *waBinary.Node, peerJid types.JID) {
	m.mu.Lock()
	call := m.currentCall
	m.mu.Unlock()
	if call == nil {
		return
	}
	info := signaling.ExtractNodeInfo(node)
	if info == nil {
		return
	}

	// Cora: chamada recebida que esta sessão não atendeu. O accept veio de
	// outro aparelho do mesmo número (o celular, por exemplo). Seguir aqui
	// faria esta sessão entrar na mídia e mandar áudio próprio, que embaralha
	// a recepção de quem ligou. Sai da chamada sem mandar nada.
	if !call.IsInitiator() {
		m.mu.Lock()
		if call.StateData.State != core.CallStateIncomingRinging {
			m.mu.Unlock()
			return
		}
		m.log.Info("call answered on another device", "call_id", call.CallID, "from", peerJid.String())
		_ = call.ApplyTransition(Transition{Type: TransitionTerminated, Reason: core.EndCallReasonCancelled})
		ended := call
		m.emitState()
		m.mu.Unlock()
		if m.OnEnded != nil {
			m.OnEnded(ended)
		}
		m.cleanupMedia()
		return
	}

	if signaling.NeedsDecryption(info.Tag) {
		if peerKey, err := signaling.DecryptCallKeyInNode(ctx, m.sock, info.InnerNode, peerJid); err == nil && peerKey != nil {
			m.mu.Lock()
			if call.EncryptionKey != nil && !equalBytes(call.EncryptionKey, peerKey) {
				m.reinitSrtpLocked(peerKey, peerJid)
			}
			m.mu.Unlock()
		}
	}

	m.mu.Lock()
	_ = call.ApplyTransition(Transition{Type: TransitionRemoteAccepted})
	m.emitState()
	m.acceptedByJid = peerJid.String()
	if m.peerSsrcs == nil || !m.actualPeerSet {
		peerDeviceJid := ensureDeviceJid(peerJid.String())
		m.peerSsrcs = []uint32{media.GenerateSecureSsrc(call.CallID, peerDeviceJid, 0)}
	}
	m.relay.SetSubscriptionSsrc(firstSsrc(m.peerSsrcs))
	m.initSrtpKeysLocked()
	hasConn := m.relay.HasConnection()
	relayData := call.RelayData
	m.mu.Unlock()

	m.log.Info("remote accepted call", "call_id", call.CallID, "peer", peerJid.String(),
		"relay_connected", hasConn, "relay_endpoints", relayEndpointCount(relayData))

	m.relay.ResendSubscriptions()

	callID := call.CallID
	creator := wanode.MustJID(call.CallCreator)
	transport := waBinary.Node{
		Tag:   "call",
		Attrs: waBinary.Attrs{"to": peerJid, "id": signaling.GenerateCallStanzaID()},
		Content: []waBinary.Node{{
			Tag: "transport",
			Attrs: waBinary.Attrs{
				"call-id": callID, "call-creator": creator,
				"transport-message-type": "1", "p2p-cand-round": "1",
			},
			Content: []waBinary.Node{{Tag: "net", Attrs: waBinary.Attrs{"medium": "2", "protocol": "0"}}},
		}},
	}
	_ = m.sock.SendNode(ctx, transport)
	_ = m.sock.SendNode(ctx, signaling.BuildMuteV2Stanza(peerJid, callID, creator, 0))
	m.sendRelayLatencyProbes(ctx, call, peerJid)
	if acceptMsgID := wanode.AttrString(node.Attrs, "id"); acceptMsgID != "" {
		ourJid := m.sock.OwnLID()
		if ourJid.IsEmpty() {
			ourJid = m.sock.OwnPN()
		}
		_ = m.sock.SendNode(ctx, signaling.BuildAcceptReceiptStanza(peerJid, acceptMsgID, callID, creator, ourJid))
	}

	if hasConn {
		m.mu.Lock()
		if err := call.ApplyTransition(Transition{Type: TransitionMediaConnected}); err == nil {
			m.emitState()
			m.startSilenceKeepaliveLocked()
			m.log.Info("call ACTIVE (media path established)", "call_id", call.CallID, "audio", m.codec != nil)
		}
		m.mu.Unlock()
	} else if relayData != nil {
		m.connectRelays(relayData.Endpoints)
	}
}

func (m *CallManager) HandleCallTransport(ctx context.Context, node *waBinary.Node, peerJid types.JID) {
	m.mu.Lock()
	call := m.currentCall
	m.mu.Unlock()
	if call == nil {
		return
	}
	info := signaling.ExtractNodeInfo(node)
	if info == nil {
		return
	}
	relays := signaling.ExtractRelayEndpoints(info.InnerNode)
	m.log.Info("call transport received", "call_id", call.CallID,
		"relays", len(relays), "already_connected", m.relay.HasConnection())
	if len(relays) > 0 && !m.relay.HasConnection() {
		m.mu.Lock()
		if call.RelayData == nil {
			call.RelayData = &core.RelayData{}
		}
		call.RelayData.Endpoints = relays
		m.mu.Unlock()
		m.connectRelays(relays)
	}
}

func (m *CallManager) HandleCallAck(ctx context.Context, node *waBinary.Node) {
	if t := wanode.AttrString(node.Attrs, "type"); t != "offer" {
		return
	}
	if e := wanode.AttrString(node.Attrs, "error"); e != "" {
		m.log.Error("offer ack error", "error", e)
		return
	}
	parsed := signaling.ParseRelayFromAck(node)
	m.log.Info("offer ack received", "relays", len(parsed.Relays), "participants", len(parsed.ParticipantJids))
	if len(parsed.Relays) == 0 {
		return
	}

	m.mu.Lock()
	call := m.currentCall
	if call == nil {
		m.mu.Unlock()
		return
	}
	call.RelayData = &core.RelayData{
		Endpoints:       parsed.Relays,
		ParticipantJids: parsed.ParticipantJids,
		UUID:            parsed.UUID,
		SelfPid:         parsed.SelfPid,
		PeerPid:         parsed.PeerPid,
		HbhKey:          parsed.HbhKey,
	}

	ourBase := wanode.CleanJID(m.ownCredJid())
	if len(parsed.ParticipantJids) > 0 {
		ourDeviceJid := ensureDeviceJid(findOurDevice(parsed.ParticipantJids, ourBase, m.ownCredJid()))
		newSelf := media.GenerateSecureSsrc(call.CallID, ourDeviceJid, 0)
		if newSelf != m.selfSsrc {
			m.selfSsrc = newSelf
			m.rtpSession = media.NewWhatsAppOpusSession(newSelf)
		}
		if peer := firstPeerDevice(parsed.ParticipantJids, ourBase); peer != "" {
			m.peerSsrcs = []uint32{media.GenerateSecureSsrc(call.CallID, ensureDeviceJid(peer), 0)}
		}
		if call.EncryptionKey != nil {
			m.initSrtpKeysLocked()
		}
	}
	isInitiator := call.IsInitiator()
	peer := wanode.MustJID(call.PeerJid)
	callID := call.CallID
	creator := wanode.MustJID(call.CallCreator)
	sendPreaccept := isInitiator && !m.outgoingPreacceptSent
	if sendPreaccept {
		m.outgoingPreacceptSent = true
	}
	endpoints := parsed.Relays
	m.mu.Unlock()

	if sendPreaccept {
		_ = m.sock.SendNode(ctx, signaling.BuildPreacceptStanza(peer, callID, creator))
	}
	m.connectRelays(endpoints)
}

func (m *CallManager) HandleCallTerminate(node *waBinary.Node) {
	m.mu.Lock()
	call := m.currentCall
	if call == nil {
		m.mu.Unlock()
		return
	}
	info := signaling.ExtractNodeInfo(node)
	reason := core.EndCallReasonUserEnded
	if info != nil {
		if r := wanode.AttrString(info.InnerNode.Attrs, "reason"); r != "" {
			reason = core.EndCallReason(r)
		}
	}
	// Cora: quem liga recebe terminate de todos os aparelhos do outro número.
	// Os que não atenderam (celular, relógio, Mac) seguem tocando e mandam
	// terminate reason=timeout ~45 s depois da oferta. Depois do accept, só o
	// aparelho que atendeu encerra a chamada.
	from := ""
	if f, ok := node.Attrs["from"].(types.JID); ok {
		from = f.String()
	}
	if call.IsInitiator() && m.acceptedByJid != "" && from != "" && from != m.acceptedByJid {
		m.mu.Unlock()
		m.log.Info("terminate from other device ignored", "call_id", call.CallID, "from", from, "accepted_by", m.acceptedByJid, "reason", string(reason))
		return
	}
	m.log.Info("call terminated by peer", "call_id", call.CallID, "reason", string(reason))
	_ = call.ApplyTransition(Transition{Type: TransitionTerminated, Reason: reason})
	ended := call
	m.emitState()
	m.mu.Unlock()

	if m.OnEnded != nil {
		m.OnEnded(ended)
	}
	m.cleanupMedia()
}

// Cora: eleição de relay. O WhatsApp de verdade troca <relaylatency> entre quem
// liga e quem atende (quem atende devolve cada sonda). Sem essa troca o
// servidor encerra a chamada por timeout em ~45 s (ver meowcaller onRelayLatency).

// HandleRelayLatency devolve as sondas de relaylatency recebidas numa chamada
// que esta sessão atendeu.
func (m *CallManager) HandleRelayLatency(ctx context.Context, node *waBinary.Node, from types.JID) {
	m.mu.Lock()
	call := m.currentCall
	m.mu.Unlock()
	if call == nil || call.IsInitiator() {
		return
	}
	info := signaling.ExtractNodeInfo(node)
	if info == nil || info.InnerNode == nil {
		return
	}
	creator := wanode.MustJID(call.CallCreator)
	n := 0
	for _, te := range wanode.NodeChildren(info.InnerNode) {
		if te.Tag != "te" {
			continue
		}
		resp := waBinary.Node{
			Tag:   "call",
			Attrs: waBinary.Attrs{"to": from, "id": signaling.GenerateCallStanzaID()},
			Content: []waBinary.Node{{
				Tag:   "relaylatency",
				Attrs: waBinary.Attrs{"call-id": call.CallID, "call-creator": creator},
				Content: []waBinary.Node{{
					Tag:     "te",
					Attrs:   waBinary.Attrs{"latency": wanode.AttrString(te.Attrs, "latency"), "relay_name": wanode.AttrString(te.Attrs, "relay_name")},
					Content: te.Content,
				}},
			}},
		}
		if err := m.sock.SendNode(ctx, resp); err != nil {
			m.log.Warn("relaylatency echo failed", "err", err)
			return
		}
		n++
	}
	m.log.Info("relaylatency echoed", "call_id", call.CallID, "to", from.String(), "probes", n)
}

// sendRelayLatencyProbes manda, de quem liga para o aparelho que atendeu, uma
// sonda <relaylatency> por relay conhecido.
func (m *CallManager) sendRelayLatencyProbes(ctx context.Context, call *CallInfo, to types.JID) {
	if call == nil || call.RelayData == nil {
		return
	}
	creator := wanode.MustJID(call.CallCreator)
	seen := map[string]bool{}
	n := 0
	for _, ep := range call.RelayData.Endpoints {
		if ep.RelayName == "" || seen[ep.RelayName] {
			continue
		}
		seen[ep.RelayName] = true
		lat := 30
		if ep.C2RRtt != nil {
			lat = *ep.C2RRtt
		}
		te := waBinary.Node{Tag: "te", Attrs: waBinary.Attrs{"latency": fmt.Sprintf("%d", 0x2000000+lat), "relay_name": ep.RelayName}}
		if len(ep.AddressBytes) > 0 {
			te.Content = ep.AddressBytes
		}
		node := waBinary.Node{
			Tag:   "call",
			Attrs: waBinary.Attrs{"to": to, "id": signaling.GenerateCallStanzaID()},
			Content: []waBinary.Node{{
				Tag:     "relaylatency",
				Attrs:   waBinary.Attrs{"call-id": call.CallID, "call-creator": creator},
				Content: []waBinary.Node{te},
			}},
		}
		if err := m.sock.SendNode(ctx, node); err == nil {
			n++
		}
	}
	m.log.Info("relaylatency probes sent", "call_id", call.CallID, "to", to.String(), "probes", n)
}
