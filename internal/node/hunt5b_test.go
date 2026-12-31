package node

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/bitllm-org/bitllm/internal/receipts"
)

func rvUp(t *testing.T, h http.HandlerFunc) *httptest.Server {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"local-ds"}]}`)
			return
		}
		io.Copy(io.Discard, r.Body)
		h(w, r)
	}))
	t.Cleanup(up.Close)
	return up
}

// rvAsk is a real HTTP client of the node's own gateway that reads to the end.
func rvAsk(t *testing.T, n *Node, path, body string) (int, string, error) {
	gw := httptest.NewServer(n.Gateway())
	defer gw.Close()
	resp, err := http.Post(gw.URL+"/v1"+path, "application/json", strings.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

const (
	rvStreamReq = `{"model":"ds","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rvText      = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n"
	rvStop      = "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"
	rvUsage     = "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":10}}\n\n"
	rvDone      = "data: [DONE]\n\n"
)

// The model server sends its whole answer, [DONE] included, and then drops the
// connection without the closing chunk. The answer is whole: the path to a peer
// takes it (infer.go: "case m.done: err = nil"), and so must the local gateway.
func TestOwnWholeAnswerThenDirtyClose(t *testing.T) {
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, rvText+rvStop+rvUsage+rvDone)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	n := servedBy(t, up, Config{})
	code, body, err := rvAsk(t, n, "/chat/completions", rvStreamReq)
	if code != 200 || err != nil || !strings.Contains(body, "[DONE]") {
		t.Fatalf("a whole answer reached the caller as an error: %d %v %q", code, err, body)
	}
}

// The same with a server that sends [DONE] and leaves its connection open.
func TestOwnWholeAnswerThenHeldOpen(t *testing.T) {
	setVar(t, &upstreamStall, 300*time.Millisecond)
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, rvText+rvStop+rvUsage+rvDone)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	n := servedBy(t, up, Config{})
	code, body, err := rvAsk(t, n, "/chat/completions", rvStreamReq)
	if code != 200 || err != nil || !strings.Contains(body, "[DONE]") {
		t.Fatalf("a whole answer reached the caller as an error: %d %v %q", code, err, body)
	}
}

// A server that cannot stream (this request, or at all) answers "stream":true
// with one whole JSON document. Nothing broke off.
func TestOwnJSONAnswerToStreamRequest(t *testing.T) {
	const doc = `{"choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":1}}`
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, doc)
	})
	n := servedBy(t, up, Config{})
	code, body, err := rvAsk(t, n, "/chat/completions", rvStreamReq)
	if code != 200 || err != nil || body != doc {
		t.Fatalf("a whole answer reached the caller as an error: %d %v %q", code, err, body)
	}
}

