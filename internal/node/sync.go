package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/bitllm-org/bitllm/internal/account"
	"github.com/bitllm-org/bitllm/internal/members"
	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/bitllm-org/bitllm/internal/receipts"
	"github.com/bitllm-org/bitllm/internal/store"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2pproto "github.com/libp2p/go-libp2p/core/protocol"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
)

// Limits on serving a sync, which any peer may ask for.
const (
	syncMaxActive    = 4                // syncs served at once
	syncMembersOnly  = 1                // of them kept for nodes of members
	syncPerAddr      = 1                // at once per public IPv4 address or IPv6 /64
	syncMinRate      = 16 << 10         // bytes/s a peer must read on average, past the first syncWriteStall
	syncPeerEvery    = time.Minute      // per peer, unless the last answer said more
	syncWriteStall   = 30 * time.Second // a peer must keep reading
	syncMaxDuration  = 5 * time.Minute  // and finish: a slow reader may not keep a slot
	syncMaxResponse  = 64 << 20         // bytes in one response
	syncMaxReceipts  = 20000            // receipts in one response
	syncRequestBytes = 4 << 10
	syncRequestWait  = 5 * time.Second
	syncMaxItem      = 256 << 10 // one line, as a client reads it
	syncGatePeers    = 4096      // peers the rate limit remembers
	syncMaxCursors   = 256       // seeds the client keeps a cursor for
	syncRecent       = 2000      // receipts a node that only uses the network starts with
)

// syncItem is one line of the sync stream: a receipt, a claim, a membership item
// or, on sync 2.0.0, the closing line.
type syncItem struct {
	receipts.SignedReceipt
	Claim  *account.Claim  `json:"claim,omitempty"`
	Invite *members.Invite `json:"invite,omitempty"`
	Revoke *members.Revoke `json:"revoke,omitempty"`
	syncEnd
}

// syncEnd closes a sync 2.0.0 response: where to continue, and whether to go on
// now. The cursor means nothing outside the store id it came with.
type syncEnd struct {
	Cursor  *int64 `json:"cursor,omitempty"`
	More    bool   `json:"more,omitempty"`
	StoreID string `json:"store_id,omitempty"`
	Recent  bool   `json:"recent,omitempty"` // older receipts were left out, as the request asked
}

// syncRequest opens a sync 2.0.0 stream. Recent, added in v0.8.16, is for a node
// that has no use for the whole history: with no cursor to continue from, it gets
// each server's earliest receipt and this many of the latest. An older seed
// ignores it and sends everything.
//
// All, added in v0.8.17, says that the node does need the whole history. Before
// that a node had no way to say so, and most that asked from the start only used
// the network: see syncWants.
type syncRequest struct {
	Since    int64  `json:"since"`
	CursorID string `json:"cursor_id"`
	Recent   int    `json:"recent,omitempty"`
	All      bool   `json:"all,omitempty"`
}

// recentMark ends the cursor id of a node that got recent receipts without asking
// for them. A client sends a cursor id back as it came, so the mark tells us later
// that the rest is missing, in case the node has begun to serve.
const recentMark = "-recent"

// syncWants decides what a request gets. recent > 0 means that many of the latest
// receipts, unless the cursor is a position to continue from. A node that says
// nothing (before v0.8.16) gets the whole history only if it announces, as a server
// or a relay does; the history is hundreds of megabytes and nobody else uses it.
// marked says that the closing line must carry recentMark.
func (n *Node) syncWants(p peer.ID, req syncRequest) (cursorID string, recent int, marked bool) {
	if req.All {
		return req.CursorID, 0, false
	}
	id, had := strings.CutSuffix(req.CursorID, recentMark)
	if req.Recent > 0 {
		return id, req.Recent, had
	}
	if _, announces := n.alive()[p]; announces {
		return req.CursorID, 0, false // with a mark it matches no store, so it starts over
	}
	return id, syncRecent, had || !n.receipts.Continues(req.Since, id)
}

