package members_test

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/members"
)

// An invite dated before its inviter was a member does not count and is not stored.
func TestEarlyInvitesAreNotStored(t *testing.T) {
	root, a := newEthKey(t), newEthKey(t)
	m := openMembers(t, t.TempDir()+"/m.json", []string{root.addr}, nil)
	now := time.Now().Unix()
	if !m.Add(root.invite(a.addr, now-100)) {
		t.Fatal("add")
	}
	n := 0
	for i := range 200 {
		if m.Add(a.invite(fmt.Sprintf("0x%040x", i+1), 1)) {
			n++
		}
	}
	batch := []members.Item{}
	for i := range 200 {
		batch = append(batch, a.invite(fmt.Sprintf("0x%040x", i+1000), 1))
	}
	nb := 0
	for _, ok := range m.AddBatch(batch) {
		if ok {
			nb++
		}
	}
	if n > 10 || nb > 10 {
		t.Fatalf("%d early invites stored one by one, %d in a batch; set has %d members", n, nb, len(m.Compute().Member))
	}
}

// Random items one by one, in batches and after a reload.
func TestRandomHistories(t *testing.T) {
	for seed := range int64(25) {
		r := rand.New(rand.NewSource(seed))
		keys := make([]ethKey, 7)
		for i := range keys {
			keys[i] = newEthKey(t)
		}
		served := map[string]bool{keys[1].addr: true}
		open := func() *members.Members {
			return openMembers(t, t.TempDir()+"/m.json", []string{keys[0].addr}, func() map[string]bool { return served })
		}
		x, y := open(), open()
		for range 12 {
			var items []members.Item
			for range 1 + r.Intn(8) {
				f, to := keys[r.Intn(7)], keys[1+r.Intn(6)]
				if r.Intn(25) == 0 {
					items = append(items, keys[0].revoke(to.addr, int64(r.Intn(40))))
				} else if f.addr != to.addr {
					items = append(items, f.invite(to.addr, int64(r.Intn(40))))
				}
			}
			prev := x.Compute()
			rev := false
			for _, it := range items {
				if x.Add(it) && it.Revoke != nil {
					rev = true
				}
			}
			cur := x.Compute()
			for k := range prev.Member {
				if !rev && !cur.Member[k] {
					t.Fatalf("seed %d: an invite removed a member", seed)
				}
			}
			y.AddBatch(items)
			for _, m := range []*members.Members{x, y} {
				s := m.Compute()
				for k, u := range s.Used {
					if l := s.InviteLimit(k); l >= 0 && u > l {
						t.Fatal("over limit")
					}
				}
				z := open()
				z.AddBatch(m.Items())
				zs := z.Compute()
				if len(zs.Member) != len(s.Member) {
					t.Fatalf("seed %d: replay %d members, live %d", seed, len(zs.Member), len(s.Member))
				}
				for k := range s.Member {
					if !zs.Member[k] || zs.InvitedBy[k] != s.InvitedBy[k] {
						t.Fatalf("seed %d: replay differs", seed)
					}
				}
			}
		}
	}
}
