package tui

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*[A-Za-z]")

// frame splits a rendered frame into visible lines, the way a terminal would
// see them: no escape sequences, CRLF between rows, no trailing newline.
func frame(t *testing.T, s string) []string {
	t.Helper()
	if strings.HasSuffix(s, "\n") {
		t.Fatalf("frame ends with a newline: drawing it would scroll the screen")
	}
	lines := strings.Split(s, "\x1b[K\r\n")
	for i, l := range lines {
		lines[i] = ansi.ReplaceAllString(l, "")
	}
	return lines
}

func testView() *view {
	v := &view{
		base:    "http://127.0.0.1:7778",
		every:   time.Second,
		started: time.Now().Add(-3 * time.Minute),
		status: &nodeStatus{
			Version: "v1.2.3", ID: "12D3KooWB3zAyx9hjQ47jKJp5Yyxzcgzw3dAd7ZExdiaY8NPFw2o",
			Serving: []string{"deepseek-v4.1-flash-1017"}, UpstreamUp: true, Inflight: 2, Uptime: 200,
			Conns: []nodeConn{
				{Peer: "12D3KooWSjSmNqem7jVEwc3scunEjpTqSZPgPdhMx6VbZ5piETF", Addr: "/ip4/1.2.3.4/tcp/4001", Dir: "out", Relayed: true},
				{Peer: "12D3KooWQEQQJo9RgXGDnioD3zK5JyP7QenbY7pGdLk6rhP24rib", Addr: "/dns4/boot.bitllm.org/tcp/443/wss", Dir: "in"},
			},
			Ledger: map[string]nodeAccount{"12D3KooWSjSmNqem7jVEwc3scunEjpTqSZPgPdhMx6VbZ5piETF": {Gave: 8605792, Took: 12}},
		},
		logs: []string{"2026/11/01 17:29:32 gateway http://127.0.0.1:7778/v1"},
		work: []int64{0, 400, 1200},
	}
	return v
}

// A frame must fill the screen without ever writing past it: one line too many
// scrolls the whole view up by one row, which is what a lost header looks like.
func TestRenderFitsTheScreen(t *testing.T) {
	for _, size := range [][2]int{{100, 40}, {80, 24}, {60, 16}, {200, 60}, {40, 12}} {
		w, h := size[0], size[1]
		lines := frame(t, testView().render(w, h))
		if len(lines) != h-1 {
			t.Fatalf("%dx%d: %d lines, want %d", w, h, len(lines), h-1)
		}
		for i, l := range lines {
			if n := len([]rune(l)); n > w {
				t.Fatalf("%dx%d: line %d is %d columns wide: %q", w, h, i, n, l)
			}
		}
	}
}

func TestRenderDownFitsTheScreen(t *testing.T) {
	v := &view{base: "http://127.0.0.1:7778", err: errOf("dial tcp 127.0.0.1:7778: connect: connection refused")}
	for _, size := range [][2]int{{100, 40}, {60, 16}} {
		w, h := size[0], size[1]
		lines := frame(t, v.render(w, h))
		if len(lines) != h-1 {
			t.Fatalf("%dx%d: %d lines, want %d", w, h, len(lines), h-1)
		}
		if !strings.Contains(strings.Join(lines, "\n"), "no answer from") {
			t.Fatalf("%dx%d: the stopped-node frame does not say what happened", w, h)
		}
	}
}

// The header is the first thing a person looks at, so it must survive even a
// very narrow window.
func TestRenderKeepsTheHeader(t *testing.T) {
	lines := frame(t, testView().render(60, 24))
	if !strings.HasPrefix(lines[0], "bitllm v1.2.3") {
		t.Fatalf("header missing or truncated: %q", lines[0])
	}
}

