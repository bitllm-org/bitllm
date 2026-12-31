package node

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const cutRequest = `{"model":"ds","stream":true,"messages":[{"role":"user","content":"hi"}]}`

// modelServer lists one model and answers every request with h.
func modelServer(t *testing.T, h http.HandlerFunc) *httptest.Server {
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

type servedPair struct{ srv, client *Node }

func newServedPair(t *testing.T, h http.HandlerFunc) servedPair {
	up := modelServer(t, h)
	boot := testNode(t, t.Context(), Config{})
	srv := servedBy(t, up, Config{Bootstrap: boot.Addrs()[:1], FreeDaily: 1 << 40, Concurrency: 16})
	client := testNode(t, t.Context(), Config{Bootstrap: boot.Addrs()[:1]})
	sees(t, client, "ds", 1)
	return servedPair{srv, client}
}

func (z servedPair) used() int64 {
	return z.srv.quota.Used("node:"+z.client.host.ID().String(), time.Now())
}

// readUntil reads an answer until a line holds at, then hangs up. at "" reads to the end.
func readUntil(t *testing.T, n *Node, path, body, at string) (string, error) {
	ctx, hang := context.WithCancel(t.Context())
	defer hang()
	req, _ := http.NewRequestWithContext(ctx, "POST", gatewayOf(t, n).URL+path, strings.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	br, got := bufio.NewReader(resp.Body), ""
	for {
		l, err := br.ReadString('\n')
		got += l
		if err != nil {
			return got, err
		}
		if at != "" && strings.Contains(l, at) {
			return got, nil
		}
	}
}

// A client that leaves before the final usage: what it was sent counts for its
// quota, in every dialect, and a whole answer counts by its usage alone.
func TestQuotaOfAStreamLeftEarly(t *testing.T) {
	word := strings.Repeat("abcd", 40) // 40 tokens
	start := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":40,\"output_tokens\":1}}}\n\n"
	for name, c := range map[string]struct{ path, first, event string }{
		"anthropic text":     {messagePath, start, `{"type":"content_block_delta","delta":{"type":"text_delta","text":"%s"}}`},
		"anthropic thinking": {messagePath, start, `{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"%s"}}`},
		"anthropic tool":     {messagePath, start, `{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"%s"}}`},
		"chat text":          {chatPath, "", `{"choices":[{"delta":{"content":"%s"}}]}`},
		"chat reasoning":     {chatPath, "", `{"choices":[{"delta":{"reasoning":"%[1]s","reasoning_content":"%[1]s"}}]}`},
		"chat tool":          {chatPath, "", `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"%s"}}]}}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			z := newServedPair(t, func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, c.first)
				for range 100 {
					fmt.Fprintf(w, "data: "+c.event+"\n\n", word)
				}
				fmt.Fprint(w, ": all\n\n")
				w.(http.Flusher).Flush()
				for range 50 { // the server sees that the client left when it writes
					time.Sleep(50 * time.Millisecond)
					fmt.Fprint(w, ": wait\n\n")
					w.(http.Flusher).Flush()
				}
			})
			readUntil(t, z.client, c.path, cutRequest, ": all")
			eventually(t, 10*time.Second, "slot kept", z.srv.Idle)
			if u := z.used(); u < 4000 || u > 4100 {
				t.Errorf("4000 tokens went out, %d credits counted", u)
			}
		})
	}
}

// Our model server fails in the middle: it sends its error as the last event and
// closes, without [DONE]. The reason reaches the caller, and the answer does not
// look whole.
func TestLastLinesOfABrokenStreamArrive(t *testing.T) {
	z := newServedPair(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(100 * time.Millisecond)
		fmt.Fprint(w, "data: {\"error\":{\"message\":\"KV cache is full\"}}\n\n")
	})
	for range 10 {
		got, err := readUntil(t, z.client, chatPath, cutRequest, "")
		if !strings.Contains(got, "KV cache is full") || err == nil || err == io.EOF {
			t.Errorf("%q, %v", got, err)
		}
	}
	if n := z.srv.receipts.Tally()[z.srv.host.ID().String()].Jobs; n != 0 {
		t.Errorf("%d receipts for broken answers", n)
	}
}
