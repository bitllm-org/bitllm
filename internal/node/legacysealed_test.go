package node

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/protocol"
)

// A v0.6 sealed model asked for under its old name is still a sealed request
// (sealedModel maps it to tee/...), so the advice in an error must not name a
// plain model: whoever follows it would send the prompt in the clear.
func TestLegacySealedInsteadStaysSealed(t *testing.T) {
	const legacy = "phala/deepseek-v4.1-flash-1017-uncensored"
	n := clientNode(t)
	plain := randomPeer(t)
	ds := "ds"
	n.remember(plain, protocol.Announce{Models: []string{ds}, Free: 1, Max: 1})
	n.peerMem.answered(plain, ds, time.Now())
	body := `{"model":"` + legacy + `","messages":[]}`
	r := gwReq("POST", chatPath, strings.NewReader(body))
	w := httptest.NewRecorder()
	n.Gateway().ServeHTTP(w, r)
	if w.Code != 503 {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
	var v struct{ Error struct{ Message string } }
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(v.Error.Message, ds) || !strings.Contains(v.Error.Message, "tee/") {
		t.Fatalf("advice for a sealed model names a plain one: %q", v.Error.Message)
	}
}