func TestFitCountsRunes(t *testing.T) {
	for _, tc := range []struct {
		in   string
		w    int
		want string
	}{
		{"abc", 5, "abc"},
		{"abcdef", 5, "abcd…"},
		{"12D3KooWB3zAyx9hjQ", 9, "12D3KooW…"},
		{"híjklmn", 4, "híj…"},
		{"abc", 0, ""},
		{"a\x1b[2Jb", 20, "a[2Jb"},
		{"\x1b\x1b\x1b\x1babcdef", 5, "abcd…"}, // cut after cleaning, or the width is wrong
		{"a\u009b31mb\u202ec\u2028d\te\r\n", 20, "a31mbcd e"},
		{"bad\x9bbyte", 20, "bad\ufffdbyte"},
	} {
		if got := fit(tc.in, tc.w); got != tc.want {
			t.Errorf("fit(%q, %d) = %q, want %q", tc.in, tc.w, got, tc.want)
		}
	}
}

func TestGroup(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"0", "0"}, {"999", "999"}, {"1000", "1,000"}, {"8605792", "8,605,792"}, {"123456", "123,456"},
	} {
		if got := group(tc.in); got != tc.want {
			t.Errorf("group(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	if got, want := credit(-1234), "-1,234"; got != want {
		t.Errorf("credit(-1234) = %q, want %q", got, want)
	}
	if got, want := netCredit(1234), "+1,234"; got != want {
		t.Errorf("netCredit(1234) = %q, want %q", got, want)
	}
}

func TestShortAddr(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"/ip4/104.21.63.172/tcp/4001", "104.21.63.172"},
		{"/dns4/boot.bitllm.org/tcp/443/wss/p2p/12D3", "boot.bitllm.org"},
		{"/ip6/fd12:f513::1/udp/4001/quic-v1", "fd12:f513::1"},
		{"/ip4/127.0.0.1/udp/4001/quic-v1/p2p/12D3", "127.0.0.1"},
	} {
		if got := shortAddr(tc.in); got != tc.want {
			t.Errorf("shortAddr(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestClock(t *testing.T) {
	for _, tc := range []struct {
		in   time.Duration
		want string
	}{
		{5 * time.Second, "5s"},
		{75 * time.Second, "1m15s"},
		{2*time.Hour + 3*time.Minute, "2h03m"},
	} {
		if got := clock(tc.in); got != tc.want {
			t.Errorf("clock(%s) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// Escape sequences in /logs or /status must reach the screen as plain text,
// while the view's own colours and line ends stay. Everything below goes through
// real JSON and a real HTTP round trip, the way the text arrives.
func TestRefreshStripsControlCharacters(t *testing.T) {
	const seq = "\x1b[2J\x1b[1;1H\x1b]0;title\x07\x1b[?1049l\u009b31m\rTEXT\x08\x7f"
	var keys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/status":
			json.NewEncoder(w).Encode(map[string]any{
				"version": "v1" + seq, "id": "id" + seq, "serving": []string{"model" + seq},
				"upstream_up": true, "uptime": 5,
				"conns":  []map[string]any{{"peer": "peer" + seq, "addr": "/ip4/1.2.3.4" + seq, "dir": "out" + seq}},
				"ledger": map[string]any{"ledger-peer" + seq: map[string]any{"gave": 1, "took": 2}},
			})
		case "/logs":
			fmt.Fprintf(w, "2026/11/05 first line\n2026/11/05 peer said: %s\n", seq)
		}
	}))
	defer srv.Close()
	v := &view{base: srv.URL, key: "sekret", client: srv.Client(), every: time.Second, started: time.Now()}
	v.refresh()
	if v.status == nil {
		t.Fatalf("no status: %v", v.err)
	}
	if strings.Contains(strings.Join(v.logs, ""), "\x1b") || strings.Contains(v.status.Version, "\x1b") {
		t.Fatalf("control characters entered the view: %q %q", v.logs, v.status.Version)
	}
	if got, want := v.logs[1], "2026/11/05 peer said: [2J[1;1H]0;title[?1049l31mTEXT"; got != want {
		t.Fatalf("log line = %q, want %q", got, want)
	}
	for _, k := range keys {
		if k != "Bearer sekret" {
			t.Fatalf("request without the gateway key: %q", k)
		}
	}
	assertOnlyOwnEscapes(t, v.render(160, 40))

	// Text set some other way, or an error from the gateway, is cleaned by fit.
	v.logs = []string{seq}
	v.status.Version = seq
	assertOnlyOwnEscapes(t, v.render(160, 40))
	v.status, v.err = nil, errOf("x: gateway said "+seq)
	v.base += seq
	assertOnlyOwnEscapes(t, v.render(160, 40))
}

// assertOnlyOwnEscapes fails if a frame holds any control character other than
// the few escape codes the view itself writes.
func assertOnlyOwnEscapes(t *testing.T, s string) {
	t.Helper()
	if !strings.Contains(s, bold) {
		t.Fatalf("the view's own escape codes are gone: %q", s)
	}
	rest := s
	for _, own := range []string{reset, dim, bold, green, red, "\x1b[K", "\r\n"} {
		rest = strings.ReplaceAll(rest, own, "")
	}
	for _, r := range rest {
		if r < 0x20 || (r >= 0x7f && r < 0xa0) {
			t.Fatalf("control character %#x in the frame: %q", r, rest)
		}
	}
}

func TestRefreshSaysWhenTheKeyIsMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
	}))
	defer srv.Close()
	v := &view{base: srv.URL, client: srv.Client(), every: time.Second, started: time.Now()}
	v.refresh()
	if v.err == nil || !strings.Contains(v.err.Error(), "--gateway-key") {
		t.Fatalf("err = %v", v.err)
	}
}