// Whole answers in the shapes real servers use pass byte for byte.
func TestShapesPass(t *testing.T) {
	js := func(s string) string { return s }
	cases := []struct{ name, path, req, ans string }{
		{"vllm", "/chat/completions", rvStreamReq, rvText + rvStop + rvUsage + rvDone},
		{"no usage", "/chat/completions", rvStreamReq, rvText + rvStop + rvDone},
		{"no DONE", "/chat/completions", rvStreamReq, rvText + rvStop},
		{"no finish", "/chat/completions", rvStreamReq, rvText + rvDone},
		{"no last newline", "/chat/completions", rvStreamReq, rvText + strings.TrimSpace(rvStop)},
		{"crlf, no space", "/chat/completions", rvStreamReq, strings.ReplaceAll(strings.ReplaceAll(rvText+rvStop+rvDone, "data: ", "data:"), "\n", "\r\n")},
		{"keepalive first", "/chat/completions", rvStreamReq, ": ping\n\n" + rvText + rvStop + rvDone},
		{"finish and text in one", "/chat/completions", rvStreamReq, `data: {"choices":[{"delta":{"content":"x"},"finish_reason":"length"}],"usage":null}` + "\n\n"},
		{"tool call", "/chat/completions", rvStreamReq, `data: {"choices":[{"delta":{"content":null,"tool_calls":[{"index":0,"id":"a","function":{"name":"f","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}` + "\n\n"},
		{"error event, DONE", "/chat/completions", rvStreamReq, "data: {\"error\":{\"message\":\"oom\"}}\n\n" + rvDone},
		{"content parts, DONE", "/chat/completions", rvStreamReq, `data: {"choices":[{"delta":{"content":[{"type":"text","text":"x"}]},"finish_reason":"stop"}]}` + "\n\n" + rvDone},
		{"legacy stream", "/completions", `{"model":"ds","stream":true,"prompt":"x"}`, "data: {\"choices\":[{\"text\":\"x\",\"finish_reason\":\"stop\"}]}\n\n" + rvDone},
		{"anthropic", "/messages", rvStreamReq, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":4}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"},
		{"json", "/chat/completions", `{"model":"ds","messages":[]}`, js(` {"choices":[{"message":{"content":"x"}}]}` + "\n")},
		{"json null content", "/chat/completions", `{"model":"ds","stream":null,"messages":[]}`, `{"choices":[{"message":{"content":null,"tool_calls":[]},"finish_reason":"tool_calls"}]}`},
		{"json parts", "/messages", `{"model":"ds","messages":[]}`, `{"type":"message","content":[{"type":"text","text":"x"}]}`},
		{"json completion", "/completions", `{"model":"ds","prompt":"x"}`, `{"choices":[{"text":"x"}],"usage":{}}`},
	}
	var ans atomic.Value
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, ans.Load().(string)) })
	n := servedBy(t, up, Config{})
	for _, c := range cases {
		ans.Store(c.ans)
		if code, body, err := rvAsk(t, n, c.path, c.req); code != 200 || err != nil || body != c.ans {
			t.Errorf("%s: %d %v %q", c.name, code, err, body)
		}
	}
}

// Cut answers are errors, buffered or streamed, however the connection ends.
func TestCutAnswersFail(t *testing.T) {
	var ans atomic.Value
	var dirty atomic.Bool
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, ans.Load().(string))
		w.(http.Flusher).Flush()
		if dirty.Load() {
			panic(http.ErrAbortHandler)
		}
	})
	n := servedBy(t, up, Config{})
	for _, d := range []bool{false, true} {
		dirty.Store(d)
		for _, c := range [][2]string{{rvStreamReq, rvText}, {rvStreamReq, ""}, {rvStreamReq, rvText + "data: {\"cho"}, {`{"model":"ds","messages":[]}`, `{"choices":[`}, {`{"model":"ds","messages":[]}`, ``}} {
			ans.Store(c[1])
			if code, body, err := rvAsk(t, n, "/chat/completions", c[0]); code == 200 && err == nil {
				t.Errorf("dirty=%v %q passed as whole: %q", d, c[1], body)
			}
		}
	}
	if !n.Idle() {
		t.Error("a slot leaked")
	}
}

