package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const shareUsage = `bitllm share: stop or start sharing your model while the node keeps running,
and see what each stretch of sharing did.

  bitllm share         whether sharing is on, and what this session has done so far
  bitllm share off     stop taking peers' requests, and print what the session did
  bitllm share on      take peers' requests again; a new session starts

Off, the node keeps running: your own requests through the gateway still work,
and the network stops listing your models within one announce (10 s). Jobs
already running finish and count in the session that ended. The switch is kept
in share.json in the data directory, so a restart does not undo it.

`

// parseAction parses flags with one word among them, before, between or after,
// and returns the word, or "". A second word ends the command: ignoring it would
// do something else than was asked.
func parseAction(fs *flag.FlagSet, args []string) (action string) {
	for fs.Parse(args); fs.NArg() > 0; fs.Parse(args) {
		word := fs.Arg(0)
		args = fs.Args()[1:]
		if word == "" { // an empty variable in a script
			continue
		}
		if action != "" {
			// The word itself is not repeated: it may be one of the recovery words.
			fmt.Fprintf(os.Stderr, "bitllm %s: one word is expected, and there is another\n\n", fs.Name())
			fs.Usage()
			os.Exit(2)
		}
		action = word
	}
	return action
}

func shareCmd(args []string) {
	fs := flag.NewFlagSet("share", flag.ExitOnError)
	gateway := fs.String("gateway", "127.0.0.1:7778", "gateway of the running node")
	gatewayKey := fs.String("gateway-key", os.Getenv("BITLLM_GATEWAY_KEY"), "the gateway's key, if it was started with one (default $BITLLM_GATEWAY_KEY)")
	asJSON := fs.Bool("json", false, "print the node's answer as JSON")
	fs.Usage = func() { fmt.Fprint(os.Stderr, shareUsage); fs.PrintDefaults() }
	sub := parseAction(fs, args)
	var resp *http.Response
	var err error
	switch sub {
	case "":
		resp, err = getGateway(*gateway, *gatewayKey, "/share")
	case "on", "off":
		resp, err = postGateway(*gateway, *gatewayKey, "/share", []byte(`{"on":`+strconv.FormatBool(sub == "on")+`}`))
	default:
		fs.Usage()
		os.Exit(2)
	}
	if err != nil {
		fail(fmt.Errorf("no node answers at %s; is bitllm running? (--gateway sets the address)", *gateway))
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		var e struct{ Error struct{ Message string } }
		json.Unmarshal(b, &e)
		if e.Error.Message == "" {
			e.Error.Message = resp.Status
		}
		fail(errors.New(e.Error.Message))
	}
	if *asJSON {
		os.Stdout.Write(b)
		return
	}
	var v shareReply
	if err := json.Unmarshal(b, &v); err != nil {
		fail(fmt.Errorf("the node's answer did not parse: %v", err))
	}
	fmt.Print(describeShare(sub, v, time.Now()))
}

// getGateway asks the running node, with its key if it has one.
func getGateway(gateway, key, path string) (*http.Response, error) {
	req, err := http.NewRequest("GET", "http://"+gateway+path, nil)
	if err != nil {
		return nil, err
	}
	if key = strings.TrimSpace(key); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return gatewayClient.Do(req)
}

// shareSession is one session as GET /share and POST /share report it.
type shareSession struct {
	Start      int64 `json:"start"`
	End        int64 `json:"end"`
	Seconds    int64 `json:"seconds"`
	Jobs       int64 `json:"jobs"`
	Nodes      int   `json:"nodes"`
	Owners     int   `json:"owners"`
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	Credits    int64 `json:"credits"`
	Busiest    []struct {
		Node    string `json:"node"`
		Credits int64  `json:"credits"`
	} `json:"busiest"`
	Unlisted int64 `json:"unlisted_jobs"`
}

type shareReply struct {
	On       bool          `json:"on"`
	Upstream bool          `json:"upstream"`
	Changed  bool          `json:"changed"`
	Session  *shareSession `json:"session"`
	Last     *shareSession `json:"last"`
	Closed   *shareSession `json:"closed"`
}

const creditsNote = "Credits are prompt tokens / 4 + completion tokens, signed by both sides in a receipt.\nWhat they will be worth is not decided yet.\n"