// captureStdout runs fn with os.Stdout wired to a pipe and returns everything
// fn wrote, the way a shell pipe would see a one-shot `bitllm top`.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	func() {
		defer func() {
			os.Stdout = old
			w.Close()
		}()
		fn()
	}()
	out := <-done
	r.Close()
	return out
}

func TestGetRejectsMalformedGatewayURL(t *testing.T) {
	v := &view{base: "http://127.0.0.1:1/\x7f", client: &http.Client{Timeout: time.Second}}
	resp, err := v.get("/status")
	if err == nil {
		resp.Body.Close()
		t.Fatal("get on a malformed gateway URL returned no error")
	}
}

func TestRefreshReportsGatewayStatusAndDecodeErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		body    string
		wantErr string
	}{
		{"gateway answers 500", 500, "", "gateway answered 500 Internal Server Error"},
		{"gateway answers unparseable json", 200, "not json", "invalid character"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/status":
					w.WriteHeader(tc.status)
					io.WriteString(w, tc.body)
				case "/logs":
					fmt.Fprintln(w, "2026/11/05 still logging")
				}
			}))
			defer srv.Close()
			v := &view{
				base: srv.URL, client: srv.Client(), every: time.Second, started: time.Now(),
				status: &nodeStatus{Version: "stale"},
			}
			v.refresh()
			if v.status != nil {
				t.Fatalf("stale status survived a failed refresh: %+v", v.status)
			}
			if v.err == nil || !strings.Contains(v.err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want one containing %q", v.err, tc.wantErr)
			}
			// The log endpoint still answered, so the log lines are worth keeping.
			if want := []string{"2026/11/05 still logging"}; !reflect.DeepEqual(v.logs, want) {
				t.Fatalf("logs = %q, want %q", v.logs, want)
			}
		})
	}
}

// A gateway whose URL cannot even be requested is "down", not a crash, and the
// last logs stay on screen while top waits for it to come back.
func TestRefreshReportsUnreachableGateway(t *testing.T) {
	v := &view{
		base: "http://127.0.0.1:1/\x7f", client: &http.Client{Timeout: time.Second},
		every: time.Second, started: time.Now(),
		status: &nodeStatus{Version: "stale"},
		logs:   []string{"2026/11/05 last known line"},
	}
	v.refresh()
	if v.status != nil {
		t.Fatalf("status = %+v, want nil", v.status)
	}
	if v.err == nil {
		t.Fatal("refresh against a malformed gateway URL reported no error")
	}
	if want := []string{"2026/11/05 last known line"}; !reflect.DeepEqual(v.logs, want) {
		t.Fatalf("logs = %q, want %q", v.logs, want)
	}
}

