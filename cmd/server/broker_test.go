package main

import "testing"

func ownerPtr(s string) *string { return &s }

func TestOwnerActiveCall(t *testing.T) {
	b := NewBroker()
	b.upsertCall(CallRecord{SessionID: "s1", CallID: "c1", Owner: ownerPtr("op-A"), Status: StatusConnected})
	b.upsertCall(CallRecord{SessionID: "s1", CallID: "c2", Owner: ownerPtr("op-B"), Status: StatusRinging})

	if _, got := b.ownerActiveCall("op-A"); got != "c1" {
		t.Fatalf("op-A should own c1, got %q", got)
	}
	if _, got := b.ownerActiveCall("op-C"); got != "" {
		t.Fatalf("op-C owns nothing, got %q", got)
	}
	if _, got := b.ownerActiveCall(""); got != "" {
		t.Fatalf("empty owner must return empty, got %q", got)
	}

	b.endCall("s1", "c1", "done")
	if _, got := b.ownerActiveCall("op-A"); got != "" {
		t.Fatalf("op-A's call ended, expected empty, got %q", got)
	}
}

func TestSameCallIDInTwoSessions(t *testing.T) {
	for _, calleeFirst := range []bool{false, true} {
		b := NewBroker()
		caller := CallRecord{SessionID: "caller", CallID: "c9", Owner: ownerPtr("op-A"), Status: StatusRinging}
		callee := CallRecord{SessionID: "callee", CallID: "c9", Status: StatusRinging}
		if calleeFirst {
			b.upsertCall(callee)
			b.upsertCall(caller)
		} else {
			b.upsertCall(caller)
			b.upsertCall(callee)
		}
		if c, ok := b.getCall("caller", "c9"); !ok || c.Owner == nil || *c.Owner != "op-A" {
			t.Fatalf("calleeFirst=%v: caller record lost its owner: %+v", calleeFirst, c)
		}
		if sid, got := b.ownerActiveCall("op-A"); sid != "caller" || got != "c9" {
			t.Fatalf("calleeFirst=%v: op-A should own caller/c9, got %q/%q", calleeFirst, sid, got)
		}
		if !b.setOwner("callee", "c9", "op-B") {
			t.Fatalf("calleeFirst=%v: callee could not claim its own record", calleeFirst)
		}
		b.endCall("callee", "c9", "cancelled")
		if _, ok := b.getCall("caller", "c9"); !ok {
			t.Fatalf("calleeFirst=%v: the session that only rang ended the caller's call", calleeFirst)
		}
		b.endCall("caller", "c9", "user_ended")
		if _, ok := b.getCall("caller", "c9"); ok {
			t.Fatalf("calleeFirst=%v: caller did not end its call", calleeFirst)
		}
	}
}
