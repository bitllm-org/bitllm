package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/peerstore"
)

// A model server that closes its stream cleanly after the first event, before
// finish_reason or [DONE], leaves a cut answer. The serving node knows it is
// cut (m.done is false) and must reset the peer's stream, not close it
// normally: "a cut answer must not end like a complete one". Nor may it charge
// the peer the prompt floor for a job its own server did not finish.
func TestUpstreamThatClosesEarlyIsCut(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"local-ds"}]}`)
			return
		}
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(200 * time.Millisecond) // a reset drops what the peer has not read yet
		// The model server returns here, closing its stream cleanly, without
		// finish_reason or [DONE].
	}))
	defer up.Close()

	n := servedBy(t, up, Config{})
	h := rawPeer(t, n, nil, "")
	req := inferReq{Path: "/chat/completions",
		Body: json.RawMessage(`{"model":"ds","stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("x", 16000) + `"}]}`)}
	s := openInfer(t, h, n, protocol.InferProto2, req, true)
	br := bufio.NewReader(s)
	if _, hdr := readHdr(t, br, s, 10*time.Second); hdr.Status != 200 {
		t.Fatalf("header: %+v", hdr)
	}
	s.SetReadDeadline(time.Now().Add(10 * time.Second))
	body, err := io.ReadAll(br)
	if err == nil {
		t.Errorf("a stream cut by the upstream ended like a complete answer: %q", body)
	}
	if !strings.Contains(string(body), `"hi"`) {
		t.Errorf("the first event did not reach the peer: %q", body)
	}
	eventually(t, 5*time.Second, "slot not given back", n.Idle)
	if used := n.quota.Used("node:"+h.ID().String(), time.Now()); used != 0 {
		t.Errorf("the peer was charged %d for an answer the upstream cut (served 2 bytes)", used)
	}
}

// TestOwnServerBreakingOffIsAnError: our own model server drops the connection in
// the middle of an answer. The local client asked our gateway, which is the
// only place that can still tell it: nothing of the answer reached the client
// yet, so a failed generation must not be answered as a 200 whose body is an
// empty one. The peer path fails over before the first byte for the same reason
// (TestFailoverBeforeFirstByte) and aborts the connection once bytes have gone
// out (TestCutStreamAborts).
func TestOwnServerBreakingOffIsAnError(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "non-stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			half := `{"choices":[{"message":{"content":"hel`
			ctype := "application/json"
			if stream {
				half = "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n"
				ctype = "text/event-stream"
			}
			models := `{"data":[{"id":"local-ds"}]}`
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/models" {
					fmt.Fprint(w, models)
					return
				}
				conn, buf, err := w.(http.Hijacker).Hijack()
				if err != nil {
					return
				}
				defer conn.Close()
				fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Type: %s\r\nContent-Length: 4096\r\n\r\n%s", ctype, half)
				buf.Flush()
			}))
			t.Cleanup(up.Close)
			n := servedBy(t, up, Config{})
			gw := gatewayOf(t, n)
			body := `{"model":"ds","messages":[]}`
			if stream {
				body = `{"model":"ds","stream":true,"messages":[]}`
			}
			got, _, out, readErr := ask(t, gw, chatPath, body)
			if stream {
				if readErr == nil && !strings.Contains(out, "[DONE]") {
					t.Fatalf("cut stream ended cleanly as %d %q: the client cannot tell it was cut", got, out)
				}
				return
			}
			if got == 200 {
				t.Fatalf("a generation the model server cut mid-answer was answered as 200 with body %q", out)
			}
			if readErr != nil {
				t.Fatalf("status %d but reading the error failed: %v (%q)", got, readErr, out)
			}
		})
	}
}