func TestRefreshKeepsLogsWhenLogsEndpointFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			json.NewEncoder(w).Encode(map[string]any{"version": "v1", "id": "node"})
		case "/logs":
			w.WriteHeader(503)
			fmt.Fprintln(w, "not logs")
		}
	}))
	defer srv.Close()
	v := &view{
		base: srv.URL, client: srv.Client(), every: time.Second, started: time.Now(),
		logs: []string{"2026/11/05 previous line"},
	}
	v.refresh()
	if v.status == nil || v.err != nil {
		t.Fatalf("status = %+v, err = %v", v.status, v.err)
	}
	if want := []string{"2026/11/05 previous line"}; !reflect.DeepEqual(v.logs, want) {
		t.Fatalf("logs = %q, want %q", v.logs, want)
	}
}

func TestSampleRecordsWorkDeltaPerRefresh(t *testing.T) {
	v := &view{every: time.Second}
	v.sample(&nodeStatus{Ledger: map[string]nodeAccount{"a": {Gave: 10, Took: 5}}})
	if want := []int64{0}; !reflect.DeepEqual(v.work, want) {
		t.Fatalf("after the first sample work = %v, want %v (no rate to show yet)", v.work, want)
	}
	if v.lastWork != 15 {
		t.Fatalf("lastWork = %d, want 15", v.lastWork)
	}
	v.sample(&nodeStatus{Ledger: map[string]nodeAccount{"a": {Gave: 20, Took: 5}}})
	v.sample(&nodeStatus{Ledger: map[string]nodeAccount{"a": {Gave: 20, Took: 15}, "b": {Gave: 0, Took: 5}}})
	if want := []int64{0, 10, 15}; !reflect.DeepEqual(v.work, want) {
		t.Fatalf("work = %v, want %v", v.work, want)
	}
	if v.lastWork != 40 {
		t.Fatalf("lastWork = %d, want 40", v.lastWork)
	}
}

// With an interval so long that less than two samples fit in a minute, the
// sparkline still keeps two so there is a delta to draw.
func TestSampleKeepsAtMostTwoWhenIntervalIsLong(t *testing.T) {
	v := &view{every: 24 * time.Hour}
	for _, total := range []int64{1, 3, 6, 10} {
		v.sample(&nodeStatus{Ledger: map[string]nodeAccount{"a": {Gave: total}}})
	}
	if want := []int64{3, 4}; !reflect.DeepEqual(v.work, want) {
		t.Fatalf("work = %v, want %v", v.work, want)
	}
}

// One sample per second means the sparkline holds a minute of history and no
// more, dropping the oldest deltas.
func TestSampleCapsHistoryToAMinuteOfRefreshes(t *testing.T) {
	v := &view{every: time.Second}
	for i := 0; i < 65; i++ {
		v.sample(&nodeStatus{Ledger: map[string]nodeAccount{"a": {Gave: int64(i + 1)}}})
	}
	if len(v.work) != 60 {
		t.Fatalf("history holds %d samples, want 60 (one per second for a minute)", len(v.work))
	}
	for i, n := range v.work {
		if n != 1 {
			t.Fatalf("work[%d] = %d, want 1 (one credit per refresh)", i, n)
		}
	}
}

// A node that has just come up has no peers, shares nothing and has logged
// nothing; the frame still says so instead of dropping those sections.
func TestRenderEmptyNode(t *testing.T) {
	v := &view{
		base: "http://127.0.0.1:7778", every: time.Second, started: time.Now(),
		status: &nodeStatus{},
	}
	lines := frame(t, v.render(80, 30))
	if len(lines) != 29 {
		t.Fatalf("%d lines, want 29", len(lines))
	}
	text := strings.Join(lines, "\n")
	for _, want := range []string{
		"none yet: the node finds peers as it joins the network",
		"not sharing a model, using the network only",
		"idle",
		"nothing logged yet",
		"q quit",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("empty-node frame missing %q:\n%s", want, text)
		}
	}
}

