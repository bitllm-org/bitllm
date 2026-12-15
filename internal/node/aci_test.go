package node

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/aci"
	"github.com/bitllm-org/bitllm/internal/protocol"
)

const teeModel = "phala/deepseek-v4.1-flash-1017-uncensored"

// fakeTEE stands in for a TEE gateway: it serves a "report" carrying its E2EE
// key, opens sealed chat requests and seals its answers, with E2EE v2 or, when
// the request says so, v2.1.
type fakeTEE struct {
	*httptest.Server
	sv    aci.Service
	model string
	v21   bool // the report lists the key as a v2.1 key too

	mu      sync.Mutex
	got     []string         // every chat request as it arrived: what the relaying server could read
	sent    []string         // every answer as it left: what that server could read of it
	asked   []map[string]any // every request that opened, as the model would read it
	refused []string         // why each other request was refused, by its error type
}

// teeUpstream is a fake TEE that takes E2EE v2 only, as gateways did before
// v2.1. seen collects every request body it got.
func teeUpstream(t *testing.T) (*httptest.Server, *[]string) { return teeUpstreamFor(t, teeModel) }

// teeUpstreamFor is teeUpstream for any model name, with a key of its own.
func teeUpstreamFor(t *testing.T, teeModel string) (*httptest.Server, *[]string) {
	f := newFakeTEE(t, teeModel, false)
	return f.Server, &f.got
}

// said is the text of one message as the model reads it.
func said(content any) string {
	if s, ok := content.(string); ok {
		return s
	}
	b, _ := json.Marshal(content)
	return string(b)
}

