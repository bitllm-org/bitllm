package node

import (
	"errors"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/aci"
)

// TestUncheckedTEEIsAskedAgainSoon: a report whose platform Intel could not be
// asked about is not good for the hour a checked one is.
func TestUncheckedTEEIsAskedAgainSoon(t *testing.T) {
	now := time.Now()
	key := func(tcb string) teeKey {
		return teeKey{v: &aci.Verified{TCB: tcb, NotAfter: now.Add(24 * time.Hour)}, when: now}
	}
	for tcb, use := range map[string]time.Duration{aci.TCBUpToDate: teeRecheck, aci.TCBUnchecked: teeUnchecked, "": teeUnchecked} {
		if k := key(tcb); !k.fresh(now.Add(use-time.Second)) || k.fresh(now.Add(use)) {
			t.Errorf("tcb %q is not used for %v", tcb, use)
		}
	}
}

// TestRefusedTEEIsNotShownAsVerified: once a server's next report is refused,
// GET /status says so for what was sealed through it, and for nothing else.
func TestRefusedTEEIsNotShownAsVerified(t *testing.T) {
	n := &Node{}
	now := time.Now()
	a, b := randomPeer(t), randomPeer(t)
	v := &aci.Verified{TCB: aci.TCBUpToDate, NotAfter: now.Add(24 * time.Hour)}
	n.noteTEE("tee/one", teeKey{v: v, when: now, p: a})
	n.noteTEE("tee/two", teeKey{v: v, when: now, p: b})
	n.refuseTEE(teeKey{err: errors.New("revoked"), when: now, p: a})
	one, two := n.teeStatus()["tee/one"].(map[string]any), n.teeStatus()["tee/two"].(map[string]any)
	if one["verified"] != false || one["refused"] != "revoked" || two["verified"] != true || two["refused"] != nil {
		t.Fatalf("one: %v\ntwo: %v", one, two)
	}
	// A report that verifies again puts it right.
	n.noteTEE("tee/one", teeKey{v: v, when: now, p: a})
	if one := n.teeStatus()["tee/one"].(map[string]any); one["verified"] != true || one["refused"] != nil {
		t.Fatalf("after a good report: %v", one)
	}
}
