package node

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/protocol"
)

func r2Ask(t *testing.T, ans, req string, dirty bool) (int, string, string, error) {
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, ans)
		w.(http.Flusher).Flush()
		if dirty {
			panic(http.ErrAbortHandler)
		}
	})
	n := servedBy(t, up, Config{})
	gw := httptest.NewServer(n.Gateway())
	defer gw.Close()
	resp, err := http.Post(gw.URL+"/v1/chat/completions", "application/json", strings.NewReader(req))
	if err != nil {
		return 0, "", "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header.Get("Content-Type"), string(b), err
}

const r2Plain = `{"model":"ds","messages":[{"role":"user","content":"hi"}]}`

// Some servers write "finish_reason":"" in every event until the last. That is
// not the end (meter.sseLine knows it), so a stream cut there is an error.
func TestEmptyFinishReasonIsNotTheEnd(t *testing.T) {
	const ev = `data: {"choices":[{"delta":{"content":"hel"},"finish_reason":""}]}` + "\n\n"
	for _, dirty := range []bool{false, true} {
		if code, _, body, err := r2Ask(t, ev, rvStreamReq, dirty); code == 200 && err == nil {
			t.Errorf("dirty=%v: a cut answer passed as whole: %q", dirty, body)
		}
	}
}

// A document cut just after an inner brace is not whole.
func TestJSONCutAfterInnerBrace(t *testing.T) {
	const cut = `{"choices":[{"index":0,"message":{"role":"assistant","content":"hel"}`
	for _, req := range []string{r2Plain, rvStreamReq} {
		if code, _, body, err := r2Ask(t, cut, req, false); code == 200 && err == nil {
			t.Errorf("a cut answer passed as whole: %q", body)
		}
	}
}

// White space before the document changes nothing.
func TestJSONToStreamAfterWhitespace(t *testing.T) {
	const doc = "\n" + `{"choices":[{"message":{"content":"x"},"finish_reason":null}]}`
	if code, _, body, err := r2Ask(t, doc, rvStreamReq, false); code != 200 || err != nil || body != doc {
		t.Fatalf("a whole answer became an error: %d %v %q", code, err, body)
	}
}

// A server that always streams answers a plain request with a whole stream.
func TestStreamToPlainRequest(t *testing.T) {
	ans := rvText + rvStop + rvDone
	if code, _, body, err := r2Ask(t, ans, r2Plain, false); code != 200 || err != nil || body != ans {
		t.Fatalf("a whole answer became an error: %d %v %q", code, err, body)
	}
}

// Controls: what must hold.
func TestHolds(t *testing.T) {
	quoted := `data: {"choices":[{"delta":{"content":"say \"finish_reason\":\"stop\" now"},"finish_reason":null}]}` + "\n\n"
	big := `{"choices":[{"message":{"content":"` + strings.Repeat("x", 20<<20) + `"}}]}`
	for _, c := range []struct {
		name, ans, req string
		dirty, ok      bool
		ct             string
	}{
		{"text that quotes the field", quoted, rvStreamReq, false, false, ""},
		{"empty stream", "", rvStreamReq, false, false, ""},
		{"empty json", "", r2Plain, false, false, ""},
		{"json cut in text", `{"choices":[{"message":{"content":"a }`, r2Plain, true, false, ""},
		{"json cut at a brace, dirty", `{"choices":[{"message":{"content":"a"}`, r2Plain, true, false, ""},
		{"whole json, dirty close", `{"choices":[]}`, r2Plain, true, true, "application/json"},
		{"json to stream", `{"choices":[]}`, rvStreamReq, false, true, "application/json"},
		{"20 MB json", big, r2Plain, false, true, "application/json"},
		{"20 MB line", "data: " + big + "\n\n" + rvDone, rvStreamReq, false, true, "text/event-stream"},
		{"stream", rvText + rvStop, rvStreamReq, true, true, "text/event-stream"},
	} {
		code, ct, body, err := r2Ask(t, c.ans, c.req, c.dirty)
		if got := code == 200 && err == nil; got != c.ok || got && (body != c.ans || ct != c.ct) {
			t.Errorf("%s: %d %q %v, %d bytes", c.name, code, ct, err, len(body))
		}
	}
}

// Each event reaches the local client as it comes, and a client that leaves
// stops our server, streamed or while a document is still being written.
func TestOwnSlowAndLeave(t *testing.T) {
	gone := make(chan struct{}, 2)
	up := rvUp(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, rvText)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		gone <- struct{}{}
	})
	n := servedBy(t, up, Config{})
	rvLeave(t, n, "/v1/chat/completions", rvStreamReq, "hello") // hangs if the event is held back
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("our server still works")
	}
	eventually(t, 5*time.Second, "slot kept", n.Idle)
}

// A sealed answer that cannot be handed on as a message is refused at once,
// also when that shows in the event that carries finish_reason and the server
// then keeps its stream open.
func TestBadMessageRefusedAtOnce(t *testing.T) {
	fakeReports(t)
	call := func(i int, finish string) string {
		return fmt.Sprintf(`data: {"id":"x","choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"id":"t%d","type":"function","function":{"name":"f","arguments":"{}"}}]},"finish_reason":%s}]}`+"\n\n", i, i, finish)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			fmt.Fprintf(w, `{"data":[{"id":%q}]}`, labModel)
		case "/v1/aci/attestation":
			json.NewEncoder(w).Encode(map[string]string{"key": strings.Repeat("ab", 32), "nonce": r.URL.Query().Get("nonce")})
		default:
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, call(0, "null")+call(1, "null")+call(0, `"tool_calls"`))
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-time.After(6 * time.Second):
			}
		}
	}))
	defer up.Close()
	client, _ := sealedNet(t, up.URL, Config{})
	start := time.Now()
	dropped, w := aborted(client, "/v1/messages", fmt.Sprintf(`{"model":%q,"stream":true,"max_tokens":16,"tools":[{"name":"f","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`, protocol.SealedPrefix+labModel))
	if d := time.Since(start); !dropped || d > 3*time.Second {
		t.Fatalf("dropped=%v after %v: %d %s", dropped, d, w.Code, w.Body)
	}
}
