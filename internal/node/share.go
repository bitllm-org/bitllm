package node

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bitllm-org/bitllm/internal/store"
)

// msgSharingOff is what a peer is told while this node's operator has turned
// sharing off. It is not "busy": there is nothing here to wait for.
const msgSharingOff = "this server has stopped sharing for now; another server may answer"

// maxSharePeers bounds the nodes one sharing session lists, since peer ids are
// free. Past it the session still counts every job, its tokens and credits.
const maxSharePeers = 10000

// shareTop is how many of a session's busiest nodes a report names.
const shareTop = 3

// shareSession is what one stretch of sharing did, from "on" to "off": the
// jobs this node finished for peers, their tokens and credits, and the credits
// per node that asked.
type shareSession struct {
	Start      int64            `json:"start"`
	End        int64            `json:"end,omitempty"`
	Jobs       int64            `json:"jobs"`
	Prompt     int64            `json:"prompt_tokens"`
	Completion int64            `json:"completion_tokens"`
	Credits    int64            `json:"credits"`
	Peers      map[string]int64 `json:"peers"`
	// Unlisted counts the jobs for nodes past maxSharePeers.
	Unlisted int64 `json:"unlisted_jobs,omitempty"`
}

func newShareSession(now time.Time) *shareSession {
	return &shareSession{Start: now.Unix(), Peers: map[string]int64{}}
}

// shareState is share.json: whether sharing is off, the session that runs
// while it is on, and the one the last "off" closed.
type shareState struct {
	Off     bool          `json:"off"`
	Session *shareSession `json:"session,omitempty"`
	Last    *shareSession `json:"last,omitempty"`
}

// shareSwitch is the operator's switch for sharing (POST /share, bitllm
// share). Off, the node keeps running, for its own client and as a relay, but
// announces no models and refuses peers' requests. Jobs already running finish,
// and count in the session that "off" closed. The state lives in share.json,
// so a restart neither undoes "off" nor loses a session's count.
type shareSwitch struct {
	mu   sync.Mutex
	st   shareState
	off  atomic.Bool // read on every request, without mu
	save *store.Debounced
}

func openShare(path string, now time.Time) *shareSwitch {
	s := &shareSwitch{}
	if b, err := os.ReadFile(path); err == nil {
		if err := json.Unmarshal(b, &s.st); err != nil {
			log.Printf("%s: %v (sharing starts on)", path, err)
			s.st = shareState{}
		}
	}
	for _, sess := range []*shareSession{s.st.Session, s.st.Last} {
		if sess != nil && sess.Peers == nil {
			sess.Peers = map[string]int64{}
		}
	}
	fresh := false
	if s.st.Off {
		s.st.Session = nil
	} else if s.st.Session == nil {
		s.st.Session, fresh = newShareSession(now), true
	}
	s.off.Store(s.st.Off)
	s.save = store.NewDebounced(path, 0o600, 0, func() ([]byte, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return json.Marshal(s.st)
	})
	if fresh {
		s.save.Mark() // so a restart keeps when this session began
	}
	return s
}

func (s *shareSwitch) isOff() bool { return s.off.Load() }

// served counts a job this node finished for peer. One that finishes while
// sharing is off began before "off", so it counts in the session "off" closed.
func (s *shareSwitch) served(peer string, prompt, completion, credits int64) {
	if prompt+completion <= 0 && credits <= 0 {
		return // no answer went out
	}
	s.mu.Lock()
	sess := s.st.Session
	if sess == nil {
		sess = s.st.Last
	}
	if sess != nil {
		sess.Jobs++
		sess.Prompt += prompt
		sess.Completion += completion
		sess.Credits += credits
		if _, ok := sess.Peers[peer]; ok || len(sess.Peers) < maxSharePeers {
			sess.Peers[peer] += credits
		} else {
			sess.Unlisted++
		}
	}
	s.mu.Unlock()
	if sess != nil {
		s.save.Mark()
	}
}