// Many uninvited nodes race for a small pool: it is never over-reserved, and
// every hold is given back.
func TestPoolRace(t *testing.T) {
	for _, hard := range []bool{false, true} {
		n, _, _ := poolNet(t, func(c *Config) { c.Concurrency = 64; c.OpenSlots = 64; c.OpenDailyHard = hard })
		now := time.Now()
		var mu sync.Mutex
		var got []ticket
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 200 {
			id := randomPeer(t)
			n.onProbation(id, now)
			n.rep.mu.Lock()
			n.rep.f.IDs[id.String()] = &repEntry{F: 1, G: 1}
			n.rep.mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if st, _, a := n.admit(id, "", now, 0, 30); st == 0 {
					mu.Lock()
					got = append(got, a.t)
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()
		var held int64
		for _, a := range got {
			if a.open {
				if a.poolReserved == 0 {
					t.Error("an open job holds nothing of the pool")
				}
				held += a.poolReserved
			}
		}
		if held > 100 {
			t.Errorf("pool of 100 handed out %d", held)
		}
		for _, a := range got {
			n.done(a, 0, now)
			if r := n.quota.Room(a.key, 1000, now); r != 1000 {
				t.Errorf("a hold was kept: room %d", r)
			}
		}
		if r := n.quota.Room(openPool, 100, now); r != 100 || n.inflight.Load() != 0 || n.openInflight.Load() != 0 {
			t.Errorf("pool room %d, inflight %d/%d", r, n.inflight.Load(), n.openInflight.Load())
		}
	}
}

// Graduations around midnight, and after a clock that ran ahead.
func TestGraduationDays(t *testing.T) {
	n := testNode(t, t.Context(), Config{Probation: time.Hour, ProbationCredits: 1, GraduationsDaily: 1})
	mid := time.Now().UTC().Truncate(24 * time.Hour)
	try := func(at time.Time) bool {
		id := randomPeer(t)
		n.onProbation(id, mid.Add(-24*time.Hour))
		n.repCharge(id, 5, at)
		return !n.onProbation(id, at)
	}
	for i, c := range []struct {
		at   time.Time
		want bool
	}{
		{mid.Add(-time.Minute), true}, {mid.Add(-time.Second), false},
		{mid.Add(time.Second), true}, {mid.Add(-time.Second), false}, {mid.Add(2 * time.Second), false},
		{mid.Add(72 * time.Hour), true}, {mid.Add(time.Hour), true}, {mid.Add(2 * time.Hour), false},
	} {
		if got := try(c.at); got != c.want {
			t.Errorf("step %d: graduated %v, want %v", i, got, c.want)
		}
	}
}

// Over real HTTP: a client that leaves at finish_reason, usage 300 ms later.
// Both sides must sign the reported usage.
func TestLeaveAtFinishSignsUsage(t *testing.T) {
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, rvText+rvStop)
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(w, rvUsage+rvDone)
	})
	boot := testNode(t, t.Context(), Config{})
	srv := servedBy(t, up, Config{Bootstrap: boot.Addrs()[:1]})
	client := testNode(t, t.Context(), Config{Bootstrap: boot.Addrs()[:1]})
	sees(t, client, "ds", 1)
	rvLeave(t, client, "/v1/chat/completions", rvStreamReq, "finish_reason\":\"stop")
	eventually(t, 8*time.Second, "no receipt", func() bool { return srv.receipts.Tally()[srv.host.ID().String()].Jobs == 1 })
	if c := srv.receipts.Tally()[srv.host.ID().String()].Credits; c != receipts.Price(40, 10) {
		t.Fatalf("credits %d", c)
	}
}

func rvLeave(t *testing.T, client *Node, path, body, at string) {
	t.Helper()
	gw := httptest.NewServer(client.Gateway())
	t.Cleanup(gw.Close)
	ctx, hang := context.WithCancel(t.Context())
	defer hang()
	req, _ := http.NewRequestWithContext(ctx, "POST", gw.URL+path, strings.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("%q %v", l, err)
		}
		if strings.Contains(l, at) {
			return
		}
	}
}

// rvRelay passes a fake TEE's answer on line by line; tail runs in place of
// everything after the finish_reason event.
func rvRelay(t *testing.T, tee *fakeTEE, tail func(w http.ResponseWriter, r *http.Request, rest []string)) *httptest.Server {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		out, _ := http.NewRequest(r.Method, tee.URL+r.URL.RequestURI(), strings.NewReader(string(b)))
		out.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(out)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		got, _ := io.ReadAll(resp.Body)
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		if r.URL.Path != "/v1/chat/completions" {
			w.Write(got)
			return
		}
		lines := strings.SplitAfter(string(got), "\n")
		for i, l := range lines {
			fmt.Fprint(w, l)
			if strings.Contains(l, `"finish_reason":"stop"`) {
				fmt.Fprint(w, "\n")
				w.(http.Flusher).Flush()
				tail(w, r, lines[i+1:])
				return
			}
		}
	}))
	t.Cleanup(up.Close)
	return up
}

