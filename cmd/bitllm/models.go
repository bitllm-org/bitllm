package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bitllm-org/bitllm/internal/protocol"
)

const modelsUsage = `bitllm models: the models online now, as the running node sees them.

  bitllm models                  list them
  bitllm models --test           send each one a short request and say which answer
  bitllm models --test A B       test only these

A model in the list is one that somebody announces. Only a request shows that
its server can be reached from here and that it answers, so test before you put
a model's name into a tool's settings. With --test the command exits with 1
when no model answered.

`

// Limits on one test run. Model names are free to announce, so a run has a cap.
const (
	testMaxModels = 24
	testParallel  = 3 // more at once, and dials through the same few relays time each other out
	testTries     = 2 // a server behind NAT is often reached on the second dial
	testTimeout   = 25 * time.Second
	testBudget    = 100 * time.Second // no new request starts after this
	testMaxReply  = 1 << 20
)

// listedModel is one entry of GET /v1/models.
type listedModel struct {
	ID      string `json:"id"`
	Nodes   int    `json:"nodes"`
	Privacy string `json:"privacy"`
	Context int    `json:"context_length,omitempty"`
	Listed  string `json:"state,omitempty"` // what the node expects of it: "answered", "untested", "failing" or "not_free"
}

// modelResult is what one model did with a short request.
type modelResult struct {
	listedModel
	State string `json:"state,omitempty"` // with --test "ok", "busy", "slow", "spent", "invite", "not_free", "refused", "unreachable", "failed" or "untested"; without it, what the node expects
	MS    int64  `json:"ms,omitempty"`
	As    string `json:"answers_as,omitempty"` // the model name in the answer, when it is another one
}

func modelsCmd(args []string) {
	fs := flag.NewFlagSet("models", flag.ExitOnError)
	gateway := fs.String("gateway", "127.0.0.1:7778", "gateway of the running node")
	gatewayKey := fs.String("gateway-key", os.Getenv("BITLLM_GATEWAY_KEY"), "the gateway's key, if it was started with one (default $BITLLM_GATEWAY_KEY)")
	test := fs.Bool("test", false, "send each model a short request and say which answer")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	fs.Usage = func() { fmt.Fprint(os.Stderr, modelsUsage); fs.PrintDefaults() }
	fs.Parse(args)

	listed, err := listModels(*gateway, *gatewayKey)
	if err != nil {
		fail(err)
	}
	if want := fs.Args(); len(want) > 0 {
		for _, id := range want {
			if !slices.ContainsFunc(listed, func(m listedModel) bool { return m.ID == id }) {
				fail(fmt.Errorf("no peer serves %q right now; bitllm models lists what is online", id))
			}
		}
		listed = slices.DeleteFunc(listed, func(m listedModel) bool { return !slices.Contains(want, m.ID) })
	}
	var results []modelResult
	if *test {
		if !*asJSON && len(listed) > 0 {
			fmt.Fprintf(os.Stderr, "Testing %d models, up to two minutes...\n", min(len(listed), testMaxModels))
		}
		results = testModels(listed, func(ctx context.Context, id string) (string, string, time.Duration) {
			return askModel(ctx, *gateway, *gatewayKey, id)
		})
	} else {
		for _, m := range listed {
			results = append(results, modelResult{listedModel: m, State: m.Listed})
		}
	}
	if *asJSON {
		if results == nil {
			results = []modelResult{}
		}
		b, _ := json.MarshalIndent(results, "", "  ")
		fmt.Println(string(b))
	} else {
		fmt.Print(describeModels(results, *test))
	}
	if *test && !slices.ContainsFunc(results, func(r modelResult) bool { return r.State == "ok" }) {
		os.Exit(1)
	}
}

func listModels(gateway, key string) ([]listedModel, error) {
	resp, err := getGateway(gateway, key, "/v1/models")
	if err != nil {
		return nil, fmt.Errorf("no node answers at %s; is bitllm running? (--gateway sets the address)", gateway)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var v struct {
		Data  []listedModel
		Error struct{ Message string }
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("the node's answer did not parse: %v", err)
	}
	if resp.StatusCode != 200 {
		if v.Error.Message == "" {
			v.Error.Message = resp.Status
		}
		return nil, errors.New(v.Error.Message)
	}
	return v.Data, nil
}

// testModels asks the models, a few at a time, and returns the ones that answer
// first, fastest first.
func testModels(listed []listedModel, ask func(ctx context.Context, id string) (state, as string, took time.Duration)) []modelResult {
	results := make([]modelResult, len(listed))
	start := time.Now()
	var wg sync.WaitGroup
	slots := make(chan struct{}, testParallel)
	for i, m := range listed {
		results[i] = modelResult{listedModel: m, State: "untested"}
		if i >= testMaxModels {
			continue
		}
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			r := &results[i]
			for range testTries {
				if time.Since(start) > testBudget {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
				state, as, took := ask(ctx, m.ID)
				cancel()
				r.State = state
				if state == "ok" {
					r.MS = took.Milliseconds()
					if as != m.ID && as != strings.TrimPrefix(m.ID, protocol.SealedPrefix) {
						r.As = as
					}
				}
				if state != "unreachable" {
					break
				}
			}
			if m.Listed == "not_free" && (r.State == "unreachable" || r.State == "failed") {
				r.State = "not_free" // the reason that would stand if it did not fail
			}
		})
	}
	wg.Wait()
	slices.SortStableFunc(results, func(a, b modelResult) int {
		if x, y := a.State == "ok", b.State == "ok"; x != y {
			if x {
				return -1
			}
			return 1
		}
		return int(a.MS - b.MS)
	})
	return results
}

