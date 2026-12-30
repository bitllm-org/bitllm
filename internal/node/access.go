package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bitllm-org/bitllm/internal/account"
	"github.com/bitllm-org/bitllm/internal/members"
	"github.com/bitllm-org/bitllm/internal/protocol"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
)

// memberSet returns the current member set, recomputed at most every 10 s.
func (n *Node) memberSet() *members.MemberSet {
	n.accessMu.Lock()
	defer n.accessMu.Unlock()
	if n.access != nil && time.Since(n.accessAt) < 10*time.Second {
		return n.access
	}
	n.access, n.accessAt = n.members.Compute(), time.Now()
	return n.access
}

// invalidateMembers reacts to a membership change: it drops the cached sets and
// files each claim again by whether its owner is a member now.
func (n *Node) invalidateMembers() {
	n.dropCachedSets()
	n.claims.Reevaluate()
}

func (n *Node) dropCachedSets() {
	n.accessMu.Lock()
	n.access = nil
	n.accessMu.Unlock()
	n.servedMu.Lock()
	n.servedEver, n.servedRecent = nil, nil
	n.servedMu.Unlock()
}

// servedSets are the accounts owning a node that has a public receipt as server,
// which is what the 10-invite limit reads. Every node must reach the same member
// set from the same facts, so this takes any valid receipt.
func (n *Node) servedSets() map[string]bool {
	n.servedMu.Lock()
	defer n.servedMu.Unlock()
	if n.servedEver != nil && time.Since(n.servedAt) < 10*time.Second {
		return n.servedEver
	}
	ever := map[string]bool{}
	for s := range n.receipts.ServersSince(0) {
		if c, ok := n.claims.Get(s); ok {
			ever[c.Owner] = true
		}
	}
	n.servedEver, n.servedAt = ever, time.Now()
	return ever
}

// contributors are the accounts this node has its own proof about: one of their
// nodes did a paid job we asked for, in the contributor window. It decides who
// skips this server's quota, and nothing here feeds the member set. A node that
// has never been a client sees no contributors.
func (n *Node) contributors() map[string]bool {
	n.servedMu.Lock()
	defer n.servedMu.Unlock()
	if n.servedRecent != nil && time.Since(n.recentAt) < 10*time.Second {
		return n.servedRecent
	}
	recent := map[string]bool{}
	for s := range n.receipts.Proven(time.Now().Add(-members.ContributorWindow).Unix()) {
		if c, ok := n.claims.Get(s); ok {
			recent[c.Owner] = true
		}
	}
	n.servedRecent, n.recentAt = recent, time.Now()
	return recent
}

// accountOf is the account that owns node p, or "".
func (n *Node) accountOf(p peer.ID) string {
	if c, ok := n.claims.Get(p.String()); ok {
		return c.Owner
	}
	return ""
}

// The three access rules, as the server applies them to a request from remote.
const (
	msgBusy       = "busy"
	msgProbation  = ": this server limits a new node for its first hours here; it speeds up after a few hours of normal use. Members and contributors are not limited"
	msgQueueFull  = "busy: the queue for this server is full right now. Another server may still answer; retry in a moment"
	msgNotAllowed = "not allowed: this server serves only the peers its owner listed with --allow"
	msgDenied     = "not allowed: this server declines requests from this peer"
	msgUninvited  = "busy: this server serves uninvited nodes only when it is idle. Ask a member for an invite (bitllm invite), then link this node to your account"
	// A server whose owner only sells, or only serves members. Both
	// are final for this server: see notAllowed.
	msgPaidOnly    = "not allowed: this server is paid only"
	msgMembersOnly = "not allowed: this server serves only invited nodes. Ask a member for an invite (bitllm invite), then link this node to your account"

	msgPoolSpent  = "this server's free capacity for today is used up. Try again after 00:00 UTC"
	msgQuotaSpent = "daily free quota on this server used up (its owner set one). Another server may still answer; sharing a model removes the limit, or try again after 00:00 UTC"
)

// ticket is a taken serving slot and what the job will be charged to.
type ticket struct {
	peer      peer.ID
	key       string    // daily quota key, "" when not counted (paid peers, contributors, no limit)
	limit     int64     // daily limit for key, 0 = none
	reserved  int64     // credits held against limit until the job ends
	open      bool      // an uninvited node served because the server is --open
	late      bool      // a newcomer served without room in the pool: still counted in it
	throttle  bool      // holds one of the shared throttled slots
	probation bool      // the peer is on probation: credits count toward graduation
	overQuota bool      // past its daily quota, served on spare slots (--spare-over-quota)
	start     time.Time // when the job took its slot, for the service-time average

	// An open job is also charged to the shared pool every uninvited node
	// draws on, so the pool bounds the server however many ids ask.
	poolLimit    int64
	poolReserved int64
}