func newFakeTEE(t *testing.T, model string, v21 bool) *fakeTEE {
	key, _ := ecdh.X25519().GenerateKey(rand.Reader)
	f := &fakeTEE{sv: aci.Service{Key: key, V2Only: !v21}, model: model, v21: v21}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprintf(w, `{"data":[{"id":%q}]}`, model)
		case "/v1/aci/attestation":
			json.NewEncoder(w).Encode(map[string]any{"key": fmt.Sprintf("%x", key.PublicKey().Bytes()), "nonce": r.URL.Query().Get("nonce"), "v21": v21})
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			defer f.mu.Unlock()
			f.got = append(f.got, string(raw))
			h := map[string]string{}
			for _, k := range append([]string{aci.HeaderRequestKey}, aci.HeaderNames...) {
				h[k] = r.Header.Get(k)
			}
			refuse := func(kind string) {
				f.refused = append(f.refused, kind)
				http.Error(w, fmt.Sprintf(`{"error":{"type":%q,"message":%q}}`, kind, kind), 400)
			}
			s, body, err := f.sv.Open(h, raw)
			if err != nil {
				refuse(err.Error())
				return
			}
			if p, _ := body["provider"].(map[string]any); p["aci_verified"] != true {
				refuse("e2ee_header_missing")
				return
			}
			f.asked = append(f.asked, body)
			var parts []string
			for _, m := range body["messages"].([]any) {
				if c := m.(map[string]any)["content"]; c != nil {
					parts = append(parts, said(c))
				}
			}
			answer := "you said: " + strings.Join(parts, " | ")
			tools, _ := body["tools"].([]any)
			finish := "stop"
			if len(tools) > 0 {
				finish = "tool_calls"
			}
			const args = `{"path":"secret-path"}`
			usage := map[string]any{"prompt_tokens": 5, "completion_tokens": 3}
			// send seals one answer object and writes it out.
			send := func(doc map[string]any, sse bool) {
				doc["id"] = "r1"
				if err := f.sv.Seal(s, doc); err != nil {
					t.Errorf("fake TEE: %v", err)
				}
				b, _ := json.Marshal(doc)
				f.sent = append(f.sent, string(b))
				if sse {
					fmt.Fprintf(w, "data: %s\n\n", b)
				} else {
					w.Write(b)
				}
			}
			if stream, _ := body["stream"].(bool); !stream {
				msg := map[string]any{"role": "assistant", "content": answer}
				if len(tools) > 0 {
					msg["tool_calls"] = []any{map[string]any{"id": "t1", "type": "function", "function": map[string]any{"name": "lookup", "arguments": args}}}
				}
				send(map[string]any{"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}}, "usage": usage}, false)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			delta := func(d map[string]any) {
				send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": d}}}, true)
			}
			delta(map[string]any{"role": "assistant", "content": ""})
			delta(map[string]any{"content": answer[:5]})
			delta(map[string]any{"content": answer[5:]})
			if len(tools) > 0 {
				delta(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "t1", "type": "function", "function": map[string]any{"name": "lookup", "arguments": ""}}}})
				delta(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": args[:9]}}}})
				delta(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": args[9:]}}}})
			}
			send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}}, true)
			// As a real gateway: usage only when the request asks for it.
			if so, _ := body["stream_options"].(map[string]any); so["include_usage"] == true {
				send(map[string]any{"choices": []any{}, "usage": usage}, true)
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

// fakeReport is verifyReport for the reports of fakeTEE.
func fakeReport(raw []byte, nonce string) (*aci.Verified, error) {
	var r struct {
		Key, Nonce string
		V21        bool
	}
	json.Unmarshal(raw, &r)
	if r.Nonce != nonce {
		return nil, fmt.Errorf("stale report")
	}
	var k []byte
	fmt.Sscanf(r.Key, "%x", &k)
	v := &aci.Verified{Key: k, NotAfter: time.Now().Add(time.Hour), RepoCommit: "abc123", TCB: "up-to-date"}
	if r.V21 {
		v.KeyV21 = k
	}
	return v, nil
}

func TestSealedEndToEnd(t *testing.T) {
	fakeReports(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	up, seen := teeUpstream(t)
	defer up.Close()
	boot := testNode(t, ctx, Config{})
	bs := boot.Addrs()[:1]
	server := testNode(t, ctx, Config{Bootstrap: bs, Upstream: up.URL + "/v1", E2EEOnly: true,
		Models: map[string]string{teeModel: teeModel}})
	client := testNode(t, ctx, Config{Bootstrap: bs})
	deadline := time.Now().Add(20 * time.Second)
	for len(client.candidates(protocol.SealedPrefix+teeModel)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("client never discovered the server's model")
		}
		time.Sleep(100 * time.Millisecond)
	}

	for _, stream := range []bool{false, true} {
		w := post(client, fmt.Sprintf(`{"model":%q,"stream":%v,"messages":[{"role":"system","content":"secret-sys"},{"role":"user","content":"secret-question"}]}`, teeModel, stream))
		if w.Code != 200 {
			t.Fatalf("stream=%v: %d %s", stream, w.Code, w.Body)
		}
		if h := w.Header().Get("X-BitLLM-TEE"); !strings.HasPrefix(h, "verified; e2ee=v2;") || !strings.Contains(h, "build=abc123") || !strings.Contains(h, "tcb=up-to-date") || strings.Contains(h, "tools=") {
			t.Fatalf("stream=%v: X-BitLLM-TEE %q", stream, h)
		}
		out := w.Body.String()
		if stream {
			var text strings.Builder
			for _, l := range strings.Split(out, "\n") {
				var c struct {
					Choices []struct {
						Delta struct{ Content string }
					}
				}
				if json.Unmarshal([]byte(strings.TrimPrefix(l, "data: ")), &c) == nil && len(c.Choices) > 0 {
					text.WriteString(c.Choices[0].Delta.Content)
				}
			}
			out = text.String()
		}
		if !strings.Contains(out, "you said: secret-sys | secret-question") {
			t.Fatalf("stream=%v: answer %q", stream, w.Body)
		}
	}
	// GET /status shows the TEE this client verified.
	if tee, _ := client.teeStatus()[protocol.SealedPrefix+teeModel].(map[string]any); tee == nil || tee["build"] != "abc123" {
		t.Fatalf("status tee: %v", client.teeStatus())
	}
	// What crossed the relaying server was sealed.
	for _, b := range *seen {
		if strings.Contains(b, "secret") {
			t.Fatalf("the server saw plaintext: %s", b)
		}
	}
	if len(*seen) != 2 {
		t.Fatalf("upstream got %d requests", len(*seen))
	}

	// A request in the clear, from a client that does not seal, is refused.
	_, _, err := func() (int, string, error) {
		w := httptest.NewRecorder()
		_, err := client.infer(ctx, server.host.ID(), "/chat/completions",
			[]byte(fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"plain"}]}`, teeModel)), false, w, 0)
		return 0, "", err
	}()
	if err == nil || !strings.Contains(err.Error(), "sealed") {
		t.Fatalf("plain request: %v", err)
	}
	if len(*seen) != 2 {
		t.Fatal("a plain request reached the TEE upstream")
	}

	// Tool definitions and tool calls are not sealed (E2EE v2): the answer's
	// tool call passes unchecked, and the header says tools went readable.
	w := post(client, fmt.Sprintf(`{"model":%q,"tools":[{"type":"function","function":{"name":"lookup"}}],"messages":[{"role":"user","content":"find a.txt"}]}`, teeModel))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"lookup"`) {
		t.Fatalf("tools offered: %d %s", w.Code, w.Body)
	}
	if h := w.Header().Get("X-BitLLM-TEE"); !strings.HasSuffix(h, "; tools=unsealed") {
		t.Fatalf("tools offered: X-BitLLM-TEE %q", h)
	}
}