// askModel sends one short request through the node's gateway. as is the name
// the answer gives its model, or "" when that is no plain model name: a
// stranger's server wrote it, and it goes to a terminal.
func askModel(ctx context.Context, gateway, key, model string) (state, as string, took time.Duration) {
	// A new number each time, so that a cached answer does not count.
	body, _ := json.Marshal(map[string]any{
		"model":      model,
		"max_tokens": 16,
		"messages": []map[string]string{{"role": "user",
			"content": fmt.Sprintf("Reply with the number %d and nothing else.", 100000+rand.IntN(900000))}},
	})
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+gateway+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "failed", "", 0
	}
	req.Header.Set("Content-Type", "application/json")
	if key = strings.TrimSpace(key); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	start := time.Now()
	resp, err := http.DefaultClient.Do(req) // ctx sets the limit
	if err != nil {
		if ctx.Err() != nil {
			return "slow", "", 0 // most often queued behind others, so not a broken server
		}
		return "failed", "", 0
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, testMaxReply))
	took = time.Since(start)
	var v struct {
		Model   string
		Choices []json.RawMessage
		Error   struct{ Message string }
	}
	bad := err != nil || json.Unmarshal(b, &v) != nil
	switch {
	case err != nil && ctx.Err() != nil:
		return "slow", "", 0
	case resp.StatusCode == 429 && strings.Contains(v.Error.Message, "00:00 UTC"):
		return "spent", "", 0
	case resp.StatusCode == 429:
		return "busy", "", 0
	case resp.StatusCode == 403 && strings.Contains(v.Error.Message, "declines requests from this peer"):
		return "refused", "", 0
	case resp.StatusCode == 403 && strings.Contains(v.Error.Message, "serves only invited nodes"):
		return "invite", "", 0
	case resp.StatusCode == 403 && strings.Contains(v.Error.Message, "not allowed: "):
		return "not_free", "", 0
	case strings.Contains(v.Error.Message, "failed to dial"):
		return "unreachable", "", 0
	case bad || resp.StatusCode != 200 || len(v.Choices) == 0:
		return "failed", "", 0
	}
	if protocol.ValidModelName(v.Model) {
		as = v.Model
	}
	return "ok", as, took
}

// notFreeText says why a model is of no use to a node that does not pay.
const notFreeText = "its servers answer only nodes that pay or that the owner listed; " + protocol.PoolURL + " has the prices of those it sells"

// describeModels is what bitllm models prints.
func describeModels(results []modelResult, tested bool) string {
	if len(results) == 0 {
		return "No model is online right now. A node that just started needs up to 30 seconds to hear of them.\n"
	}
	var b strings.Builder
	line := func(r modelResult, what string) {
		fmt.Fprintf(&b, "  %s\n      %s\n", r.ID, what)
	}
	facts := func(r modelResult) []string {
		out := []string{plural(int64(r.Nodes), "node")}
		if r.Context > 0 {
			out = append(out, fmt.Sprintf("context %d tokens", r.Context))
		}
		if r.As != "" {
			out = append(out, "the server calls it "+r.As)
		}
		return out
	}
	if !tested {
		note := map[string]string{"answered": "answered this node", "failing": "did not answer when last asked", "not_free": notFreeText}
		for _, r := range results {
			what := facts(r)
			if s := note[r.State]; s != "" {
				what = append(what, s)
			}
			line(r, strings.Join(what, ", "))
		}
		b.WriteString("\nbitllm models --test shows which of them answer.\n")
		return b.String()
	}
	why := map[string]string{
		"busy":        "every slot is taken",
		"slow":        fmt.Sprintf("no answer within %d s, most likely queued behind others", int(testTimeout.Seconds())),
		"spent":       "its free tokens for today are used up; they come back at 00:00 UTC",
		"not_free":    notFreeText,
		"invite":      "its servers answer only invited nodes: ask a member for an invite",
		"refused":     "its owner refuses this node",
		"unreachable": "online, but it cannot be reached from here",
		"failed":      "reached, but it gave no answer",
		"untested":    "not tested, out of time",
	}
	working := false
	for _, group := range []struct {
		title  string
		states []string
	}{
		{"Works now:", []string{"ok"}},
		{"Busy, may work in a minute:", []string{"busy", "slow"}},
		{"Free again at 00:00 UTC:", []string{"spent"}},
		{"Needs an invite:", []string{"invite"}},
		{"Not free:", []string{"not_free"}},
		{"Do not use now:", []string{"refused", "unreachable", "failed", "untested"}},
	} {
		first := true
		for _, r := range results {
			if !slices.Contains(group.states, r.State) {
				continue
			}
			if first {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(group.title + "\n")
				first = false
			}
			what := why[r.State]
			if r.State == "ok" {
				working = true
				what = fmt.Sprintf("answered in %.1f s", float64(r.MS)/1000)
			}
			line(r, strings.Join(append([]string{what}, facts(r)...), ", "))
		}
	}
	if !working {
		b.WriteString("\nNothing answered. Wait a minute and try again, or see https://bitllm.org/models.txt for what answers elsewhere.\n")
	}
	return b.String()
}
