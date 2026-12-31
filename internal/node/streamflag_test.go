package node

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The answer's shape is read from the peer's stream field, so it must be one
// that every model server reads as we do.
func TestPeerStreamFlagIsABool(t *testing.T) {
	var asked atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Write([]byte(`{"data":[{"id":"local-ds"}]}`))
			return
		}
		asked.Add(1)
		w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"content":[{"type":"text","text":"ok"}],"usage":{"prompt_tokens":4,"completion_tokens":1}}`))
	}))
	defer up.Close()
	n := servedBy(t, up, Config{FreeDaily: 1_000_000})
	h := rawPeer(t, n, nil, "")
	for _, path := range []string{"/chat/completions", "/completions", "/messages"} {
		for _, v := range []string{`"true"`, `"false"`, `1`, `0`, `[]`, `{}`} {
			before := asked.Load()
			hdr := askPeer(t, h, n, path, `{"model":"ds","max_tokens":9,"stream":`+v+`,"prompt":"hi","messages":[{"role":"user","content":"hi"}]}`)
			if hdr.Status != 400 || !strings.Contains(hdr.Error, "stream") || asked.Load() != before {
				t.Errorf("%s stream %s: %+v, model server asked %d times", path, v, hdr, asked.Load()-before)
			}
		}
		for _, v := range []string{`false`, `null`} {
			if hdr := askPeer(t, h, n, path, `{"model":"ds","max_tokens":9,"stream":`+v+`,"prompt":"hi","messages":[{"role":"user","content":"hi"}]}`); hdr.Status != 200 {
				t.Errorf("%s stream %s: %+v", path, v, hdr)
			}
		}
	}
	eventually(t, 10*time.Second, "slot not given back", n.Idle)
}
