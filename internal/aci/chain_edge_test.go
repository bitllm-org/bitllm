package aci

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const phalaAppID = "89c51ab856bee41efe78c40309a4deb277a02a0f"

// TestComposeAllowedBadInput: an app id or compose hash of the wrong length or
// not hex is refused before any endpoint is asked.
func TestComposeAllowedBadInput(t *testing.T) {
	c := &ChainAllowlist{Quorum: 1}
	for name, tc := range map[string][2]string{
		"short app id":       {"89c5", compose9bbd127},
		"short compose hash": {phalaAppID, "abcd"},
		"app id not hex":     {strings.Repeat("z", 40), compose9bbd127},
		"compose not hex":    {phalaAppID, strings.Repeat("z", 64)},
	} {
		listed, err := c.ComposeAllowed(context.Background(), tc[0], tc[1])
		if err == nil || listed || !strings.Contains(err.Error(), "bad app id or compose hash") {
			t.Errorf("%s: listed %v err %v", name, listed, err)
		}
	}
}

// TestComposeAllowedEndpointErrors: each kind of endpoint failure is left out
// of the count, and fewer than Quorum answers is an error naming them.
func TestComposeAllowedEndpointErrors(t *testing.T) {
	yes := "0x" + strings.Repeat("0", 63) + "1"
	newServer := func(h http.HandlerFunc) string {
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		return s.URL
	}
	invalidJSON := newServer(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not json"))
	})
	rpcError := newServer(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"execution reverted"}}`))
	})
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closed.URL
	closed.Close()

	for name, tc := range map[string]struct {
		rpcs []string
		want string
	}{
		"invalid url":  {[]string{"http://[::1"}, "could not read"},
		"closed port":  {[]string{closedURL}, "could not read"},
		"invalid json": {[]string{invalidJSON}, "could not read"},
		"rpc error":    {[]string{rpcError}, "rpc error"},
	} {
		listed, err := (&ChainAllowlist{RPCs: tc.rpcs, Quorum: 1}).ComposeAllowed(context.Background(), phalaAppID, compose9bbd127)
		if err == nil || listed || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: listed %v err %v, want %q", name, listed, err, tc.want)
		}
	}

	// A quorum of zero still needs one answer.
	listed, err := (&ChainAllowlist{RPCs: []string{rpcServer(t, yes)}, Quorum: 0}).ComposeAllowed(context.Background(), phalaAppID, compose9bbd127)
	if err != nil || !listed {
		t.Fatalf("quorum 0: listed %v err %v", listed, err)
	}
}

// TestComposeAllowedRequest: ComposeAllowed posts one eth_call for the app's
// allowedComposeHashes(compose) at latest.
func TestComposeAllowedRequest(t *testing.T) {
	type captured struct {
		contentType string
		body        []byte
	}
	ch := make(chan captured, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		ch <- captured{r.Header.Get("Content-Type"), b}
		w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x` + strings.Repeat("0", 63) + `1"}`))
	}))
	t.Cleanup(srv.Close)

	listed, err := (&ChainAllowlist{RPCs: []string{srv.URL}, Quorum: 1}).ComposeAllowed(context.Background(), phalaAppID, compose9bbd127)
	if err != nil || !listed {
		t.Fatalf("listed %v err %v", listed, err)
	}
	got := <-ch
	if got.contentType != "application/json" {
		t.Errorf("Content-Type %q", got.contentType)
	}
	var req struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  []any  `json:"params"`
	}
	if err := json.Unmarshal(got.body, &req); err != nil {
		t.Fatalf("request body: %v", err)
	}
	if req.JSONRPC != "2.0" || req.ID != 1 || req.Method != "eth_call" || len(req.Params) != 2 || req.Params[1] != "latest" {
		t.Fatalf("request %+v", req)
	}
	call, ok := req.Params[0].(map[string]any)
	if !ok || call["to"] != "0x"+phalaAppID || call["data"] != "0x"+selAllowedComposeHashes+compose9bbd127 {
		t.Fatalf("call %v", req.Params[0])
	}
}