func rvSealedStream() string {
	return fmt.Sprintf(`{"model":%q,"stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, protocol.SealedPrefix+labModel)
}

// A sealed answer whose client leaves at the end: honest server, right receipt.
func TestSealedLeaveAtFinish(t *testing.T) {
	fakeReports(t)
	for _, v21 := range []bool{false, true} {
		tee := newFakeTEE(t, labModel, v21)
		up := rvRelay(t, tee, func(w http.ResponseWriter, r *http.Request, rest []string) {
			for range 6 {
				time.Sleep(50 * time.Millisecond)
				fmt.Fprint(w, ": wait\n\n")
				w.(http.Flusher).Flush()
			}
			fmt.Fprint(w, strings.Join(rest, ""))
		})
		client, srv := sealedNet(t, up.URL, Config{})
		rvLeave(t, client, "/v1/chat/completions", rvSealedStream(), `"finish_reason":"stop"`)
		eventually(t, 8*time.Second, "no receipt", func() bool { return srv.receipts.Tally()[srv.host.ID().String()].Jobs == 1 })
		if c := srv.receipts.Tally()[srv.host.ID().String()].Credits; c != receipts.Price(5, 3) {
			t.Fatalf("v21=%v credits %d", v21, c)
		}
	}
}

// Under E2EE v2.1 every event is under the TEE's MAC, usage too, and a line
// that does not open earns no receipt. That must also hold when the local
// client left at finish_reason.
func TestSealedUsageAfterClientLeft(t *testing.T) {
	fakeReports(t)
	tee := newFakeTEE(t, labModel, true)
	up := rvRelay(t, tee, func(w http.ResponseWriter, r *http.Request, rest []string) {
		for range 6 { // until writes to the client that left fail
			time.Sleep(50 * time.Millisecond)
			fmt.Fprint(w, ": wait\n\n")
			w.(http.Flusher).Flush()
		}
		b, _ := json.Marshal(map[string]any{"id": "r1", "choices": []any{}, "usage": map[string]int{"prompt_tokens": 5, "completion_tokens": 9000}})
		fmt.Fprintf(w, "data: %s\n\n%s", b, rvDone)
	})
	client, srv := sealedNet(t, up.URL, Config{})
	rvLeave(t, client, "/v1/chat/completions", rvSealedStream(), `"finish_reason":"stop"`)
	time.Sleep(4 * time.Second)
	if c := srv.receipts.Tally()[srv.host.ID().String()]; c.Credits > 100 {
		t.Fatalf("the receipt says %d credits, want %d", c.Credits, receipts.Price(5, 3))
	}
}

// A line that does not open, after the text is complete, with a server that
// then holds the stream open: refused at once.
func TestSealedBadLineRefusedAtOnce(t *testing.T) {
	fakeReports(t)
	tee := newFakeTEE(t, labModel, true)
	up := rvRelay(t, tee, func(w http.ResponseWriter, r *http.Request, rest []string) {
		fmt.Fprint(w, "data: {\"id\":\"r1\",\"choices\":[]}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	client, srv := sealedNet(t, up.URL, Config{})
	start := time.Now()
	dropped, _ := aborted(client, "/v1/chat/completions", rvSealedStream())
	if d := time.Since(start); !dropped || d > 1500*time.Millisecond {
		t.Fatalf("dropped %v after %v", dropped, d)
	}
	time.Sleep(time.Second)
	if c := srv.receipts.Tally()[srv.host.ID().String()]; c.Jobs != 0 {
		t.Fatal("a receipt for a refused answer")
	}
}

// Leaving early, before the end, still stops the model server at once.
func TestLeaveEarlyStopsServer(t *testing.T) {
	gone := make(chan time.Time, 1)
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for r.Context().Err() == nil {
			fmt.Fprint(w, rvText)
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
		}
		gone <- time.Now()
	})
	boot := testNode(t, t.Context(), Config{})
	servedBy(t, up, Config{Bootstrap: boot.Addrs()[:1]})
	client := testNode(t, t.Context(), Config{Bootstrap: boot.Addrs()[:1]})
	sees(t, client, "ds", 1)
	rvLeave(t, client, "/v1/chat/completions", rvStreamReq, "hello")
	left := time.Now()
	select {
	case at := <-gone:
		if at.Sub(left) > 1500*time.Millisecond {
			t.Fatalf("stopped after %v", at.Sub(left))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("never stopped")
	}
}