// TestShareCountsCompletionsWithoutUsage: a /completions stream answered without a
// usage report is still a job this server finished for a peer, so the sharing
// session the operator reads (GET /share, `bitllm share`) must count it and the
// node that asked.
func TestShareCountsCompletionsWithoutUsage(t *testing.T) {
	const piece = "0123456789012345678901234567890123456789" // 40 characters
	const pieces = 5
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"local-ds"}]}`)
			return
		}
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for range pieces {
			fmt.Fprintf(w, "data: {\"id\":\"x\",\"object\":\"text_completion\",\"choices\":[{\"text\":%q,\"index\":0,\"finish_reason\":null}]}\n\n", piece)
		}
		fmt.Fprint(w, "data: {\"id\":\"x\",\"choices\":[{\"text\":\"\",\"index\":0,\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	server := testNode(t, t.Context(), Config{Upstream: up.URL + "/v1",
		Models: map[string]string{"m": "local-ds"}, FreeDaily: 30})
	client := testNode(t, t.Context(), Config{})
	client.host.Peerstore().AddAddrs(server.host.ID(), server.host.Addrs(), peerstore.PermanentAddrTTL)
	client.remember(server.host.ID(), protocol.Announce{Version: "test", Models: []string{"m"}, Free: 1, Max: 8})

	gw := gatewayOf(t, client)
	got, _, body, err := ask(t, gw, "/v1/completions", `{"model":"m","stream":true,"prompt":"hi"}`)
	if err != nil || got != 200 || body == "" {
		t.Fatalf("got %d %.300q, %v", got, body, err)
	}
	key := "node:" + client.host.ID().String()
	eventually(t, 10*time.Second, "the job did not finish", func() bool {
		return server.quota.Used(key, time.Now()) > 0
	})

	w := httptest.NewRecorder()
	server.Gateway().ServeHTTP(w, gwReq("GET", "/share", nil))
	if w.Code != 200 {
		t.Fatalf("GET /share: %d %s", w.Code, w.Body)
	}
	var v struct {
		Session *struct {
			Jobs  int64 `json:"jobs"`
			Nodes int   `json:"nodes"`
		} `json:"session"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v.Session == nil {
		t.Fatalf("GET /share: %s", w.Body)
	}
	if v.Session.Jobs != 1 || v.Session.Nodes != 1 {
		t.Fatalf("a /completions answer this server finished is not in the sharing session: jobs %d, nodes %d (%s)",
			v.Session.Jobs, v.Session.Nodes, w.Body)
	}
}

func TestLateRequestKeepsTheDaysGraduations(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{
		Roots: testRoots, Open: true, OpenSlots: 8, Concurrency: 8,
		FreeDaily: 1000, Probation: time.Hour, GraduationsDaily: 1,
	})
	dayMidnight := time.Now().UTC().Truncate(24 * time.Hour)
	seed := dayMidnight.Add(10 * time.Hour)
	tomorrow := dayMidnight.Add(24*time.Hour + time.Second)
	stale := dayMidnight.Add(24*time.Hour - time.Second)
	tomorrow2 := tomorrow.Add(time.Second)

	b, c, d := randomPeer(t), randomPeer(t), randomPeer(t)
	for _, p := range []peer.ID{b, c, d} {
		st, msg, a := n.admitWithAddr(p, "", "m", seed, 0, 0)
		if st != 0 || a.w != nil {
			t.Fatalf("seed admit: %d %s", st, msg)
		}
		n.done(a.t, 0, seed)
	}
	st, msg, ab := n.admitWithAddr(b, "", "m", tomorrow, 0, 0)
	if st != 0 || ab.w != nil {
		t.Fatalf("b admit: %d %s", st, msg)
	}
	if ab.t.probation {
		t.Fatal("b did not graduate on the new day")
	}
	n.done(ab.t, 0, tomorrow)
	st, msg, ac := n.admitWithAddr(c, "", "m", stale, 0, 0)
	if st != 0 || ac.w != nil {
		t.Fatalf("c admit: %d %s", st, msg)
	}
	n.done(ac.t, 0, tomorrow)
	st, msg, ad := n.admitWithAddr(d, "", "m", tomorrow2, 0, 0)
	if st != 0 || ad.w != nil {
		t.Fatalf("d admit: %d %s", st, msg)
	}
	if !ad.t.probation {
		t.Fatal("d graduated too: the stale reading reset the new day graduation cap")
	}
	n.done(ad.t, 0, tomorrow2)
}