// describeShare is what bitllm share prints for the node's answer to sub
// ("" for the status, "on" or "off").
func describeShare(sub string, v shareReply, now time.Time) string {
	var b strings.Builder
	if !v.Upstream {
		return "This node shares no model (it runs without --upstream), so there is nothing to switch.\n"
	}
	switch {
	case sub == "off" && v.Changed:
		b.WriteString("Sharing is off. Peers' requests are refused from now on, and the network stops\n" +
			"listing your models within 10 seconds. Jobs already running finish. Your own\n" +
			"requests through the gateway still work. Share again with: bitllm share on\n")
		if v.Closed != nil {
			b.WriteString("\n" + describeSession("This session", v.Closed, now) + "\n" + creditsNote)
		}
	case sub == "on" && v.Changed:
		b.WriteString("Sharing is on. The network lists your models again within 10 seconds, and a new\n" +
			"session starts now. Stop with: bitllm share off\n")
	case v.On:
		if sub != "" {
			b.WriteString("Sharing was already on.\n")
		}
		if v.Session != nil {
			fmt.Fprintf(&b, "Sharing is on, since %s.\n", clock(v.Session.Start, now))
			b.WriteString(describeSession("This session so far", v.Session, now))
		}
	default:
		if sub != "" {
			b.WriteString("Sharing was already off.\n")
		}
		b.WriteString("Sharing is off. Share again with: bitllm share on\n")
		if v.Last != nil {
			b.WriteString(describeSession("The last session", v.Last, now))
		}
	}
	return b.String()
}

// describeSession is one session in a few lines: how many jobs for how many
// nodes and owners, the tokens in and out, the credits, and who used it most.
func describeSession(title string, s *shareSession, now time.Time) string {
	end := s.End
	if end == 0 {
		end = s.Start + s.Seconds
	}
	head := fmt.Sprintf("%s (%s to %s, %s)", title, clock(s.Start, now), clock(end, now), span(s.Seconds))
	if s.Jobs == 0 {
		return head + ": no node used it.\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s for %s (%s),\n%s tokens in and %s out, %s credits.\n", head,
		plural(s.Jobs, "job"), plural(int64(s.Nodes), "node"), plural(int64(s.Owners), "owner"),
		commas(s.Prompt), commas(s.Completion), commas(s.Credits))
	if len(s.Busiest) > 0 {
		names := make([]string, len(s.Busiest))
		for i, p := range s.Busiest {
			names[i] = fmt.Sprintf("%s (%s credits)", shortID(p.Node), commas(p.Credits))
		}
		fmt.Fprintf(&b, "Busiest: %s\n", strings.Join(names, ", "))
	}
	if s.Unlisted > 0 {
		fmt.Fprintf(&b, "%s for nodes past the first 10,000 are counted but not listed.\n", plural(s.Unlisted, "job"))
	}
	return b.String()
}

// clock is a time of day, with the date when it is not today.
func clock(ts int64, now time.Time) string {
	t := time.Unix(ts, 0).In(now.Location())
	if y, m, d := t.Date(); y == now.Year() && m == now.Month() && d == now.Day() {
		return t.Format("15:04")
	}
	return t.Format("Jan 2 15:04")
}

// span is a duration rounded to minutes: 45m, 2h 5m, 3d 4h.
func span(seconds int64) string {
	m := max(seconds, 0) / 60
	switch {
	case m < 60:
		return fmt.Sprintf("%dm", m)
	case m < 24*60:
		if m%60 == 0 {
			return fmt.Sprintf("%dh", m/60)
		}
		return fmt.Sprintf("%dh %dm", m/60, m%60)
	default:
		h := m / 60
		if h%24 == 0 {
			return fmt.Sprintf("%dd", h/24)
		}
		return fmt.Sprintf("%dd %dh", h/24, h%24)
	}
}

func plural(n int64, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return commas(n) + " " + word + "s"
}

// commas writes n with thousands separators: 12,345.
func commas(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		return "-" + s
	}
	return s
}

func shortID(id string) string {
	if len(id) > 16 {
		return id[:14] + "…"
	}
	return id
}