func TestRenderSaysWhenUpstreamIsDown(t *testing.T) {
	v := &view{
		base: "http://127.0.0.1:7778", every: time.Second, started: time.Now(),
		status: &nodeStatus{Serving: []string{"model-a"}, UpstreamUp: false},
	}
	raw := v.render(80, 30)
	if !strings.Contains(raw, red+"upstream down"+reset) {
		t.Fatalf("frame does not paint upstream down in red: %q", raw)
	}
	if text := strings.Join(frame(t, raw), "\n"); !strings.Contains(text, "SERVING  model-a") {
		t.Fatalf("shared model missing from the serving line:\n%s", text)
	}

	v.status.UpstreamUp = true
	if raw := v.render(80, 30); !strings.Contains(raw, green+"upstream up"+reset) {
		t.Fatalf("frame does not paint upstream up in green: %q", raw)
	}
}

func TestRenderSaysHowManyRowsAreHidden(t *testing.T) {
	st := &nodeStatus{Ledger: map[string]nodeAccount{}}
	for i := 0; i < 10; i++ {
		st.Conns = append(st.Conns, nodeConn{
			Peer: fmt.Sprintf("peer-%02d", i), Addr: "/ip4/10.0.0.1/tcp/4001", Dir: "in",
		})
	}
	for i := 0; i < 8; i++ {
		st.Ledger[fmt.Sprintf("acct-%02d", i)] = nodeAccount{Gave: int64(1000 * (i + 1))}
	}
	v := &view{base: "http://127.0.0.1:7778", every: time.Second, started: time.Now(), status: st}
	lines := frame(t, v.render(100, 40))
	if len(lines) != 39 {
		t.Fatalf("%d lines, want 39", len(lines))
	}
	text := strings.Join(lines, "\n")
	if got := strings.Count(text, "… 2 more"); got != 2 {
		t.Fatalf("%d hidden-row notices, want one for peers and one for accounts:\n%s", got, text)
	}
	// Only the first rows fit: peers sort by id, accounts by size of the net.
	if !strings.Contains(text, "peer-00") || strings.Contains(text, "peer-09") {
		t.Errorf("peer rows are wrong:\n%s", text)
	}
	if !strings.Contains(text, "acct-07") || strings.Contains(text, "acct-01") {
		t.Errorf("account rows are wrong:\n%s", text)
	}
	// The total row still sums every account, including the hidden ones.
	if !strings.Contains(text, "36,000") || !strings.Contains(text, "+36,000") {
		t.Errorf("totals do not cover the hidden accounts:\n%s", text)
	}
}

func TestRenderShowsTheNewestLogLines(t *testing.T) {
	v := &view{
		base: "http://127.0.0.1:7778", every: time.Second, started: time.Now(),
		status: &nodeStatus{},
	}
	for i := 0; i < 50; i++ {
		v.logs = append(v.logs, fmt.Sprintf("line %02d", i))
	}
	lines := frame(t, v.render(80, 30))
	if len(lines) != 29 {
		t.Fatalf("%d lines, want 29", len(lines))
	}
	for i, l := range lines {
		if n := len([]rune(l)); n > 80 {
			t.Fatalf("line %d is %d columns wide: %q", i, n, l)
		}
	}
	text := strings.Join(lines, "\n")
	if !strings.Contains(text, "LOG") {
		t.Fatalf("log section missing:\n%s", text)
	}
	if !strings.Contains(text, "line 49") { // the newest line, lost when the log section overran by one
		t.Errorf("newest lines missing:\n%s", text)
	}
	if strings.Contains(text, "line 00") || strings.Contains(text, "line 20") {
		t.Errorf("old log lines kept on a full screen:\n%s", text)
	}
}

