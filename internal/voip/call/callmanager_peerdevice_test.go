package call

import (
	"log/slog"
	"testing"

	"go.mau.fi/whatsmeow/types"

	"wacalls/internal/voip/core"
	"wacalls/internal/voip/media"
)

// ownSock implements only the identity methods; any other call panics.
type ownSock struct {
	core.VoipSocket
	lid types.JID
}

func (s ownSock) OwnLID() types.JID { return s.lid }
func (s ownSock) OwnPN() types.JID  { return types.EmptyJID }

func TestSameDeviceTreatsMissingDeviceAsPhone(t *testing.T) {
	phone := types.NewJID("111", types.DefaultUserServer) // String() omits ":0"
	cases := []struct {
		stored string
		want   bool
	}{
		{"111:0@s.whatsapp.net", true},
		{"111@s.whatsapp.net", true},
		{"111:2@s.whatsapp.net", false},
		{"222:0@s.whatsapp.net", false},
		{"111:0@lid", false},
		{"not a jid", false},
	}
	for _, c := range cases {
		if got := sameDevice(phone, c.stored); got != c.want {
			t.Errorf("sameDevice(%s, %q) = %v, want %v", phone, c.stored, got, c.want)
		}
	}
}

func TestIsDuplicateDropsRepeatsAndResetsOnNewSsrc(t *testing.T) {
	m := &CallManager{log: slog.Default()}
	if m.isDuplicate(1, 10) {
		t.Fatal("first packet reported as duplicate")
	}
	if !m.isDuplicate(1, 10) {
		t.Fatal("repeated packet not reported as duplicate")
	}
	if m.isDuplicate(1, 11) {
		t.Fatal("new seq reported as duplicate")
	}
	if m.isDuplicate(2, 10) {
		t.Fatal("same seq on a new ssrc reported as duplicate")
	}
	// The window holds the last len(seenSeq) packets; older ones age out.
	for i := uint16(100); i < 100+uint16(len(m.seenSeq)); i++ {
		m.isDuplicate(2, i)
	}
	if m.isDuplicate(2, 10) {
		t.Fatal("seq older than the window reported as duplicate")
	}
}

// The device that answered one call must not leak into the next one:
// matchPeerDeviceBySsrcLocked and the terminate filter both require an
// empty acceptedByJid until the new call is answered. (StartCall and
// HandleCallOffer also reset it; covering them needs a full socket stub.)
func TestPerCallStateIsResetBetweenCalls(t *testing.T) {
	m := NewCallManager(ownSock{}, slog.Default())
	m.acceptedByJid = "111:2@lid"
	m.isDuplicate(7, 1)

	m.cleanupMedia()
	if m.acceptedByJid != "" || m.seenN != 0 || m.seenSSRC != 0 {
		t.Fatalf("cleanupMedia left state: accepted=%q seenN=%d seenSSRC=%d", m.acceptedByJid, m.seenN, m.seenSSRC)
	}
}

func TestMatchPeerDeviceBySsrcPicksLinkedDevice(t *testing.T) {
	our := types.NewADJID("999", 0, 0)
	our.Server = types.HiddenUserServer
	m := &CallManager{log: slog.Default(), sock: ownSock{lid: our}}
	call := NewOutgoingCall("CID", "111@lid", "999@lid", core.CallMediaTypeAudio)
	call.RelayData = &core.RelayData{ParticipantJids: []string{"999:0@lid", "111@lid", "111:2@lid"}}
	m.currentCall = call

	ssrc := media.GenerateSecureSsrc("CID", "111:2@lid", 0)
	m.matchPeerDeviceBySsrcLocked(ssrc)
	if m.acceptedByJid != "111:2@lid" {
		t.Fatalf("acceptedByJid = %q, want 111:2@lid", m.acceptedByJid)
	}

	// The phone answering is stored as ":0" and must still match its
	// terminate, whose JID String() has no device part.
	m.acceptedByJid = ""
	m.matchPeerDeviceBySsrcLocked(media.GenerateSecureSsrc("CID", "111:0@lid", 0))
	phone := types.NewJID("111", types.HiddenUserServer)
	if !sameDevice(phone, m.acceptedByJid) {
		t.Fatalf("phone terminate %s would be ignored, acceptedByJid = %q", phone, m.acceptedByJid)
	}
}
