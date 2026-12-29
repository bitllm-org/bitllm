package node

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/bitllm-org/bitllm/internal/receipts"
	"github.com/libp2p/go-libp2p/core/peerstore"
)

// A legacy /completions stream whose model server ignores include_usage is
// billed the same way as a chat stream: four characters per completion token.
// The answer's text of that shape is choices[].text, and it is what the model
// wrote.
func TestCompletionsTextIsMetered(t *testing.T) {
	const piece = "0123456789012345678901234567890123456789" // 40 characters
	const pieces = 5                                         // 200 characters of answer: 50 tokens
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			fmt.Fprint(w, `{"data":[{"id":"local-ds"}]}`)
			return
		}
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		// A model server that does not report usage, as the meter expects.
		for range pieces {
			fmt.Fprintf(w, "data: {\"id\":\"x\",\"object\":\"text_completion\",\"choices\":[{\"text\":%q,\"index\":0,\"finish_reason\":null}]}\n\n", piece)
		}
		fmt.Fprint(w, "data: {\"id\":\"x\",\"object\":\"text_completion\",\"choices\":[{\"text\":\"\",\"index\":0,\"finish_reason\":\"stop\"}]}\n\n")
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
	if err != nil || got != 200 || !strings.Contains(body, piece) {
		t.Fatalf("got %d %.300q, %v", got, body, err)
	}
	// The quota is charged; the receipt stays as every version computes it, or a
	// server and a client of different versions would not agree on one.
	want := receipts.Price(0, int64(pieces*len(piece)/4))
	eventually(t, 10*time.Second, "the answer was not charged", func() bool {
		return server.quota.Used("node:"+client.host.ID().String(), time.Now()) >= want
	})
	srvID := server.host.ID().String()
	eventually(t, 10*time.Second, "the server got no countersigned receipt", func() bool {
		return server.receipts.Tally()[srvID].Jobs > 0
	})
}