const openPool = "open-pool" // quota key shared by all uninvited nodes on an open server

// admission is a taken slot, or a place in the queue.
type admission struct {
	t ticket
	w *waiter // set when the request is queued
}

// openSlots is how many slots uninvited nodes may hold at once on an open
// server, so members and contributors always find room.
func (n *Node) openSlots() int32 {
	if n.cfg.OpenSlots > 0 {
		return int32(min(n.cfg.OpenSlots, n.cfg.Concurrency))
	}
	return int32(max(1, n.cfg.Concurrency/2))
}

// refusals counts why this server said no, for GET /status and GET /queue.
// It is a small diagnostic, not policy: nothing reads it to decide anything.
type refusals struct {
	busy, queue, quota, allow, deny, throttled, probation, overQuota atomic.Int64
}

func (r *refusals) snapshot() map[string]int64 {
	return map[string]int64{
		"busy":      r.busy.Load(),
		"queue":     r.queue.Load(),
		"quota":     r.quota.Load(),
		"allow":     r.allow.Load(),
		"deny":      r.deny.Load(),
		"throttled": r.throttled.Load(),
		"probation": r.probation.Load(),
		"overquota": r.overQuota.Load(), // admitted past quota on spare slots, not a refusal
	}
}

// notAllowedText is the refusal for a peer the owner did not list.
func notAllowedText(remote peer.ID) string {
	return fmt.Sprintf("%s. Your node is %s; send that id to the owner to be added", msgNotAllowed, remote)
}

// sellsOnly reports whether the owner sells this server's tokens and gives
// members no more than a token allowance either.
func (n *Node) sellsOnly() bool {
	return len(n.cfg.PaidPeers) > 0 && n.cfg.FreeDaily > 0 && n.cfg.FreeDaily < protocol.MinFree
}

// soldNote says where this server's tokens are sold, when its owner lets the
// pool in: the next step for a node that is refused because it does not pay.
func (n *Node) soldNote() string {
	pool, err := peer.Decode(protocol.PoolNode)
	are := "are"
	switch {
	case err != nil || n.cfg.Deny[pool]:
		return ""
	case n.cfg.PaidPeers[pool]:
	case n.cfg.Allow[pool]:
		are = "may be" // the owner let it in, and did not say that it pays
	default:
		return ""
	}
	return ". Its tokens " + are + " sold at " + protocol.PoolURL + " (GET /v1/models there lists the prices)"
}

// admit takes a serving slot for remote, or queues it, or says why not. The
// caller must call done when the job ends, and must watch a.w.ready when a
// waiter is returned.
//
// amount is the worst case the job may cost in credits, reserved against the
// daily quota until it ends.
func (n *Node) admit(remote peer.ID, model string, now time.Time, wait time.Duration, amount int64) (status int, msg string, a admission) {
	return n.admitWithAddr(remote, "", model, now, wait, amount)
}