// At a height barely taller than the stopped-node message, the frame still has
// exactly h-1 lines and keeps the quit hint on the last one.
func TestRenderDownOnAShortScreen(t *testing.T) {
	v := &view{base: "http://127.0.0.1:7778", err: errOf("dial tcp 127.0.0.1:7778: connect: connection refused")}
	for _, h := range []int{2, 5, 8} {
		lines := frame(t, v.render(60, h))
		if len(lines) != h-1 {
			t.Fatalf("h=%d: %d lines, want %d", h, len(lines), h-1)
		}
		if last := lines[len(lines)-1]; !strings.Contains(last, "q quit") {
			t.Fatalf("h=%d: last line = %q, want the quit hint", h, last)
		}
	}
	lines := frame(t, v.render(60, 2))
	if len(lines) != 1 || !strings.Contains(lines[0], "q quit") {
		t.Fatalf("h=2: lines = %q, want just the quit hint", lines)
	}
}

func TestTitleKeepsLeftWhenNothingFits(t *testing.T) {
	// Exact room: one space between the two labels.
	if got, want := title("abc", "def", 7), paint(bold, "abc")+" "+paint(dim, "def"); got != want {
		t.Errorf("title with a one-column gap = %q, want %q", got, want)
	}
	// Room for both: the right label sits against the edge.
	if got, want := title("PEERS", "2 connected", 40), paint(bold, "PEERS")+strings.Repeat(" ", 24)+paint(dim, "2 connected"); got != want {
		t.Errorf("title = %q, want %q", got, want)
	}
	// No gap: the right label is dropped rather than pushing the line wide.
	if got, want := title("abcdef", "xy", 8), paint(bold, "abcdef"); got != want {
		t.Errorf("title with no room for the right label = %q, want %q", got, want)
	}
	// Very narrow: the left label is cut to width as usual.
	if got, want := title("PEERS", "2 connected", 4), paint(bold, "PEE…"); got != want {
		t.Errorf("title in 4 columns = %q, want %q", got, want)
	}
}

func TestServingLineOnANarrowScreen(t *testing.T) {
	if got, want := servingLine("deepseek", "upstream down", red, 8), paint(red, "upstream down"); got != want {
		t.Errorf("servingLine in 8 columns = %q, want %q", got, want)
	}
	if got, want := servingLine("m", "up", green, 20), "SERVING  m"+strings.Repeat(" ", 8)+paint(green, "up"); got != want {
		t.Errorf("servingLine = %q, want %q", got, want)
	}
}