// syncGate decides whether a peer's sync may run now.
type syncGate struct {
	mu     sync.Mutex
	active map[peer.ID]syncSlot
	last   map[peer.ID]syncVisit

	// Tests lower these. Zero means the constant above.
	maxBusy     int
	every       time.Duration
	stall       time.Duration
	maxReceipts int
}

// syncSlot is who holds one of the slots. addr is empty for a peer whose address
// says nothing about who it is: a local one, or one behind a tunnel.
type syncSlot struct {
	addr   string
	member bool // the limits on strangers do not apply
	open   bool // the network has no members, so no slot is kept for them
}

type syncVisit struct {
	at   time.Time
	more bool
}

func (g *syncGate) enter(p peer.ID, slot syncSlot, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active == nil {
		g.active, g.last = map[peer.ID]syncSlot{}, map[peer.ID]syncVisit{}
	}
	busy, every := g.maxBusy, g.every
	if busy == 0 {
		busy = syncMaxActive
	}
	if every == 0 {
		every = syncPeerEvery
	}
	if _, ok := g.active[p]; ok || len(g.active) >= busy {
		return false
	}
	strangers, here := 0, 0
	for _, s := range g.active {
		if s.member {
			continue
		}
		strangers++
		if slot.addr != "" && s.addr == slot.addr {
			here++
		}
	}
	// A member may share its address with a stranger, behind one NAT or VPN.
	if !slot.member && (here >= syncPerAddr || !slot.open && busy > syncMembersOnly && strangers >= busy-syncMembersOnly) {
		return false
	}
	if v, ok := g.last[p]; ok && !v.more && now.Sub(v.at) < every {
		return false
	}
	if _, ok := g.last[p]; !ok && len(g.last) >= syncGatePeers {
		for q, v := range g.last {
			if now.Sub(v.at) >= every {
				delete(g.last, q)
			}
		}
		// Members are few enough to remember them all.
		if !slot.member && len(g.last) >= syncGatePeers {
			return false
		}
	}
	g.active[p] = slot
	g.last[p] = syncVisit{at: now}
	return true
}

func (g *syncGate) receipts() int {
	if g.maxReceipts > 0 {
		return g.maxReceipts
	}
	return syncMaxReceipts
}

func (g *syncGate) leave(p peer.ID, more bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.active, p)
	if v, ok := g.last[p]; ok {
		v.more = more
		g.last[p] = v
	}
}

// syncAddr is the address a peer's syncs are counted under. An IPv6 host has a
// whole /64 to itself. Through a relay only the relay's address shows, which is
// no peer's own.
func syncAddr(a ma.Multiaddr) string {
	if _, err := a.ValueForProtocol(ma.P_CIRCUIT); err == nil || !manet.IsPublicAddr(a) {
		return ""
	}
	ip, err := manet.ToIP(a)
	if err != nil {
		return ""
	}
	if ip.To4() == nil {
		ip = ip.Mask(net.CIDRMask(64, 128))
	}
	return ip.String()
}

// syncWriter writes to a sync stream with a rolling deadline: each piece has its
// own, so the peer must keep reading, and at syncMinRate overall.
type syncWriter struct {
	s     network.Stream
	stall time.Duration
	start time.Time
	sent  int64
}

func (w *syncWriter) deadline(now time.Time) time.Time {
	d := now.Add(w.stall)
	if all := w.start.Add(w.stall + time.Duration(w.sent)*time.Second/syncMinRate); all.Before(d) {
		return all
	}
	return d
}

func (w *syncWriter) Write(p []byte) (int, error) {
	written := 0
	for len(p) > 0 {
		chunk := p[:min(len(p), 64<<10)]
		w.s.SetWriteDeadline(w.deadline(time.Now()))
		n, err := w.s.Write(chunk)
		written += n
		w.sent += int64(n)
		if err != nil {
			return written, err
		}
		p = p[n:]
	}
	return written, nil
}

// encodeLines is the given values as one JSON line each.
func encodeLines[T any](values []T, wrap func(T) any) []byte {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	for _, v := range values {
		enc.Encode(wrap(v))
	}
	return b.Bytes()
}

