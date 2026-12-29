package node

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/bitllm-org/bitllm/internal/netmap"
	"github.com/bitllm-org/bitllm/internal/protocol"
)

// A peer's announce that names the same model more than once still speaks of
// one node serving that model: the map counts a node once per model it serves.
func TestDuplicateModelsCountNodeOnce(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{})
	n.remember(randomPeer(t), protocol.Announce{Models: []string{"m", "m", "m"}, Free: 1, Max: 2, Loc: "u33"})
	w := httptest.NewRecorder()
	n.Gateway().ServeHTTP(w, gwReq("GET", "/network", nil))
	var v netmap.View
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	if v.Nodes != 1 || v.Free != 1 || v.Max != 2 {
		t.Fatalf("totals: nodes %d free %d max %d, want 1 1 2", v.Nodes, v.Free, v.Max)
	}
	if len(v.Models) != 1 || v.Models[0].Nodes != 1 || v.Models[0].Free != 1 || v.Models[0].Max != 2 {
		t.Fatalf("models: %+v, want m counted once", v.Models)
	}
	if len(v.Cells) != 1 || v.Cells[0].Nodes != 1 || v.Cells[0].Models["m"] != 1 {
		t.Fatalf("cells: %+v", v.Cells)
	}
}