func TestShortAddrWithoutProtocol(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"boot.bitllm.org/tcp/443/wss", "boot.bitllm.org"},
		{"", ""},
		{"/unix/tmp/sock", "/unix/tmp/sock"},
		{"1.2.3.4", "1.2.3.4"},
	} {
		if got := shortAddr(tc.in); got != tc.want {
			t.Errorf("shortAddr(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestShortID(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"node", "node"},
		{"1234567890abcdef", "1234567890abcdef"},
		{"1234567890abcdefg", "123456789…cdefg"},
		{"12D3KooWB3zAyx9hjQ47jKJp5Yyxzcgzw3dAd7ZExdiaY8NPFw2o", "12D3KooWB…PFw2o"},
	} {
		if got := shortID(tc.in); got != tc.want {
			t.Errorf("shortID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestErrText(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{nil, ""},
		{errOf("gateway answered 500"), "gateway answered 500"},
		{errOf(`Get "http://127.0.0.1:7778/status": dial tcp 127.0.0.1:7778: connect: connection refused`), "dial tcp 127.0.0.1:7778: connect: connection refused"},
	} {
		if got := errText(tc.err); got != tc.want {
			t.Errorf("errText(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestBar(t *testing.T) {
	v := &view{}
	if got, want := v.bar(), "▁"; got != want {
		t.Errorf("bar with no samples = %q, want %q", got, want)
	}
	v.work = []int64{0, 10, 5}
	if got, want := v.bar(), "▁█▄"; got != want {
		t.Errorf("bar = %q, want %q", got, want)
	}
	// All-zero work must not divide by zero and stays on the lowest level.
	v.work = []int64{0, 0}
	if got, want := v.bar(), "▁▁"; got != want {
		t.Errorf("bar with no work = %q, want %q", got, want)
	}
}

func TestRate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		every time.Duration
		work  []int64
		want  string
	}{
		{"no samples yet", time.Second, nil, "0 credits/min"},
		{"zero interval", 0, []int64{5}, "0 credits/min"},
		{"negative interval", -time.Second, []int64{5}, "0 credits/min"},
		{"one minute of work", time.Second, []int64{60, 60}, "3,600 credits/min"},
		{"two-second interval", 2 * time.Second, []int64{4, 4}, "120 credits/min"},
	} {
		v := &view{every: tc.every, work: tc.work}
		if got := v.rate(); got != tc.want {
			t.Errorf("%s: rate() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestSortedAccountsOrdersByNetWork(t *testing.T) {
	m := map[string]nodeAccount{
		"small":  {Gave: 10},
		"big-in": {Gave: 0, Took: 50},
		"none":   {Gave: 5, Took: 5},
		"mid":    {Gave: 30},
	}
	if got, want := sortedAccounts(m), []string{"big-in", "mid", "small", "none"}; !reflect.DeepEqual(got, want) {
		t.Errorf("sortedAccounts = %v, want %v", got, want)
	}
	if got := sortedAccounts(nil); len(got) != 0 {
		t.Errorf("sortedAccounts(nil) = %v, want empty", got)
	}
}

func TestAbs64(t *testing.T) {
	for _, tc := range []struct{ in, want int64 }{
		{0, 0}, {7, 7}, {-7, 7}, {-1, 1},
	} {
		if got := abs64(tc.in); got != tc.want {
			t.Errorf("abs64(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// A single-column frame has no room for the ellipsis; it shows the first rune.
func TestFitSingleColumn(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"abcdef", "a"},
		{"a", "a"},
		{"", ""},
		{"héllo", "h"},
	} {
		if got := fit(tc.in, 1); got != tc.want {
			t.Errorf("fit(%q, 1) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTermSizeDefaultsWhenStdoutIsNotATerminal(t *testing.T) {
	var w, h int
	captureStdout(t, func() { w, h = termSize() })
	if w != 100 || h != 30 {
		t.Fatalf("termSize on a pipe = %dx%d, want the 100x30 default", w, h)
	}
}

// When stdout is not a terminal, `bitllm top` prints one plain frame and
// returns; the gateway key comes from the flag or the environment, and the
// gateway address may omit the scheme and carry a trailing slash.
func TestRunPrintsOneFrameWhenNotATerminal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		env      string
		args     func(url string) []string
		wantAuth string
	}{
		{
			name:     "key from the environment, host without scheme and with trailing slash",
			env:      "envkey",
			args:     func(url string) []string { return []string{"-gateway", strings.TrimPrefix(url, "http://") + "/"} },
			wantAuth: "Bearer envkey",
		},
		{
			name:     "gateway-key flag wins over the environment",
			env:      "envkey",
			args:     func(url string) []string { return []string{"-gateway", url, "-gateway-key", " flagkey "} },
			wantAuth: "Bearer flagkey",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BITLLM_GATEWAY_KEY", tc.env)
			var mu sync.Mutex
			var auth []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				auth = append(auth, r.Header.Get("Authorization"))
				mu.Unlock()
				switch r.URL.Path {
				case "/status":
					json.NewEncoder(w).Encode(map[string]any{
						"version": "v7.7.7", "id": "12D3KooWB3zAyx9hjQ47jKJp5Yyxzcgzw3dAd7ZExdiaY8NPFw2o",
						"uptime": 9, "serving": []string{"m1"}, "upstream_up": true,
					})
				case "/logs":
					fmt.Fprintln(w, "2026/11/05 gateway ready")
				}
			}))
			defer srv.Close()

			out := captureStdout(t, func() { Run(tc.args(srv.URL)) })

			if !strings.HasSuffix(out, "\n") {
				t.Fatalf("one-shot frame does not end with a newline: %q", out)
			}
			if strings.Contains(out, "\r\n") {
				t.Fatalf("one-shot frame holds CRLF, which a pipe would print literally: %q", out)
			}
			if strings.Contains(out, "\x1b[?1049h") {
				t.Fatalf("one-shot output switched to the alternate screen: %q", out)
			}
			for _, want := range []string{"bitllm v7.7.7", "2026/11/05 gateway ready"} {
				if !strings.Contains(out, want) {
					t.Errorf("one-shot frame missing %q:\n%s", want, out)
				}
			}
			lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
			if len(lines) != 39 {
				t.Fatalf("%d lines, want 39 (a 40-row frame minus the row left for the prompt)", len(lines))
			}
			for i, l := range lines {
				if n := len([]rune(ansi.ReplaceAllString(l, ""))); n > 100 {
					t.Fatalf("line %d is %d columns wide: %q", i, n, l)
				}
			}

			mu.Lock()
			defer mu.Unlock()
			if len(auth) != 2 {
				t.Fatalf("%d requests, want one for /status and one for /logs", len(auth))
			}
			for _, got := range auth {
				if got != tc.wantAuth {
					t.Errorf("request Authorization = %q, want %q", got, tc.wantAuth)
				}
			}
		})
	}
}

// A gateway that answers with an error makes the one-shot mode exit 1 after
// printing what went wrong; it runs in a child process because Run calls
// os.Exit.
func TestRunExitsNonZeroWhenGatewayFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
	}))
	defer srv.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRunHelper$")
	cmd.Env = append(os.Environ(), "TUI_RUN_HELPER_URL="+srv.URL)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("Run returned instead of exiting 1 on a failing gateway: %s", out)
	}
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != 1 {
		t.Fatalf("exit = %v, want status 1 (output: %s)", err, out)
	}
	for _, want := range []string{"no answer from", "gateway answered 503"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

// TestRunHelper is the child process for TestRunExitsNonZeroWhenGatewayFails.
func TestRunHelper(t *testing.T) {
	url := os.Getenv("TUI_RUN_HELPER_URL")
	if url == "" {
		t.Skip("helper for TestRunExitsNonZeroWhenGatewayFails")
	}
	Run([]string{"-gateway", url})
}

// runTop draws frame after frame on the alternate screen until interrupted.
func TestRunTopRedrawsAndQuitsOnSignal(t *testing.T) {
	refreshed := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			select {
			case refreshed <- struct{}{}:
			default:
			}
			json.NewEncoder(w).Encode(map[string]any{"version": "v9.9.9", "id": "node", "uptime": 3})
		case "/logs":
			fmt.Fprintln(w, "2026/11/05 up")
		}
	}))
	defer srv.Close()
	v := &view{base: srv.URL, client: srv.Client(), every: 2 * time.Millisecond, started: time.Now()}

	out := captureStdout(t, func() {
		done := make(chan struct{})
		go func() { defer close(done); runTop(v) }()
		<-refreshed
		<-refreshed // the signal handler is up and the loop is drawing
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Fatalf("signal: %v", err)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("runTop did not return after SIGTERM")
		}
	})

	if !strings.HasPrefix(out, "\x1b[?1049h\x1b[?25l") {
		t.Fatalf("runTop did not switch to the alternate screen and hide the cursor: %q", out)
	}
	if !strings.HasSuffix(out, "\x1b[?25h\x1b[?1049l") {
		t.Fatalf("runTop did not restore the cursor and screen on exit: %q", out)
	}
	if got := strings.Count(out, "\x1b[H"); got < 2 {
		t.Fatalf("runTop drew %d frames, want at least 2", got)
	}
	for _, want := range []string{"bitllm v9.9.9", "q quit"} {
		if !strings.Contains(out, want) {
			t.Errorf("runTop output missing %q", want)
		}
	}
}

type errOf string

func (e errOf) Error() string { return string(e) }