func (n *Node) claimLines() []byte {
	return encodeLines(n.claims.All(), func(c account.Claim) any { return map[string]any{"claim": c} })
}

func (n *Node) memberLines() []byte {
	return encodeLines(n.members.Items(), func(it members.Item) any { return it })
}

// serveSync runs one served sync with every limit in place. Over a limit the
// stream closes with no data.
func (n *Node) serveSync(s network.Stream, respond func(w io.Writer) (more bool, err error)) {
	defer s.Close()
	p := s.Conn().RemotePeer()
	if !n.syncGate.enter(p, syncSlot{
		addr:   syncAddr(s.Conn().RemoteMultiaddr()),
		member: n.members.Enabled() && n.ofMember(p.String()),
		open:   !n.members.Enabled(),
	}, time.Now()) {
		return
	}
	more := false
	defer func() { n.syncGate.leave(p, more) }()
	stop := time.AfterFunc(syncMaxDuration, func() { s.Reset() })
	defer stop.Stop()
	stall := n.syncGate.stall
	if stall == 0 {
		stall = syncWriteStall
	}
	var err error
	if more, err = respond(&syncWriter{s: s, stall: stall, start: time.Now()}); err != nil {
		more = false
		s.Reset()
	}
}

// handleSync serves the unversioned sync older clients speak, in the order they
// expect: receipts, claims, invites. Their reader checks an invite against who
// has served, so receipts come first; claims and invites always arrive whole,
// which leaves the receipts whatever room they do not need. Each server's earliest
// receipt goes first since "has ever served" reads only that one.
func (n *Node) handleSync(s network.Stream) {
	n.serveSync(s, func(w io.Writer) (bool, error) {
		claims, items := n.claimLines(), n.memberLines()
		budget := syncMaxResponse - int64(len(claims)+len(items))
		if err := n.receipts.StreamRecent(n.syncGate.receipts(), budget, func(line []byte) error {
			_, err := w.Write(line)
			return err
		}); err != nil {
			return false, err
		}
		if _, err := w.Write(claims); err != nil {
			return false, err
		}
		_, err := w.Write(items)
		return false, err
	})
}

// handleSync2 serves sync 2.0.0. Membership and claims come first and whole,
// because they are small and matter most; then receipts from the client's cursor,
// up to the limits, and the closing line. The client reads one request line first.
func (n *Node) handleSync2(s network.Stream) {
	s.SetReadDeadline(time.Now().Add(syncRequestWait))
	line, err := bufio.NewReaderSize(io.LimitReader(s, syncRequestBytes), syncRequestBytes).ReadBytes('\n')
	if err != nil && (err != io.EOF || len(line) == 0) {
		s.Close()
		return
	}
	var req syncRequest
	if json.Unmarshal(line, &req) != nil {
		s.Close()
		return
	}
	s.SetReadDeadline(time.Time{})
	n.serveSync(s, func(w io.Writer) (bool, error) {
		items, claims := n.memberLines(), n.claimLines()
		if _, err := w.Write(items); err != nil {
			return false, err
		}
		if _, err := w.Write(claims); err != nil {
			return false, err
		}
		budget := syncMaxResponse - int64(len(items)+len(claims))
		cursorID, recent, marked := n.syncWants(s.Conn().RemotePeer(), req)
		mark := ""
		if marked {
			mark = recentMark
		}
		if !n.receipts.Continues(req.Since, cursorID) && recent > 0 {
			// The position is taken first. What arrives while we send is
			// then sent again next time rather than missed.
			cursor, id := n.receipts.End()
			if err := n.receipts.StreamRecent(min(recent, n.syncGate.receipts()), budget, func(line []byte) error {
				_, err := w.Write(line)
				return err
			}); err != nil {
				return false, err
			}
			end, _ := json.Marshal(syncEnd{Cursor: &cursor, StoreID: id + mark, Recent: true})
			_, err := w.Write(append(end, '\n'))
			return false, err
		}
		cursor, more, err := n.receipts.Stream(req.Since, cursorID, n.syncGate.receipts(), budget, func(line []byte) error {
			_, err := w.Write(line)
			return err
		})
		if err != nil {
			return false, err
		}
		end, _ := json.Marshal(syncEnd{Cursor: &cursor, More: more, StoreID: n.receipts.StoreID() + mark, Recent: marked})
		_, err = w.Write(append(end, '\n'))
		return more, err
	})
}