// TestNewNodeQuota: a node first seen today gets --new-daily, and with
// --open-daily-hard a spent pool refuses rather than serving when idle.
func TestNewNodeQuota(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root := newEthKey(t)
	n := testNode(t, ctx, Config{Roots: []string{root.addr}, Open: true, OpenSlots: 2, OpenDaily: 100,
		FreeDaily: 50, NewDaily: 10, OpenDailyHard: true, QuotaNote: "Buy more at example.org", Concurrency: 3})
	now := time.Now()
	fresh, old := randomPeer(t), randomPeer(t)
	n.seen.at[old.String()] = now.Add(-48 * time.Hour).Unix()

	s, _, a := n.admit(fresh, "", now, 0, 0)
	if s != 0 || a.t.limit != 10 {
		t.Fatalf("new node: %d limit=%d, want the new-node quota 10", s, a.t.limit)
	}
	n.done(a.t, 10, now)
	if s, msg, _ := n.admit(fresh, "", now, 0, 0); s != 429 || !strings.Contains(msg, "example.org") {
		t.Fatalf("spent new node: %d %s", s, msg)
	}
	s, _, a = n.admit(old, "", now, 0, 0)
	if s != 0 || a.t.limit != 50 {
		t.Fatalf("old node: %d limit=%d, want 50", s, a.t.limit)
	}
	n.done(a.t, 50, now)
	// A day later the fresh node is no longer new.
	later := now.Add(25 * time.Hour)
	if !n.seen.isNew(randomPeer(t), later) || n.seen.isNew(fresh, later) {
		t.Fatal("first-seen age is wrong")
	}

	// Spend the pool (100): 10 + 50 used, 40 left.
	third := randomPeer(t)
	n.seen.at[third.String()] = now.Add(-48 * time.Hour).Unix()
	s, _, a = n.admit(third, "", now, 0, 40)
	if s != 0 {
		t.Fatalf("third: %d", s)
	}
	n.done(a.t, 40, now)
	fourth := randomPeer(t)
	if s, msg, _ := n.admit(fourth, "", now, 0, 0); s != 429 || msg != n.quotaMsg(msgPoolSpent) {
		t.Fatalf("spent pool: %d %s", s, msg)
	}
}