func (n *Node) admitWithAddr(remote peer.ID, addr, model string, now time.Time, wait time.Duration, amount int64) (status int, msg string, a admission) {
	if n.cfg.Deny[remote] {
		n.refused.deny.Add(1)
		return 403, msgDenied, a
	}
	if e, ok := n.fileDenial(remote, addr); ok {
		n.refused.deny.Add(1)
		return 403, denyMsg(e), a
	}
	if len(n.cfg.Allow) > 0 && !n.cfg.Allow[remote] {
		n.refused.allow.Add(1)
		return 403, notAllowedText(remote) + n.soldNote(), a
	}
	account := n.accountOf(remote)
	member, contributor := true, false
	if n.members.Enabled() {
		ms := n.memberSet()
		member = account != "" && ms.Member[account]
		contributor = member && n.contributors()[account]
	}
	if len(n.cfg.Allow) > 0 {
		member = true // the owner's list replaces the invite rule on this server
	}
	// A peer that pays for its jobs is outside all free limits.
	paid := n.cfg.PaidPeers[remote]
	// An open server serves uninvited nodes on spare slots, while the shared
	// pool for all of them lasts. Peer ids are free, so the per-node quota
	// alone would not bound it.
	open := !member && !paid && n.cfg.Open && n.quota.Room(openPool, n.cfg.OpenDaily, now) > 0
	thRule, throttled := n.fileThrottled(remote, addr)
	newcomer, probation := false, false
	// Only on an open server: a closed one serves uninvited nodes when it is idle,
	// new or not, and the spare slots of a probation would be more than that.
	if !throttled && !member && !paid && n.cfg.Open && n.cfg.Probation > 0 && n.onProbation(remote, now) {
		newcomer = true
		// Once the pool is used up it is idle-only, like any uninvited node. Credits
		// that running jobs only hold may come back, and do not count as used.
		if open || n.quota.Used(openPool, now) < n.cfg.OpenDaily {
			throttled, probation = true, true
			thRule = throttleRule{slots: 2, daily: n.cfg.FreeDaily}
			n.refused.probation.Add(1)
		}
	}
	class := classMember
	switch {
	case throttled:
		class = classThrottled
	case paid:
		class = classPaid
	case contributor:
		class = classContributor
	case member:
		class = classMember
	case open:
		class = classOpen
	default:
		class = classIdle
	}
	// What the job is charged to. A paid peer and a contributor are
	// never charged; an uninvited node on an open server shares one pool; anyone else pays
	// against their account, or its node id when it has none. A throttled
	// peer is always charged per node against its reduced daily cap.
	t := ticket{peer: remote, open: open, throttle: class == classThrottled, probation: newcomer,
		late: newcomer && !open, limit: n.cfg.FreeDaily, poolLimit: n.cfg.OpenDaily, start: now}
	isNew := !member && n.seen != nil && n.seen.isNew(remote, now)
	if isNew {
		// A node id costs nothing, so a new one gets less until it has been
		// around a day.
		t.limit = n.cfg.NewDaily
	}
	if !member && !paid && n.cfg.OpenDailyHard && !open {
		// The pool is spent: on this server that means no more today, not
		// "only when idle". A server that is not --open has no such pool: it
		// never serves uninvited nodes, today or tomorrow.
		n.refused.quota.Add(1)
		switch {
		case n.cfg.Open:
		case n.sellsOnly():
			return 403, n.quotaMsg(msgPaidOnly + n.soldNote()), a
		default:
			return 403, n.quotaMsg(msgMembersOnly + n.soldNote()), a
		}
		return 429, n.quotaMsg(msgPoolSpent), a
	}
	peerCap := int32(0)
	peerQueueCap := maxPerPeerQueue
	switch {
	case throttled:
		t.key = "node:" + remote.String()
		t.limit = thRule.daily
		if t.limit <= 0 {
			t.limit = defaultThrottleDaily(n.cfg.FreeDaily)
		}
		if isNew && !paid && (probation || thRule.daily <= 0) { // the stricter of the two, unless the owner's line names one
			t.limit = min(t.limit, n.cfg.NewDaily)
		}
		peerCap = min(max(thRule.slots, 1), n.perPeerSlots())
		peerQueueCap = 1
		if probation {
			peerQueueCap = 4 // agent clients send several requests at once
		}
	case class == classPaid:
		peerQueueCap = maxQueue // one paid peer is many customers
	case class == classContributor:
	case class == classOpen:
		// Charged per node as well as to the shared pool, so one id cannot
		// use the pool more than its own daily share.
		t.key = "node:" + remote.String()
	default:
		t.key = account
		if t.key == "" || !member {
			t.key = "node:" + remote.String()
		}
	}
	// The job reserves its worst case now, whether it runs at once or waits,
	// so parallel jobs cannot both pass the same remaining quota, and a
	// queued job cannot start on quota another job already took.
	reserved, ok := n.quota.Take(t.key, amount, t.limit, now)
	if !ok && !throttled && !newcomer && n.cfg.SpareOverQuota && class != classContributor && class != classPaid {
		// Past its daily quota, but the quota is there so one node cannot
		// crowd out others, not to leave the server idle: serve it in the
		// throttled lane, which takes only spare slots and yields to anyone
		// waiting. Its credits still count, the shared pool is not charged.
		class, open = classThrottled, false
		t.throttle, t.open, t.overQuota = true, false, true
		// Spare slots bound it (all but the reserve), not the lane cap or a
		// per-peer cap meant for farms; it queues like a normal peer.
		peerCap = n.perPeerSlots()
		peerQueueCap = maxPerPeerQueue
		reserved, ok = 0, true
		n.refused.overQuota.Add(1)
	}
	if !ok {
		n.refused.quota.Add(1)
		if throttled {
			n.refused.throttled.Add(1)
		}
		if n.sellsOnly() && t.limit < protocol.MinFree {
			return 403, n.quotaMsg(msgPaidOnly + n.soldNote()), a
		}
		return 429, n.quotaMsg(msgQuotaSpent), a
	}
	t.reserved = reserved
	if open {
		var room bool
		if t.poolReserved, room = n.quota.Take(openPool, amount, t.poolLimit, now); !room {
			// Another job took the last of the pool since the check above:
			// decide again, as for a request that came after it.
			n.quota.Drop(t.key, t.reserved, now)
			if probation {
				n.refused.probation.Add(-1) // it is counted again
			}
			return n.admitWithAddr(remote, addr, model, now, wait, amount)
		}
	}
	n.qmu.Lock()
	// Grant whoever already waits and fits, so a new request cannot take
	// the slot a queued one was about to get. After this no waiter fits.
	n.dispatchLocked()
	if n.tryTakeLocked(remote, class, open, t.overQuota, peerCap) {
		n.qmu.Unlock()
		return 0, "", admission{t: t}
	}
	if wait <= 0 {
		spent := open && n.openInflight.Load() >= n.openSlots()
		n.qmu.Unlock()
		n.quota.Drop(t.key, t.reserved, now)
		if open {
			n.quota.Drop(openPool, t.poolReserved, now)
		}
		n.refused.busy.Add(1)
		if throttled {
			n.refused.throttled.Add(1)
		}
		if class == classIdle || spent {
			return 429, msgUninvited, a
		}
		if probation {
			return 429, msgBusy + msgProbation, a
		}
		return 429, msgBusy, a
	}
	w := &waiter{peer: remote, model: model, class: class, at: now,
		key: t.key, limit: t.limit, amount: amount, open: open, pool: t.poolLimit,
		acct: account, maxSlots: peerCap, over: t.overQuota, late: t.late, maxQ: peerQueueCap, ready: make(chan struct{})}
	w.t = t
	victim := n.evictForLocked(w)
	if !n.enqueueLocked(w) {
		n.qmu.Unlock()
		n.quota.Drop(t.key, t.reserved, now)
		if open {
			n.quota.Drop(openPool, t.poolReserved, now)
		}
		n.refused.queue.Add(1)
		if throttled {
			n.refused.throttled.Add(1)
		}
		return 429, msgQueueFull, a
	}
	n.dispatchLocked()
	n.qmu.Unlock()
	if victim != nil {
		n.dropReservation(victim, now)
		n.refused.queue.Add(1)
		if victim.class == classThrottled {
			n.refused.throttled.Add(1)
		}
	}
	return 202, "", admission{w: w}
}