// syncCursors is where each seed's sync left off, in a small file. The file may
// be behind: a cursor there never passes receipts that the disk does not hold,
// since the seed would not send them again after a crash.
type syncCursors struct {
	mu    sync.Mutex
	path  string
	by    map[string]syncCursor
	saved map[string]syncCursor
}

type syncCursor struct {
	Since int64  `json:"since"`
	ID    string `json:"cursor_id"`
	// Recent: what came before this cursor was never sent in full. A node
	// that starts to serve needs it, so it then starts over.
	Recent bool `json:"recent,omitempty"`
}

func openSyncCursors(path string) *syncCursors {
	c := &syncCursors{path: path, by: map[string]syncCursor{}, saved: map[string]syncCursor{}}
	b, err := os.ReadFile(path)
	if err != nil {
		return c
	}
	if err := json.Unmarshal(b, &c.by); err != nil || c.by == nil {
		log.Printf("sync cursors %s: %v (starting over)", path, err)
		c.by = map[string]syncCursor{}
	}
	c.saved = maps.Clone(c.by)
	return c
}

func (c *syncCursors) get(p peer.ID) syncCursor {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.by[p.String()]
}

// partial reports whether a seed left older receipts out, so that credits summed
// here are lower than what was really served.
func (c *syncCursors) partial() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, cur := range c.by {
		if cur.Recent {
			return true
		}
	}
	return false
}

// set notes cur, and saves it if the disk holds what came before it.
func (c *syncCursors) set(p peer.ID, cur syncCursor, held bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.by[p.String()]; !ok && len(c.by) >= syncMaxCursors {
		c.by, c.saved = map[string]syncCursor{}, map[string]syncCursor{} // a cursor is only a saving; losing one is safe
	}
	c.by[p.String()] = cur
	if !held {
		return
	}
	c.saved[p.String()] = cur
	b, _ := json.Marshal(c.saved)
	if err := store.WriteFile(c.path, b, 0o600); err != nil {
		log.Printf("sync cursors: %v", err)
	}
}

// syncReceipts brings what one seed knows into our stores. It asks for sync 2.0.0
// and takes what the seed offers, so a seed that knows only the old id serves the
// old sync on the same stream. On 2.0.0 it continues while the seed says more, all
// within SyncLimit, and starts next time where this one stopped.
func (n *Node) syncReceipts(ctx context.Context, p peer.ID) (added int, err error) {
	ctx, cancel := context.WithTimeout(ctx, n.cfg.SyncLimit)
	defer cancel()
	for {
		cur := n.syncCursors.get(p)
		if cur.Recent && n.allReceipts {
			cur = syncCursor{}
		}
		got, end, err := n.syncOnce(ctx, p, cur)
		added += got
		if err != nil || end == nil {
			return added, err
		}
		next := syncCursor{Since: *end.Cursor, ID: end.StoreID, Recent: cur.Recent || end.Recent}
		if next != cur {
			err := n.receipts.Flush()
			if err != nil {
				log.Printf("sync cursor of %s not saved, the next start syncs these receipts again: %v", p, err)
			}
			n.syncCursors.set(p, next, err == nil)
		}
		if !end.More || next == cur {
			return added, nil
		}
	}
}

