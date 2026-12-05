package call

import (
	"os"
	"time"
	"wacalls/internal/voip/core"
	"wacalls/internal/voip/media"
	"wacalls/internal/voip/transport"
	"wacalls/internal/voip/wanode"
)

func (m *CallManager) initCodec() {
	if m.codec != nil {
		return
	}
	codec, err := media.NewMLowCodec(media.DefaultCodecOptions)
	if err != nil {
		m.log.Warn("MLow codec unavailable — call will run signaling-only (no audio)", "err", err)
		return
	}
	m.codec = codec
}

func (m *CallManager) FeedCapturedPCM(data []float32) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.codec == nil || m.rtpSession == nil || m.srtpSession == nil || !m.relay.HasConnection() {
		return
	}
	m.lastCaptureAt = time.Now()
	frameSize := m.codec.FrameSize()
	if m.encodeBuf == nil {
		m.encodeBuf = make([]float32, frameSize)
		m.encodeBufPos = 0
	}

	offset := 0
	for offset < len(data) {
		toCopy := min(len(data)-offset, frameSize-m.encodeBufPos)
		copy(m.encodeBuf[m.encodeBufPos:], data[offset:offset+toCopy])
		m.encodeBufPos += toCopy
		offset += toCopy
		if m.encodeBufPos < frameSize {
			break
		}
		frame := make([]float32, frameSize)
		copy(frame, m.encodeBuf)
		m.encodeBufPos = 0

		opus, err := m.codec.Encode(frame)
		if err != nil {
			m.log.Debug("encode error", "err", err)
			continue
		}
		m.sendOpusFrameLocked(opus)
	}
}

func (m *CallManager) sendOpusFrameLocked(opus []byte) {
	if m.rtpSession == nil || m.srtpSession == nil {
		return
	}
	marker := !m.firstPacketSent
	pkt := m.rtpSession.CreatePacketWithDuration(opus, m.codec.FrameSize(), marker)
	if m.debeEnabled {
		pkt.Header.Extension = true
		pkt.Header.ExtensionProfile = 0xbede
		pkt.Header.ExtensionData = nil
	}
	m.firstPacketSent = true

	srtp, err := m.srtpSession.Protect(pkt)
	if err != nil {
		m.log.Debug("srtp protect error", "err", err)
		return
	}
	m.relay.Broadcast(srtp)
}

func (m *CallManager) startSilenceKeepaliveLocked() {
	if m.keepaliveStop != nil || m.codec == nil {
		return
	}
	stop := make(chan struct{})
	m.keepaliveStop = stop
	frameSize := m.codec.FrameSize()
	go func() {
		ticker := time.NewTicker(60 * time.Millisecond)
		defer ticker.Stop()
		silence := make([]float32, frameSize)
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				m.mu.Lock()
				ready := m.codec != nil && m.rtpSession != nil && m.srtpSession != nil && m.relay.HasConnection()
				idle := time.Since(m.lastCaptureAt) > 120*time.Millisecond
				if ready && idle {
					if opus, err := m.codec.Encode(silence); err == nil {
						m.sendOpusFrameLocked(opus)
					}
				}
				m.mu.Unlock()
			}
		}
	}()
}

