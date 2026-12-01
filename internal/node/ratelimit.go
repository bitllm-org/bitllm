package node

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// When our server answers 429 (a hosted API at its rate limit), every request
// sent before the limit resets is refused again, and on some APIs the refusals
// count against the limit too: one client retrying in a loop then holds the
// limit down for everyone. So after a 429 this node stops calling the server
// for that model until the reset, and answers "busy" itself meanwhile. A
// client's gateway takes "busy" as a reason to wait and ask again, so the
// retries stay on the client's side and cost the API nothing.

const (
	upCoolDefault = 10 * time.Second // when the 429 says nothing about when to retry
	upCoolMin     = time.Second
	upCoolMax     = time.Minute
)

// upCooldown holds, per upstream model, when this node may call the server
// again. The key "" stands for every model: an API key's own limit.
type upCooldown struct {
	mu    sync.Mutex
	until map[string]time.Time
}

// coolFor is how long to hold off after a 429 with header h.
func coolFor(h http.Header, now time.Time) time.Duration {
	d := upCoolDefault
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if s, err := strconv.ParseFloat(v, 64); err == nil {
			d = time.Duration(s * float64(time.Second))
		} else if t, err := http.ParseTime(v); err == nil {
			d = t.Sub(now)
		}
	}
	return min(max(d, upCoolMin), upCoolMax)
}

// coolUpstream records a 429 from our server for upstream model up and
// returns what the caller hears instead of the server's own refusal.
func (n *Node) coolUpstream(up, msg string, h http.Header, now time.Time) *peerError {
	key := up
	if !strings.Contains(strings.ToLower(msg), "model") {
		key = "" // a limit on the whole key, not on this one model
	}
	d := coolFor(h, now)
	c := &n.upCool
	c.mu.Lock()
	if c.until == nil {
		c.until = map[string]time.Time{}
	}
	fresh := now.After(c.until[key])
	if end := now.Add(d); end.After(c.until[key]) {
		c.until[key] = end
	}
	c.mu.Unlock()
	if fresh {
		what := up
		if key == "" {
			what = "every model"
		}
		log.Printf("upstream rate limit for %s: answering busy for %s without calling it", what, d.Round(time.Second))
	}
	return upBusy(d)
}

// upstreamCooling reports how much longer requests for upstream model up must
// wait after a 429, or 0 when they may go.
func (n *Node) upstreamCooling(up string, now time.Time) time.Duration {
	c := &n.upCool
	c.mu.Lock()
	defer c.mu.Unlock()
	var left time.Duration
	for _, k := range []string{up, ""} {
		left = max(left, c.until[k].Sub(now))
	}
	return max(left, 0)
}

func upBusy(d time.Duration) *peerError {
	s := max(int(d.Round(time.Second)/time.Second), 1)
	return &peerError{status: 429, msg: fmt.Sprintf("%s: this model's API is at its rate limit; try again in about %ds", msgBusy, s)}
}