// done releases a ticket's slot, settles its quota reservation and charges
// the credits the job used.
func (n *Node) done(t ticket, credits int64, now time.Time) {
	// The pool first: what waiting newcomers may use depends on it.
	if t.open {
		n.quota.Settle(openPool, t.poolReserved, credits, now)
	} else if t.late && credits > 0 {
		n.quota.Settle(openPool, 0, credits, now)
	}
	n.qmu.Lock()
	n.releaseLocked(t)
	// Dispatch before unlocking: otherwise the slot is free but unclaimed
	// for a moment, and a new request could take it ahead of a waiter.
	n.dispatchLocked()
	n.qmu.Unlock()
	if t.probation && credits > 0 {
		n.repCharge(t.peer, credits, now)
	}
	if credits > 0 { // a job that served nothing says nothing about the wait
		if d := now.Sub(t.start); d > 0 {
			if cur := n.svc.Load(); cur > 0 {
				n.svc.Store((cur*3 + d.Nanoseconds()) / 4)
			} else {
				n.svc.Store(d.Nanoseconds())
			}
		}
	}
	n.quota.Settle(t.key, t.reserved, credits, now)
}

// notAllowed reports whether a peer refused us for good: its owner serves
// only an allow list we are not on. Asking it again will not help.
func notAllowed(status int, msg string) bool {
	return status == 403 && (strings.HasPrefix(msg, msgNotAllowed) || strings.HasPrefix(msg, msgDenied) ||
		strings.HasPrefix(msg, msgPaidOnly) || strings.HasPrefix(msg, msgMembersOnly))
}

// isBusy reports whether a refusal is temporary, worth waiting out.
func isBusy(status int, msg string) bool {
	return status == 429 && strings.HasPrefix(msg, msgBusy)
}

func (n *Node) readMembers(ctx context.Context, sub *pubsub.Subscription) {
	for {
		msg, err := sub.Next(ctx)
		if err != nil {
			return
		}
		var it members.Item
		if json.Unmarshal(msg.Data, &it) == nil && n.members.Add(it) {
			n.invalidateMembers()
		}
	}
}