func (m *CallManager) onRelayData(data []byte) {
	if transport.IsStunPacket(data) {
		return
	}
	if rtpDebug && len(data) >= 12 {
		m.log.Info("rtp-in", "pt", data[1]&0x7f, "m", data[1]>>7, "seq", uint16(data[2])<<8|uint16(data[3]),
			"ts", uint32(data[4])<<24|uint32(data[5])<<16|uint32(data[6])<<8|uint32(data[7]),
			"ssrc", uint32(data[8])<<24|uint32(data[9])<<16|uint32(data[10])<<8|uint32(data[11]),
			"len", len(data), "x", (data[0]>>4)&1, "cc", data[0]&0xf, "self", m.selfSsrc)
	}
	if !transport.IsRtpPacket(data) {
		return
	}
	if len(data) < 12 {
		return
	}
	pt := data[1] & 0x7f
	if pt != core.PayloadTypeWhatsAppOpus {
		return
	}

	m.mu.Lock()
	if m.srtpSession == nil || m.codec == nil {
		m.mu.Unlock()
		return
	}
	ssrc := uint32(data[8])<<24 | uint32(data[9])<<16 | uint32(data[10])<<8 | uint32(data[11])
	if ssrc == m.selfSsrc {
		m.mu.Unlock()
		return
	}
	if !m.actualPeerSet {
		m.actualPeerSet = true
		m.matchPeerDeviceBySsrcLocked(ssrc)
		// Cora: quem liga não recebe o accept, então o keepalive de silêncio
		// nunca começava e o servidor derrubava a chamada (reason=timeout)
		// depois de ~30 s sem pacote nosso. Começa no primeiro pacote do outro lado.
		m.startSilenceKeepaliveLocked()
		if !containsSsrc(m.peerSsrcs, ssrc) {
			m.peerSsrcs = []uint32{ssrc}
			m.relay.SetSubscriptionSsrc(ssrc)
			go m.relay.ResendSubscriptions()
		}
	}
	// Cora: o relay entrega fluxos de outros aparelhos da chamada (por exemplo
	// outro aparelho vinculado do mesmo número). Decifrar um deles avança o ROC
	// do contexto de recepção com o seq alheio e embaralha o áudio do aparelho
	// que atendeu. Só passa o SSRC do aparelho que atendeu.
	if !containsSsrc(m.peerSsrcs, ssrc) {
		m.mu.Unlock()
		return
	}
	srtp := m.srtpSession
	codec := m.codec
	m.mu.Unlock()

	if rtpDebug {
		m.log.Info("rtp-auth", "seq", uint16(data[2])<<8|uint16(data[3]), "ok", srtp.AuthOK(data))
	}
	pkt, err := srtp.Unprotect(data)
	if err != nil {
		m.log.Debug("srtp unprotect error", "err", err)
		return
	}
	if len(pkt.Payload) == 0 {
		return
	}
	if m.isDuplicate(ssrc, pkt.Header.SequenceNumber) {
		return
	}
	pcm, err := codec.Decode(pkt.Payload)
	if err != nil {
		return
	}
	pcm = media.NormalizeFrame(pcm, codec.FrameSize())
	if m.OnPeerAudio != nil {
		m.OnPeerAudio(pcm)
	}
}

// isDuplicate (Cora) diz se o pacote (ssrc, seq) já foi decodificado.
func (m *CallManager) isDuplicate(ssrc uint32, seq uint16) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ssrc != m.seenSSRC {
		m.seenSSRC = ssrc
		m.seenN = 0
	}
	n := min(m.seenN, len(m.seenSeq))
	for i := 0; i < n; i++ {
		if m.seenSeq[i] == seq {
			return true
		}
	}
	m.seenSeq[m.seenN%len(m.seenSeq)] = seq
	m.seenN++
	return false
}

var rtpDebug = os.Getenv("WACALLS_DEBUG_RTP") == "1"

// matchPeerDeviceBySsrcLocked (Cora): o SSRC do outro lado é derivado do JID do
// aparelho dele. Quando quem atende é um aparelho vinculado (":2", não o
// celular ":0") e o "accept" não chega a quem ligou, a chave de recepção sai
// errada e o áudio vira lixo. Aqui descobrimos o aparelho pelo SSRC e
// refazemos a chave.
func (m *CallManager) matchPeerDeviceBySsrcLocked(ssrc uint32) {
	call := m.currentCall
	if call == nil || call.RelayData == nil || m.acceptedByJid != "" {
		return
	}
	ourBase := wanode.CleanJID(m.ownCredJid())
	for _, p := range call.RelayData.ParticipantJids {
		if wanode.CleanJID(p) == ourBase {
			continue
		}
		dev := ensureDeviceJid(p)
		if media.GenerateSecureSsrc(call.CallID, dev, 0) == ssrc {
			m.log.Info("peer device matched by ssrc", "device", dev, "ssrc", ssrc)
			m.acceptedByJid = dev
			if call.EncryptionKey != nil {
				m.initSrtpKeysLocked()
			}
			return
		}
	}
	m.log.Warn("peer ssrc matches no participant device", "ssrc", ssrc)
}