// set turns sharing on or off. Off closes the open session and returns a copy
// of it; on starts a new one. A switch that is already where it is asked to be
// changes nothing.
func (s *shareSwitch) set(on bool, now time.Time) (changed bool, closed *shareSession) {
	s.mu.Lock()
	if on == !s.st.Off {
		s.mu.Unlock()
		return false, nil
	}
	if on {
		s.st.Off, s.st.Session = false, newShareSession(now)
	} else {
		sess := s.st.Session
		if sess == nil {
			sess = newShareSession(now)
		}
		sess.End = now.Unix()
		s.st.Off, s.st.Session, s.st.Last = true, nil, sess
		closed = sess.clone()
	}
	s.off.Store(!on)
	s.mu.Unlock()
	s.save.Mark()
	if err := s.save.Flush(); err != nil { // a switch the operator flips is kept at once
		log.Printf("save share.json: %v", err)
	}
	return true, closed
}

// snapshot returns copies of the open session and the last closed one.
func (s *shareSwitch) snapshot() (off bool, open, last *shareSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.Off, s.st.Session.clone(), s.st.Last.clone()
}

func (sess *shareSession) clone() *shareSession {
	if sess == nil {
		return nil
	}
	c := *sess
	c.Peers = make(map[string]int64, len(sess.Peers))
	for p, credits := range sess.Peers {
		c.Peers[p] = credits
	}
	return &c
}

// shareReport is one session as the gateway shows it. Owners counts the nodes
// linked to one account (bitllm account) as one, and a node with no account as
// its own: the closest a node can come to "how many people".
func (n *Node) shareReport(sess *shareSession, now time.Time) map[string]any {
	end := sess.End
	if end == 0 {
		end = now.Unix()
	}
	owners := map[string]bool{}
	for p := range sess.Peers {
		if c, ok := n.claims.Get(p); ok && c.Owner != "" {
			owners[c.Owner] = true
		} else {
			owners[p] = true
		}
	}
	type busy struct {
		Node    string `json:"node"`
		Credits int64  `json:"credits"`
	}
	top := make([]busy, 0, len(sess.Peers))
	for p, credits := range sess.Peers {
		top = append(top, busy{p, credits})
	}
	sort.Slice(top, func(i, j int) bool {
		if top[i].Credits != top[j].Credits {
			return top[i].Credits > top[j].Credits
		}
		return top[i].Node < top[j].Node
	})
	if len(top) > shareTop {
		top = top[:shareTop]
	}
	out := map[string]any{
		"start":             sess.Start,
		"seconds":           end - sess.Start,
		"jobs":              sess.Jobs,
		"nodes":             len(sess.Peers),
		"owners":            len(owners),
		"prompt_tokens":     sess.Prompt,
		"completion_tokens": sess.Completion,
		"credits":           sess.Credits,
		"busiest":           top,
	}
	if sess.End != 0 {
		out["end"] = sess.End
	}
	if sess.Unlisted > 0 {
		out["unlisted_jobs"] = sess.Unlisted
	}
	return out
}

// shareView is GET /share: whether sharing is on, the open session so far, and
// the session the last "off" closed.
func (n *Node) shareView(now time.Time) map[string]any {
	off, open, last := n.share.snapshot()
	out := map[string]any{"on": !off, "upstream": n.cfg.Upstream != ""}
	if open != nil {
		out["session"] = n.shareReport(open, now)
	}
	if last != nil {
		out["last"] = n.shareReport(last, now)
	}
	return out
}

func (n *Node) shareGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(n.shareView(time.Now()))
}

// sharePost turns sharing on or off: {"on": false} or {"on": true}. Turning it
// off answers with the session it closed, under "closed".
func (n *Node) sharePost(w http.ResponseWriter, r *http.Request) {
	var req struct {
		On *bool `json:"on"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&req); err != nil || req.On == nil {
		jsonErr(w, 400, `send {"on": false} to stop sharing, or {"on": true} to share again`)
		return
	}
	if n.cfg.Upstream == "" {
		jsonErr(w, 409, "this node shares no model; start it with --upstream to share one")
		return
	}
	now := time.Now()
	changed, closed := n.share.set(*req.On, now)
	if changed {
		if *req.On {
			log.Printf("sharing turned on: models are announced again")
		} else {
			log.Printf("sharing turned off: models withdrawn, peers' requests refused; running jobs finish")
		}
	}
	out := n.shareView(now)
	out["changed"] = changed
	if closed != nil {
		out["closed"] = n.shareReport(closed, now)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}
