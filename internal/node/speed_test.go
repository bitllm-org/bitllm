package node

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
)

// streamTokens writes n one-token deltas, spread over d, then usage and [DONE].
func streamTokens(s network.Stream, n int, d time.Duration) {
	sayHdr(s, inferHdr{Status: 200})
	for i := 0; i < n; i++ {
		io.WriteString(s, eventDelta)
		if d > 0 {
			time.Sleep(d / time.Duration(n))
		}
	}
	fmt.Fprintf(s, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":%d}}\n\n", n)
	io.WriteString(s, eventDone)
}

// A streamed answer through the gateway records the server's speed, and the
// faster server then ranks first even though both have free slots.
func TestGatewayMeasuresSpeedAndPrefersFaster(t *testing.T) {
	t.Parallel()
	client := clientNode(t)
	gw := gatewayOf(t, client)
	slow := addScriptedPeer(t, client, "m", 1, func(s network.Stream, _ inferReq) {
		streamTokens(s, 40, 800*time.Millisecond) // ~50 tok/s
	})
	fast := addScriptedPeer(t, client, "m", 1, func(s network.Stream, _ inferReq) {
		streamTokens(s, 40, 0) // as fast as the stream goes
	})
	ask := func(p peer.ID) {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), "POST", gw.URL+chatPath, strings.NewReader(chatStream))
		req.Header.Set("X-Bitllm-Ask-Peer", p.String())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("status %d", resp.StatusCode)
		}
	}
	ask(slow.id)
	ask(fast.id)
	now := time.Now()
	vs, vf := client.peerMem.speed(slow.id, "m", now), client.peerMem.speed(fast.id, "m", now)
	if vs <= 0 || vf <= 0 {
		t.Fatalf("speeds not recorded: slow %.0f fast %.0f", vs, vf)
	}
	if vf < 3*vs {
		t.Fatalf("fast %.0f tok/s, slow %.0f tok/s: expected a clear gap", vf, vs)
	}
	for i := 0; i < 20; i++ {
		if got := client.candidates("m"); len(got) != 2 || got[0] != fast.id {
			t.Fatalf("try %d: candidates %v, want %s first", i, got, fast.id)
		}
	}
}

// A short answer says little about speed and is not recorded.
func TestShortAnswerNotMeasured(t *testing.T) {
	t.Parallel()
	client := clientNode(t)
	sp := addScriptedPeer(t, client, "m", 1, func(s network.Stream, _ inferReq) {
		streamTokens(s, 3, 10*time.Millisecond)
	})
	rec := &discardWriter{h: http.Header{}}
	if _, err := client.inferSealed(t.Context(), sp.id, "/chat/completions", []byte(chatStream), true, rec, 0, nil, "m"); err != nil {
		t.Fatal(err)
	}
	if v := client.peerMem.speed(sp.id, "m", time.Now()); v != 0 {
		t.Fatalf("recorded %.0f tok/s from a 3-token answer", v)
	}
}

type discardWriter struct{ h http.Header }

func (d *discardWriter) Header() http.Header         { return d.h }
func (d *discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (d *discardWriter) WriteHeader(int)             {}

func TestPeerMemorySpeed(t *testing.T) {
	var pm peerMemory
	p := peer.ID("a")
	now := time.Now()
	if v := pm.speed(p, "m", now); v != 0 {
		t.Fatalf("unmeasured speed %v", v)
	}
	pm.measured(p, "m", 100, now)
	pm.measured(p, "m", 200, now)
	if v := pm.speed(p, "m", now); v != 130 {
		t.Fatalf("average %v, want 130", v)
	}
	// An answer or a failure keeps the speed.
	pm.answered(p, "m", now)
	pm.failed(p, "m", now)
	if v := pm.speed(p, "m", now); v != 130 {
		t.Fatalf("speed %v after answer and failure, want 130", v)
	}
	// A stale speed counts as unknown, and the next one starts afresh.
	later := now.Add(speedFresh)
	if v := pm.speed(p, "m", later); v != 0 {
		t.Fatalf("stale speed %v", v)
	}
	pm.measured(p, "m", 40, later)
	if v := pm.speed(p, "m", later); v != 40 {
		t.Fatalf("speed %v after a stale one, want 40", v)
	}
}

func TestRankCands(t *testing.T) {
	ids := func(cs []cand) string {
		var b []string
		for _, c := range cs {
			b = append(b, string(c.id))
		}
		return strings.Join(b, ",")
	}
	ms := time.Millisecond
	for i := 0; i < 50; i++ {
		cs := []cand{
			{id: "cool", free: 1, tps: 500, cooling: true},
			{id: "busy", free: 0, tps: 500, recent: true},
			{id: "slow", free: 1, tps: 20, recent: true, rtt: 1 * ms},
			{id: "fast", free: 1, tps: 80, recent: true, rtt: 300 * ms},
			{id: "new", free: 1, rtt: 1 * ms},
		}
		rankCands(cs, false)
		// Free before busy, then faster band before slower, unmeasured last
		// among the free, cooling last of all.
		if got := ids(cs); got != "fast,slow,new,busy,cool" {
			t.Fatalf("order %s", got)
		}
		rankCands(cs, true)
		if got := ids(cs); got != "new,fast,slow,busy,cool" {
			t.Fatalf("explore order %s", got)
		}
	}
	// Speeds within one band share the load: either may come first.
	first := map[peer.ID]bool{}
	for i := 0; i < 200; i++ {
		cs := []cand{{id: "a", free: 1, tps: 100, recent: true}, {id: "b", free: 1, tps: 110, recent: true}}
		rankCands(cs, false)
		first[cs[0].id] = true
	}
	if len(first) != 2 {
		t.Fatalf("one band did not share: firsts %v", first)
	}
	// Exploring never puts a peer we know is bad first.
	cs := []cand{{id: "ok", free: 1, tps: 50, recent: true}, {id: "sus", free: 1, demoted: true}, {id: "full", free: 0}}
	rankCands(cs, true)
	if cs[0].id != "ok" {
		t.Fatalf("explored %s", cs[0].id)
	}
}