// syncOnce reads one response. A seed may answer slowly but may not go silent or
// run on forever: the read deadline restarts with each item, the context bounds
// the whole sync, and a sync that fails resets the stream. It returns the closing
// line, which only sync 2.0.0 has.
func (n *Node) syncOnce(ctx context.Context, p peer.ID, cur syncCursor) (added int, end *syncEnd, err error) {
	open, cancelOpen := context.WithTimeout(ctx, n.cfg.SyncStall)
	defer cancelOpen()
	s, err := n.host.NewStream(network.WithAllowLimitedConn(open, "sync"), p, protocol.SyncProto2, protocol.SyncProto)
	if err != nil {
		return 0, nil, err
	}
	defer func() {
		if err != nil {
			s.Reset()
		} else {
			s.Close()
		}
	}()
	// The context does not reach a read that is already blocked; this does.
	stop := context.AfterFunc(ctx, func() { s.Reset() })
	defer stop()
	s.SetDeadline(time.Now().Add(n.cfg.SyncStall))
	v2 := s.Protocol() == libp2pproto.ID(protocol.SyncProto2)
	if v2 {
		open := syncRequest{Since: cur.Since, CursorID: cur.ID, All: n.allReceipts}
		if !n.allReceipts {
			open.Recent = syncRecent
		}
		req, _ := json.Marshal(open)
		if _, err := s.Write(append(req, '\n')); err != nil {
			return 0, nil, err
		}
	}
	s.CloseWrite()

	batch := syncBatch{n: n}
	defer func() {
		// What did arrive is still good, even from a sync that failed.
		batch.apply()
		if err == nil {
			log.Printf("sync from %s over %s: %d new receipts", p, s.Protocol(), added)
		}
	}()
	br := bufio.NewReaderSize(s, syncMaxItem+1)
	var total int64
	for {
		s.SetReadDeadline(time.Now().Add(n.cfg.SyncStall))
		line, err := br.ReadSlice('\n')
		switch {
		case err == bufio.ErrBufferFull:
			return added, nil, fmt.Errorf("sync item over %d bytes", syncMaxItem)
		case err == io.EOF && len(bytes.TrimSpace(line)) == 0:
			if v2 {
				return added, nil, errors.New("seed closed the sync without finishing it")
			}
			return added, nil, nil
		case err != nil && err != io.EOF:
			return added, nil, err
		}
		if total += int64(len(line)); v2 && total > syncMaxResponse+syncMaxItem {
			return added, nil, errors.New("sync response too large")
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var it syncItem
		if err := json.Unmarshal(line, &it); err != nil {
			return added, nil, err
		}
		switch {
		case it.Cursor != nil:
			if v2 {
				return added, &it.syncEnd, nil
			}
		case it.Claim != nil:
			batch.addClaim(*it.Claim, len(line))
		case it.Invite != nil || it.Revoke != nil:
			batch.addItem(members.Item{Invite: it.Invite, Revoke: it.Revoke}, len(line))
		case n.receipts.AddSynced(it.SignedReceipt):
			added++
		}
	}
}

// syncBatchBytes is how much of a sync waits in memory to be applied together.
const syncBatchBytes = 64 << 20

// syncBatch holds claims and membership items until the stream ends. Whether an
// invite counts can depend on who has served, which takes the receipts and claims
// of the same response, and where a claim belongs depends on the invites. So they
// apply in one step, in that order, whatever order the seed sent them in.
type syncBatch struct {
	n      *Node
	claims []account.Claim
	items  []members.Item
	bytes  int
}

func (b *syncBatch) addClaim(c account.Claim, size int) {
	b.claims = append(b.claims, c)
	b.grew(size)
}

func (b *syncBatch) addItem(it members.Item, size int) {
	if b.n.members.Known(it) {
		return
	}
	b.items = append(b.items, it)
	b.grew(size)
}

func (b *syncBatch) grew(size int) {
	if b.bytes += size; b.bytes >= syncBatchBytes {
		b.apply()
	}
}

func (b *syncBatch) apply() {
	n := b.n
	claims, items := b.claims, b.items
	b.claims, b.items, b.bytes = nil, nil, 0
	stored := n.claims.AddBatch(claims)
	if stored > 0 || len(items) > 0 {
		n.dropCachedSets() // the invites below read who has served, as of now
	}
	changed := false
	for _, ok := range n.members.AddBatch(items) {
		changed = changed || ok
	}
	if changed || stored > 0 {
		n.invalidateMembers()
	}
}
