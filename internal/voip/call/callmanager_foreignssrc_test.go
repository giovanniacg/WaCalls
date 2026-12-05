package call

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	waBinary "go.mau.fi/whatsmeow/binary"
	"go.mau.fi/whatsmeow/types"

	"wacalls/internal/voip/core"
	"wacalls/internal/voip/media"
	"wacalls/internal/voip/transport"
)

type fakeCodec struct{ got [][]byte }

func (c *fakeCodec) Encode([]float32) ([]byte, error) { return nil, nil }
func (c *fakeCodec) Decode(f []byte) ([]float32, error) {
	c.got = append(c.got, append([]byte(nil), f...))
	return make([]float32, 320), nil
}
func (c *fakeCodec) FrameSize() int  { return 320 }
func (c *fakeCodec) SampleRate() int { return 16000 }
func (c *fakeCodec) Close()          {}

type nopRelay struct{}

func (nopRelay) SetSsrc(uint32)                          {}
func (nopRelay) SetSubscriptionSsrc(uint32)              {}
func (nopRelay) SetOnConnected(func(string, int))        {}
func (nopRelay) SetOnReceive(func([]byte))               {}
func (nopRelay) ResendSubscriptions()                    {}
func (nopRelay) ConfigureRelays([]transport.RelayConfig) {}
func (nopRelay) Broadcast([]byte)                        {}
func (nopRelay) HasConnection() bool                     { return true }
func (nopRelay) ConnectedCount() int                     { return 1 }
func (nopRelay) Cleanup()                                {}

func km(b byte) core.SrtpKeyingMaterial {
	return core.SrtpKeyingMaterial{MasterKey: bytes.Repeat([]byte{b}, 16), MasterSalt: bytes.Repeat([]byte{b + 1}, 14)}
}

func srtpPacket(t *testing.T, key core.SrtpKeyingMaterial, ssrc uint32, seq uint16, payload []byte) []byte {
	t.Helper()
	s, err := media.NewSrtpSession(key, key, core.SRTPSendAuthTagLen, core.SRTPRecvAuthTagLen)
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.Protect(&media.RtpPacket{Header: media.NewRtpHeader(core.PayloadTypeWhatsAppOpus, seq, 1000, ssrc), Payload: payload})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// Um fluxo de outro aparelho (seq ~59000) intercalado com o do aparelho que
// atendeu (seq ~10) não pode chegar ao decodificador nem bagunçar o ROC.
func TestForeignSsrcIsDroppedAndDoesNotCorruptRecv(t *testing.T) {
	peerKey := km(1)
	recv, _ := media.NewSrtpSession(km(9), peerKey, core.SRTPSendAuthTagLen, core.SRTPRecvAuthTagLen)
	codec := &fakeCodec{}
	m := &CallManager{log: slog.Default(), srtpSession: recv, codec: codec, relay: nopRelay{},
		selfSsrc: 7, peerSsrcs: []uint32{100}, actualPeerSet: true}

	want := [][]byte{}
	for i := uint16(0); i < 5; i++ {
		m.onRelayData(srtpPacket(t, km(5), 200, 59000+i, []byte("alheio")))
		p := []byte{byte('a' + i), 1, 2, 3}
		want = append(want, p)
		m.onRelayData(srtpPacket(t, peerKey, 100, 10+i, p))
	}
	if len(codec.got) != len(want) {
		t.Fatalf("decodificou %d pacotes, queria %d (só os do aparelho que atendeu)", len(codec.got), len(want))
	}
	for i := range want {
		if !bytes.Equal(codec.got[i], want[i]) {
			t.Fatalf("pacote %d decifrado errado: %x, queria %x", i, codec.got[i], want[i])
		}
	}
}

// Chamada recebida que outro aparelho do mesmo número atendeu: esta sessão
// encerra e não entra na mídia.
func TestIncomingCallAcceptedElsewhereEndsSession(t *testing.T) {
	m := &CallManager{log: slog.Default(), relay: nopRelay{}}
	c := NewIncomingCall("CID", "peer@lid", "creator@lid", "", core.CallMediaTypeAudio)
	_ = c.ApplyTransition(Transition{Type: TransitionOfferReceived})
	m.currentCall = c
	ended := false
	m.OnEnded = func(*CallInfo) { ended = true }
	node := &waBinary.Node{Tag: "call", Attrs: waBinary.Attrs{"from": types.NewJID("1", types.HiddenUserServer)},
		Content: []waBinary.Node{{Tag: "accept", Attrs: waBinary.Attrs{"call-id": "CID"}}}}
	m.HandleCallAccept(context.Background(), node, types.NewJID("1", types.HiddenUserServer))
	if !ended || !c.IsEnded() {
		t.Fatalf("sessão devia encerrar, estado %s", c.StateData.State)
	}
}