// The usage chunk comes after finish_reason. A client that leaves in between
// must not cost the server its receipt.
func TestReceiptWhenClientLeavesAtFinish(t *testing.T) {
	setVar(t, &peerGonePoll, time.Hour)
	ctx := t.Context()
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseNow()

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprint(w, `{"data":[{"id":"local-ds"}]}`)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			w.(http.Flusher).Flush()
			<-release
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":40,\"completion_tokens\":10}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			w.(http.Flusher).Flush()
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	boot := testNode(t, ctx, Config{})
	server := testNode(t, ctx, Config{Bootstrap: boot.Addrs()[:1], Upstream: up.URL + "/v1",
		Models: map[string]string{"m": "local-ds"}, FreeDaily: 30})
	client := testNode(t, ctx, Config{Bootstrap: boot.Addrs()[:1]})

	deadline := time.Now().Add(20 * time.Second)
	for len(client.candidates("m")) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("client never discovered the server")
		}
		time.Sleep(50 * time.Millisecond)
	}

	reqCtx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()
	inner := client.Gateway()
	var doneOnce sync.Once
	handlerDone := make(chan struct{})
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(w, r.WithContext(reqCtx))
		doneOnce.Do(func() { close(handlerDone) })
	}))
	defer gw.Close()

	body := `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	req, _ := http.NewRequestWithContext(ctx, "POST", gw.URL+"/v1/chat/completions", strings.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("request: %v %v", resp, err)
	}
	br := bufio.NewReader(resp.Body)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("reading answer: %v", err)
		}
		if strings.Contains(line, `"finish_reason":"stop"`) {
			break
		}
	}
	// The local client is done at finish_reason and leaves.
	cancelReq()
	resp.Body.Close()
	// The usage follows a moment later.
	time.Sleep(200 * time.Millisecond)
	releaseNow()
	select {
	case <-handlerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("gateway did not return after the local client left at finish_reason")
	}

	srvID := server.host.ID().String()
	completeDeadline := time.Now().Add(5 * time.Second)
	for {
		if c := server.receipts.Tally()[srvID]; c.Jobs >= 1 {
			return
		}
		if time.Now().After(completeDeadline) {
			t.Fatalf("no receipt for the answer that reached finish_reason: %+v", server.receipts.Tally())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestParallelRequestsShareTheLastOfThePool(t *testing.T) {
	t.Parallel()
	root := newEthKey(t)
	const daily = int64(1)
	n := testNode(t, t.Context(), Config{Roots: []string{root.addr}, Concurrency: 8, Open: true, OpenSlots: 8, OpenDaily: daily, FreeDaily: 1000})
	now := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	const N = 6
	peers := make([]peer.ID, N)
	for i := range peers {
		peers[i] = randomPeer(t)
	}
	n.throttleFile.mu.Lock()
	type res struct {
		st  int
		msg string
		a   admission
	}
	out := make(chan res, N)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range peers {
		wg.Add(1)
		go func(p peer.ID) {
			defer wg.Done()
			<-start
			st, msg, a := n.admitWithAddr(p, "", "m", now, 0, daily)
			out <- res{st, msg, a}
		}(peers[i])
	}
	close(start)
	deadline := time.Now().Add(10 * time.Second)
	for {
		buf := make([]byte, 64<<20) // the other tests' nodes have many goroutines
		k := runtime.Stack(buf, true)
		if strings.Count(string(buf[:k]), "(*Node).fileThrottled") >= N {
			break
		}
		if time.Now().After(deadline) {
			n.throttleFile.mu.Unlock()
			t.Fatal("requests never reached fileThrottled")
		}
		time.Sleep(50 * time.Millisecond)
	}
	n.throttleFile.mu.Unlock()
	wg.Wait()
	close(out)
	var open int
	var held []ticket
	for r := range out {
		if r.st == 429 && r.msg == msgUninvited {
			continue // like any uninvited node once the pool is used up and the server is not idle
		}
		if r.st != 0 {
			t.Fatalf("admission refused: %d %s", r.st, r.msg)
		}
		held = append(held, r.a.t)
		if r.a.t.open {
			open++
		}
	}
	for _, tk := range held {
		n.done(tk, 0, now)
	}
	if open != 1 {
		t.Fatalf("%d jobs were admitted as open against an open pool of %d credit(s), want 1", open, daily)
	}
}

func answersWith(t *testing.T, answer func(w http.ResponseWriter, r *http.Request, stream bool)) *httptest.Server {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"local-ds"}]}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		answer(w, r, bytes.Contains(b, []byte(`"stream":true`)))
	}))
	t.Cleanup(up.Close)
	return up
}

func plainAsk(path string, stream bool) string {
	in := `"messages":[{"role":"user","content":"` + strings.Repeat("word ", 200) + `"}]`
	if path == "/v1/completions" {
		in = `"prompt":"` + strings.Repeat("word ", 200) + `"`
	}
	return fmt.Sprintf(`{"model":"ds","stream":%v,"max_tokens":50,%s}`, stream, in)
}

// An answer that ends in good order but too early is not a whole one.
func TestOwnServerEndingEarlyIsAnError(t *testing.T) {
	for _, c := range []struct {
		name, body string
		stream     bool
	}{
		{"stream cut after a delta", eventDelta, true},
		{"empty stream", "", true},
		{"empty json", "", false},
		{"truncated json", answerJSON[:20], false},
	} {
		t.Run(c.name, func(t *testing.T) {
			up := answersWith(t, func(w http.ResponseWriter, _ *http.Request, _ bool) {
				io.WriteString(w, c.body)
				w.(http.Flusher).Flush()
			})
			n := servedBy(t, up, Config{})
			gw := gatewayOf(t, n)
			eventually(t, 5*time.Second, "own", func() bool { return n.ownModel("ds") })
			st, _, out, err := ask(t, gw, chatPath, plainAsk(chatPath, c.stream))
			t.Logf("status %d body %q err %v", st, out, err)
			if st == 200 && err == nil {
				t.Errorf("an unfinished answer reached the local client as a whole one: %d %q", st, out)
			}
		})
	}
}

func TestShareCountsBothShapes(t *testing.T) {
	for _, stream := range []bool{true, false} {
		t.Run(fmt.Sprint("stream=", stream), func(t *testing.T) {
			text := strings.Repeat("abcd", 50)
			up := answersWith(t, func(w http.ResponseWriter, _ *http.Request, s bool) {
				if s {
					fmt.Fprintf(w, "data: {\"choices\":[{\"text\":%q,\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", text)
				} else {
					fmt.Fprintf(w, `{"choices":[{"text":%q,"finish_reason":"stop"}]}`, text)
				}
			})
			n := servedBy(t, up, Config{})
			h := rawPeer(t, n, nil, "")
			s := openInfer(t, h, n, protocol.InferProto2, inferReq{Job: "j", Path: "/completions", Body: json.RawMessage(plainAsk("/v1/completions", stream))}, true)
			io.Copy(io.Discard, s)
			time.Sleep(300 * time.Millisecond)
			_, a := shareCall(t, n, "")
			t.Logf("%+v", *a.Session)
			if a.Session.Jobs != 1 || a.Session.Completion != 50 {
				t.Errorf("report %+v, want 1 job of 50 tokens", *a.Session)
			}
		})
	}
}

func teeWithTail(t *testing.T, tee *fakeTEE, after func(w http.ResponseWriter, r *http.Request, rest []byte)) *httptest.Server {
	p := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		out, _ := http.NewRequest(r.Method, tee.URL+r.URL.RequestURI(), bytes.NewReader(b))
		out.Header = r.Header.Clone()
		resp, err := http.DefaultClient.Do(out)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		got, _ := io.ReadAll(resp.Body)
		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		w.WriteHeader(resp.StatusCode)
		i := bytes.Index(got, []byte(`"finish_reason":"`))
		if i < 0 || !bytes.HasPrefix(got, []byte("data:")) {
			w.Write(got)
			return
		}
		i += bytes.Index(got[i:], []byte("\n\n")) + 2
		w.Write(got[:i])
		w.(http.Flusher).Flush()
		after(w, r, got[i:])
	}))
	t.Cleanup(p.Close)
	return p
}

// A sealed answer that stops opening after its text is refused at once.
func TestSealedAnswerThatStopsOpening(t *testing.T) {
	fakeReports(t)
	tee := newFakeTEE(t, labModel, true)
	px := teeWithTail(t, tee, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		io.WriteString(w, `data: {"id":"r1","choices":[{"index":0,"delta":{"content":"FORGED"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		select { // and nothing more: the stream stays open
		case <-r.Context().Done():
		case <-time.After(12 * time.Second):
		}
	})
	client, _ := sealedNet(t, px.URL, Config{})
	gw := gatewayOf(t, client)
	at := time.Now()
	st, _, out, err := ask(t, gw, chatPath, sealedAsk(chatPath, true, false))
	took := time.Since(at)
	t.Logf("%d err %v after %v", st, err, took)
	if strings.Contains(out, "FORGED") || err == nil {
		t.Errorf("not refused: %q", out)
	}
	if took > 3*time.Second {
		t.Errorf("the failed check reached the client only after %v, when the server closed the stream", took)
	}
}