// publishMember stores an invite or revocation and gossips it.
func (n *Node) publishMember(it members.Item) bool {
	if !n.members.Add(it) {
		return false
	}
	n.invalidateMembers()
	b, _ := json.Marshal(it)
	n.memTop.Publish(context.Background(), b)
	// Gossip sent before the mesh has formed is lost; say it once more.
	time.AfterFunc(5*time.Second, func() { n.memTop.Publish(context.Background(), b) })
	return true
}

// MemberInfo is what the dashboard shows about an account.
type MemberInfo struct {
	Enabled      bool   `json:"enabled"`
	Account      string `json:"account,omitempty"`
	Member       bool   `json:"member"`
	Root         bool   `json:"root"`
	Contributor  bool   `json:"contributor"` // its node did a paid job for this node lately, so this node exempts it from quota
	InvitedBy    string `json:"invited_by,omitempty"`
	InvitesUsed  int    `json:"invites_used"`
	InvitesLimit int    `json:"invites_limit"` // -1: unlimited
	Members      int    `json:"members"`
}

func (n *Node) memberInfo(acct string) MemberInfo {
	ms := n.memberSet()
	info := MemberInfo{Enabled: n.members.Enabled(), Account: acct, Members: len(ms.Member)}
	if acct == "" {
		return info
	}
	info.Member = ms.Member[acct]
	info.Root = ms.IsRoot(acct)
	info.Contributor = n.contributors()[acct]
	if inv := ms.InvitedBy[acct]; inv != "" {
		info.InvitedBy = account.ChecksumAddress(inv)
	}
	info.InvitesUsed = ms.Used[acct]
	info.InvitesLimit = ms.InviteLimit(acct)
	return info
}

func (n *Node) membersMe(w http.ResponseWriter, r *http.Request) {
	json.NewEncoder(w).Encode(n.memberInfo(n.accountOf(n.host.ID())))
}

// membersPost accepts a signed invite or revocation (from the CLI) and gossips it.
func (n *Node) membersPost(w http.ResponseWriter, r *http.Request) {
	var it members.Item
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&it); err != nil {
		jsonErr(w, 400, "bad json")
		return
	}
	if err := account.SignatureShapeError(sigOf(it)); err != nil {
		jsonErr(w, 400, err.Error())
		return
	}
	if err := n.members.Check(it); err != nil {
		jsonErr(w, 400, err.Error())
		return
	}
	if !n.publishMember(it) {
		jsonErr(w, 400, "already known")
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func sigOf(it members.Item) string {
	switch {
	case it.Invite != nil:
		return it.Invite.Sig
	case it.Revoke != nil:
		return it.Revoke.Sig
	}
	return ""
}

// membersList shows every member with who invited it and how much its nodes
// served lately by the public receipts, so a root can spot a receipt farm and
// revoke it. Sharer and Jobs7d are those public, self-reported facts. Contributor
// is this node's own proof, so it differs from node to node.
func (n *Node) membersList(w http.ResponseWriter, r *http.Request) {
	ms := n.memberSet()
	contributors := n.contributors()
	since := time.Now().Add(-members.ContributorWindow).Unix()
	jobs := n.receipts.JobsSince(since)
	perAccount := map[string]int{}
	for node, j := range jobs {
		if c, ok := n.claims.Get(node); ok {
			perAccount[c.Owner] += j
		}
	}
	type row struct {
		Account     string `json:"account"`
		InvitedBy   string `json:"invited_by,omitempty"`
		Root        bool   `json:"root,omitempty"`
		Sharer      bool   `json:"sharer"`
		Contributor bool   `json:"contributor"`
		Invited     int    `json:"invited"`
		Jobs7d      int    `json:"jobs_7d"`
	}
	out := []row{}
	for a := range ms.Member {
		rw := row{Account: account.ChecksumAddress(a), Root: ms.IsRoot(a), Sharer: ms.Sharers[a],
			Contributor: contributors[a], Invited: ms.Used[a], Jobs7d: perAccount[a]}
		if inv := ms.InvitedBy[a]; inv != "" {
			rw.InvitedBy = account.ChecksumAddress(inv)
		}
		out = append(out, rw)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Jobs7d > out[j].Jobs7d })
	json.NewEncoder(w).Encode(out)
}

// quotaMsg is a quota refusal with the owner's --quota-note, if any.
func (n *Node) quotaMsg(msg string) string {
	if n.cfg.QuotaNote == "" {
		return msg
	}
	return msg + ". " + n.cfg.QuotaNote
}
