package node

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestAskPeerOwnModel: X-Bitllm-Ask-Peer names the one server to ask. A
// client testing that server's copy of a model must get that server's answer
// and not this node's own upstream answering in its place.
func TestAskPeerOwnModel(t *testing.T) {
	up := mockUpstream(t, "local-m") // answers "hello world"
	defer up.Close()
	n := testNode(t, t.Context(), Config{Upstream: up.URL + "/v1", Models: map[string]string{"m": "local-m"}})
	sp := addScriptedPeer(t, n, "m", 1, honestAnswer) // answers "ok"
	r := gwReq("POST", chatPath, strings.NewReader(chatBody))
	r.Header.Set(askPeerHeader, sp.id.String())
	w := httptest.NewRecorder()
	n.Gateway().ServeHTTP(w, r)
	if w.Code != 200 || w.Header().Get("X-Bitllm-Peer") != sp.id.String() || sp.streams.Load() != 1 ||
		!strings.Contains(w.Body.String(), `"content":"ok"`) {
		t.Fatalf("named %s: got %d %q from %q with %d streams at the named server",
			sp.id, w.Code, w.Body, w.Header().Get("X-Bitllm-Peer"), sp.streams.Load())
	}
}

// TestAskPeerWaitsForNamed: a request that names one server right after
// start waits for that server within the startup window, rather than stopping
// the wait as soon as any server of the model is known.
func TestAskPeerWaitsForNamed(t *testing.T) {
	setVar(t, &startupWait, 3*time.Second)
	setVar(t, &startupPoll, 20*time.Millisecond)
	client := clientNode(t)
	gatewayOf(t, client)
	addScriptedPeer(t, client, "m", 1, honestAnswer) // another server, known already
	named := addScriptedPeer(t, client, "m", 1, honestAnswer)
	client.mu.Lock()
	delete(client.peers, named.id) // not heard of yet
	client.mu.Unlock()
	time.AfterFunc(150*time.Millisecond, func() { named.announce(client, "m", 1) })
	r := gwReq("POST", chatPath, strings.NewReader(chatBody))
	r.Header.Set(askPeerHeader, named.id.String())
	w := httptest.NewRecorder()
	client.Gateway().ServeHTTP(w, r)
	if w.Code != 200 || w.Header().Get("X-Bitllm-Peer") != named.id.String() || named.streams.Load() != 1 {
		t.Fatalf("named %s: got %d %q from %q with %d streams at the named server",
			named.id, w.Code, w.Body, w.Header().Get("X-Bitllm-Peer"), named.streams.Load())
	}
}
