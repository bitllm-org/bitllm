package node

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"log"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/bitllm-org/bitllm/internal/receipts"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	p2pproto "github.com/libp2p/go-libp2p/core/protocol"
	"github.com/multiformats/go-multistream"
)

// InferProto: the client writes one JSON line {path, body}, then closes its
// write side. The server answers with one JSON header line {status, error},
// then (if status is 200) the upstream response body verbatim: SSE lines for
// stream requests, a JSON document otherwise.
//
// InferProto2 adds wait_ms and an optional queue. A server that has no free
// slot answers with one {status: 202, position, eta_ms} line per check and
// keeps the stream open; when a slot is free it sends {status: 200} and the
// body follows. A {status: 202} line with no position says the job holds a
// slot and is waiting on the model server. Old clients never send wait_ms, so
// they never see a 202.
const maxRequest = 16 << 20

// readTimeout bounds how long a peer may take to send its request line.
const readTimeout = 30 * time.Second

// upstreamDial bounds connecting to our own server, and the TLS handshake.
const upstreamDial = 10 * time.Second

// Timers of the serving path. A node reads these once, when it starts.
var (
	// upstreamStall is how long our server may send no bytes of a response
	// body while we wait for them.
	upstreamStall = 2 * time.Minute
	// peerWriteStall is how long one write to a peer's stream may take. A peer
	// that stops reading loses its slot after this.
	peerWriteStall = 60 * time.Second
	// progressEvery is how often a job that holds a slot tells a waiting client
	// that it is alive until our server answers.
	progressEvery = 10 * time.Second
	// peerGonePoll is how often a job looks for a client that left. See watch.
	peerGonePoll = time.Second
	// refuseGrace is how long a refused peer has to read the refusal before a
	// request it is still writing is cut off.
	refuseGrace = 5 * time.Second
)

// cutGrace is how long a peer has to read the last lines of a stream that our
// server broke off.
const cutGrace = 500 * time.Millisecond

// serveTimers is what one node read from the vars above.
type serveTimers struct {
	upstreamStall, writeStall, progress, gonePoll, refuseGrace time.Duration
}

func newServeTimers() serveTimers {
	return serveTimers{upstreamStall: upstreamStall, writeStall: peerWriteStall, progress: progressEvery,
		gonePoll: peerGonePoll, refuseGrace: refuseGrace}
}

// upstreamClient talks to our own server, which may hang like any other. Its
// response headers get long: a non-streaming answer sends them only after
// generating. Per request, a context still cancels at any time.
func upstreamClient(headers time.Duration) *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: upstreamDial, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   upstreamDial,
		ResponseHeaderTimeout: headers,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}}
}

// upstreamDown records that our server stopped answering. Health checks are
// skipped while jobs run, so nothing else would notice. The next check that
// passes marks it up again.
func (n *Node) upstreamDown(why string) {
	if n.upOK.Swap(false) {
		log.Printf("upstream %s: marked down: %s", n.cfg.Upstream, why)
	}
}

// stallBody cancels a response whose body sends nothing for too long. The clock
// runs only while a Read waits for our server, so time spent writing to a slow
// reader downstream never counts against the server.
//
// The first byte gets longer. Our server may spend minutes reading a long prompt
// before it sends anything, which is not a stall.
type stallBody struct {
	io.ReadCloser
	first   time.Duration // longest wait for the first byte
	wait    time.Duration // longest wait for any later one
	started bool
	fired   func()
	cancel  context.CancelFunc
}

func (b *stallBody) Read(p []byte) (int, error) {
	wait := b.wait
	if !b.started && b.first > wait {
		wait = b.first
	}
	t := time.AfterFunc(wait, b.fired)
	defer t.Stop()
	n, err := b.ReadCloser.Read(p)
	b.started = b.started || n > 0
	return n, err
}

func (b *stallBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

type inferReq struct {
	Job  string          `json:"job"` // client-chosen id, named in the receipt
	Path string          `json:"path"`
	Body json.RawMessage `json:"body"`
	Wait int64           `json:"wait_ms,omitempty"` // 1.1.0: how long the server may queue it
	// Progress says this client extends its header deadline on each
	// {status: 202} line with no position, so the server may hold the 200 until
	// the first byte of the answer. Clients that read the 202 lines but not this
	// way keep one fixed deadline, and leave this out.
	Progress bool `json:"progress,omitempty"`
	// Headers carries the E2EE request headers of a request sealed to the
	// server's TEE (internal/aci): five for E2EE v2, six for v2.1. Only those
	// names pass; servers that predate the field ignore it, and the TEE then
	// refuses the sealed body.
	Headers map[string]string `json:"headers,omitempty"`
}

type inferHdr struct {
	Status   int    `json:"status"`
	Error    string `json:"error,omitempty"`
	Position int    `json:"position,omitempty"` // 202: waiters ahead, 1 = next
	ETA      int64  `json:"eta_ms,omitempty"`   // 202: rough wait, 0 when unknown
	// MaxTokens, on a refusal, is the most new tokens this server gives per
	// request. It comes with the refusal of a request sealed with E2EE v2.1
	// that asks for more or names no limit: the server cannot lower the number
	// in a sealed body, so the client does and asks again.
	MaxTokens int `json:"max_tokens,omitempty"`
}

type peerError struct {
	status    int
	msg       string
	maxTokens int // see inferHdr.MaxTokens
}

func (e *peerError) Error() string { return fmt.Sprintf("%d: %s", e.status, e.msg) }

// inferPaths are the upstream endpoints a peer may call: OpenAI chat and
// completions, and Anthropic messages (Claude Code and other Anthropic clients).
var inferPaths = map[string]bool{"/chat/completions": true, "/completions": true, "/messages": true}

// meter counts tokens in a response to price it: prefill is cheap relative to decode.
type meter struct {
	prompt, completion int64
	chars              int64
	text               int64 // bytes of all the model wrote in a stream, for its speed only: never part of a receipt
	untold             int64 // bytes of text in a whole answer without usage: for the operator's own report only
	legacy             int64 // bytes of text in a /completions stream: for quotas only, since older versions sign receipts without it
	wrote              int64 // bytes of text, reasoning and tool calls in a stream: for the quota of one that was cut short only
	sealed             bool  // the text is ciphertext in hex: see plain
	reported           bool
	final              bool      // the usage came with the end of the answer or after it
	whole              bool      // our server ended the answer in good order, after its last event
	done               bool      // the stream reached its terminal event
	odd                bool      // done, but only by an event whose counts could not be read: quotas stay as without it
	end                bool      // the end of the last event: metering stops here
	out                hash.Hash // sha256 of the exact response bytes, for the receipt
}

func (m *meter) raw(b []byte) {
	if m.out == nil {
		m.out = sha256.New()
	}
	m.out.Write(b)
}

func (m *meter) sum() string {
	if m.out == nil {
		m.out = sha256.New()
	}
	return hex.EncodeToString(m.out.Sum(nil))
}

// usage holds token counts in either OpenAI or Anthropic shape.
type usage struct {
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	// Anthropic counts cached prompt tokens apart from input_tokens. A client
	// that marks cache_control (Claude Code does) can see input_tokens 0 with the
	// whole prompt here, so the prompt is the sum of the three.
	CacheWrite int64 `json:"cache_creation_input_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
}

// maxCount is more tokens than any answer has. It is far over what a receipt
// may state, so holding a count to it never changes a valid receipt.
const maxCount = 1 << 32

func (m *meter) usage(u *usage) {
	if u == nil {
		return
	}
	for _, n := range []*int64{&u.Prompt, &u.Completion, &u.Input, &u.Output, &u.CacheWrite, &u.CacheRead} {
		*n = min(max(*n, 0), maxCount)
	}
	if u.Prompt > 0 || u.Completion > 0 {
		m.prompt, m.completion = u.Prompt, u.Completion
	}
	// Anthropic streams input tokens in message_start and the running output
	// count in message_delta, so take each when present.
	if in := u.Input + u.CacheWrite + u.CacheRead; in > 0 {
		m.prompt = in
	}
	if u.Output > 0 {
		m.completion = u.Output
	}
	m.reported = true
}

type usageDoc struct {
	Type    string `json:"type"` // Anthropic message_stop
	Usage   *usage `json:"usage"`
	Message *struct {
		Usage *usage `json:"usage"`
	} `json:"message"` // Anthropic message_start
	Delta struct {
		Text       string  `json:"text"`
		StopReason *string `json:"stop_reason"`
		// Raw, here and below: a type we do not expect must not make the line
		// unreadable, since client and server have to count the same.
		Thinking json.RawMessage `json:"thinking"`
		Partial  json.RawMessage `json:"partial_json"`
	} `json:"delta"` // Anthropic content_block_delta
	Choices []struct {
		Delta struct {
			Content          string          `json:"content"`
			Reasoning        json.RawMessage `json:"reasoning"`
			ReasoningContent json.RawMessage `json:"reasoning_content"`
			ToolCalls        json.RawMessage `json:"tool_calls"`
		} `json:"delta"`
		Text         json.RawMessage `json:"text"` // completions
		FinishReason *string         `json:"finish_reason"`
	} `json:"choices"`
}

// written is the size of a value the model wrote; null and "" are nothing.
func written(raw json.RawMessage) int64 {
	if len(raw) <= 2 || string(raw) == "null" {
		return 0
	}
	return int64(len(raw) - 2)
}

// textLen is the length of the text in a value, 0 when it is not a string.
func textLen(raw json.RawMessage) int64 {
	var s string
	json.Unmarshal(raw, &s)
	return int64(len(s))
}

// toolLen is the length of the arguments in a tool_calls value. Not of the
// names: some servers repeat them in every chunk.
func (m *meter) toolLen(raw json.RawMessage) (n int64) {
	var calls []struct {
		Function struct{ Arguments json.RawMessage } `json:"function"`
	}
	json.Unmarshal(raw, &calls)
	for _, c := range calls {
		n += m.plain(textLen(c.Function.Arguments))
	}
	return n
}

// plain is about how much text a field of n bytes holds. A sealed one is hex of
// a 32-byte key, a 12-byte nonce, the text and a 16-byte tag.
func (m *meter) plain(n int64) int64 {
	if m.sealed {
		return max(n/2-60, 0)
	}
	return n
}

func (m *meter) sseLine(line []byte) {
	data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok {
		return
	}
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("[DONE]")) {
		m.done, m.end, m.odd = true, true, false
		return
	}
	var d usageDoc
	if err := json.Unmarshal(data, &d); err != nil {
		// A count written as 12.0, or text as a list of parts. Its counts stay
		// out, as every release has it, or the two sides of a receipt would
		// differ; but an answer that says it ended is whole. After a value of an
		// unexpected type the rest of d is filled in all the same.
		var odd *json.UnmarshalTypeError
		if errors.As(err, &odd) && d.ended() && !m.done {
			m.done, m.odd = true, true
		}
		return
	}
	if d.ended() {
		m.done, m.odd = true, false
	}
	if d.Type == "message_stop" {
		m.end = true
	}
	m.usage(d.Usage)
	if d.Message != nil {
		m.usage(d.Message.Usage)
	}
	wrote := m.wrote
	m.chars += int64(len(d.Delta.Text))
	m.text += int64(len(d.Delta.Text)) + written(d.Delta.Thinking) + written(d.Delta.Partial)
	m.wrote += int64(len(d.Delta.Text)) + textLen(d.Delta.Thinking) + textLen(d.Delta.Partial)
	for _, c := range d.Choices {
		var text string // completions; not a string: nothing to count
		json.Unmarshal(c.Text, &text)
		m.legacy += int64(len(text))
		m.chars += int64(len(c.Delta.Content))
		m.text += int64(len(c.Delta.Content)) + written(c.Delta.Reasoning) + written(c.Delta.ReasoningContent) + written(c.Delta.ToolCalls) + written(c.Text)
		m.wrote += int64(len(text)) + m.plain(int64(len(c.Delta.Content))) + m.toolLen(c.Delta.ToolCalls) +
			m.plain(max(textLen(c.Delta.Reasoning), textLen(c.Delta.ReasoningContent))) // some servers send both, with the same text
	}
	m.final = m.final && m.wrote == wrote || m.done && !m.odd && d.Usage != nil && d.Usage.Completion+d.Usage.Output > 0
}

// ended reports whether the event says that the answer is complete.
func (d *usageDoc) ended() bool {
	if d.Type == "message_stop" || d.Delta.StopReason != nil && *d.Delta.StopReason != "" {
		return true
	}
	for _, c := range d.Choices {
		if c.FinishReason != nil && *c.FinishReason != "" {
			return true
		}
	}
	return false
}

// body meters a whole non-streamed response. One that parses is complete.
func (m *meter) body(b []byte) {
	var d usageDoc
	if json.Unmarshal(b, &d) == nil {
		m.usage(d.Usage)
	}
	m.done = json.Valid(b)
	if !m.reported {
		var a struct {
			Choices []struct {
				Text    string `json:"text"`
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		json.Unmarshal(b, &a)
		for _, c := range a.Choices {
			m.untold += int64(len(c.Text) + len(c.Message.Content))
		}
	}
}

// tokens returns the counts to bill. An upstream that ignored include_usage
// is estimated at four characters per completion token.
func (m *meter) tokens() (prompt, completion int64) {
	if !m.reported {
		return 0, m.chars / 4
	}
	return m.prompt, m.completion
}

// speedTokens is how many tokens of a stream count for the server's speed. The
// server reports the number, but a token is at least a byte of what it wrote.
func (m *meter) speedTokens() int64 {
	_, c := m.tokens()
	return min(c, m.text)
}

func (m *meter) credits() int64 { return receipts.Price(m.tokens()) }

// line meters one SSE line. Nothing after the last event counts: the client
// and the server may each read a different amount past it (whichever one the
// other's reset or the local client's hang-up reaches first), and the receipt
// they sign has to match, so both stop at the same place.
func (m *meter) line(b []byte) {
	if m.end {
		return
	}
	m.sseLine(b) // this line may be the end
	m.raw(b)
}

// pipe copies a response body to dst, line by line for SSE so each event is
// flushed as it arrives, and meters it on the way.
func pipe(dst io.Writer, flush func(), src io.Reader, stream bool, m *meter) error {
	if !stream {
		b, err := io.ReadAll(src)
		if err != nil {
			return err
		}
		m.body(b)
		m.raw(b)
		if !m.done {
			return io.ErrUnexpectedEOF
		}
		_, err = dst.Write(b)
		return err
	}
	return pipeLines(dst, flush, src, m, 0)
}

var finishReason = regexp.MustCompile(`"finish_reason"\s*:\s*"[^"]`)

// notJSON are the numbers Python servers write that JSON does not have.
var notJSON = regexp.MustCompile(`([:\[,]\s*)(?:NaN|-?Infinity)`)

// firstChar is the first byte of an answer that is not white space.
func firstChar(r *bufio.Reader) byte {
	for i := 1; ; i++ {
		b, err := r.Peek(i)
		if err != nil {
			return 0
		}
		if c := b[i-1]; !bytes.ContainsRune([]byte(" \t\r\n"), rune(c)) {
			return c
		}
	}
}

// saysEnd reports whether a line of our own server names a finish_reason,
// wherever its dialect puts it, but not inside what the model wrote: the
// arguments of a tool call may come as an object with any key. A whole line that
// cannot be read gets the benefit of the doubt, one that was cut off does not.
func saysEnd(line []byte) bool {
	if !finishReason.Match(line) {
		return false
	}
	data, _ := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	var doc any
	if json.Unmarshal(notJSON.ReplaceAll(data, []byte("${1}null")), &doc) != nil {
		return bytes.HasSuffix(line, []byte("\n")) || bytes.HasSuffix(line, []byte("\r"))
	}
	return namesEnd(doc)
}

func namesEnd(v any) bool {
	switch v := v.(type) {
	case []any:
		return slices.ContainsFunc(v, namesEnd)
	case map[string]any:
		for k, x := range v {
			switch k {
			case "tool_calls", "function_call", "function", "arguments", "args", "parameters", "input",
				"content", "parsed", "partial_json", "reasoning", "reasoning_content", "thinking": // the model's
				continue
			case "finish_reason":
				if s, _ := x.(string); s != "" {
					return true
				}
			}
			if namesEnd(x) {
				return true
			}
		}
	}
	return false
}

// pipeOwn passes an answer of our own server on to the local client. Nothing
// is counted or signed here, so any server's dialect will do: only an answer
// that visibly ends too early is an error.
func pipeOwn(head *firstByte, src io.Reader) error {
	r := bufio.NewReader(src)
	switch firstChar(r) { // what came decides, not what was asked for
	case '{':
		head.stream = false
	case 'd', 'e', 'i', 'r', ':': // data, event, id, retry, a comment
		head.stream = true
	}
	if !head.stream {
		b, err := io.ReadAll(r)
		if !json.Valid(b) && !json.Valid(notJSON.ReplaceAll(b, []byte("${1}null"))) {
			return cmp.Or(err, io.ErrUnexpectedEOF)
		}
		_, err = head.Write(b)
		return err
	}
	var m meter
	ended := false
	err := pipeLines(writerFunc(func(line []byte) (int, error) {
		ended = ended || saysEnd(line)
		return head.Write(line)
	}), head.flush, r, &m, 0)
	switch {
	case head.werr != nil:
		return head.werr
	case m.done || ended: // whole, however the connection ended
		return nil
	case err == nil:
		return io.ErrUnexpectedEOF
	}
	return err
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// pipeLines copies SSE lines of at most limit bytes (0: any length), flushing
// each one. A line over the limit is an error, and nothing of it is copied.
func pipeLines(dst io.Writer, flush func(), src io.Reader, m *meter, limit int) error {
	r := bufio.NewReaderSize(src, 64<<10)
	var buf []byte
	for {
		line, err := readLine(r, buf, limit)
		buf = line
		if len(line) > 0 {
			m.line(line)
			if _, werr := dst.Write(line); werr != nil {
				return werr
			}
			if flush != nil {
				flush()
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// pipePeer is pipe for an answer from a peer: the size limits apply, and a
// non-streamed answer is written only once it is whole and parses.
func pipePeer(dst io.Writer, flush func(), src io.Reader, stream bool, m *meter) error {
	if stream {
		return pipeLines(dst, flush, src, m, maxPeerLine)
	}
	b, err := io.ReadAll(io.LimitReader(src, maxPeerBody+1))
	if err != nil {
		return err
	}
	if int64(len(b)) > maxPeerBody {
		return errPeerTooLarge
	}
	m.body(b)
	m.raw(b)
	if !m.done {
		return errPeerNotJSON
	}
	_, err = dst.Write(b)
	return err
}

// callUpstream sends a request written on this machine (the local gateway, an
// audit probe) to our own server, and any failure comes back in full.
func (n *Node) callUpstream(ctx context.Context, path string, raw []byte) (*http.Response, bool, error) {
	body, pe := decodeRequest(raw)
	if pe != nil {
		return nil, false, pe
	}
	return n.sendUpstream(ctx, path, body, nil)
}

// cacheSalt is the vLLM cache_salt for requests from a peer, and within a
// pool's requests, for one of its buyers. It is keyed by a secret of this
// process, so no peer can compute another's salt.
func (n *Node) cacheSalt(from peer.ID, buyer string) string {
	if len(buyer) > 128 {
		buyer = buyer[:128]
	}
	m := hmac.New(sha256.New, n.saltKey[:])
	m.Write([]byte(from.String() + "\x00" + buyer))
	return hex.EncodeToString(m.Sum(nil)[:16])
}

// callUpstreamForPeer is callUpstream for a request a stranger wrote: it passes
// the boundary in boundary_request.go on the way in and on the way out.
func (n *Node) callUpstreamForPeer(ctx context.Context, path string, raw []byte, from peer.ID, sealed map[string]string) (*http.Response, bool, *peerError) {
	body, pe := decodeRequest(raw)
	if pe != nil {
		return nil, false, pe
	}
	if sealedUnchanged(sealed) {
		if pe := n.checkSealedBody(path, body); pe != nil {
			return nil, false, pe
		}
	} else {
		given, _ := body["cache_salt"].(string) // read before the boundary drops it
		if _, _, pe := n.limitPeerRequest(path, body); pe != nil {
			return nil, false, pe
		}
		if sealed != nil {
			// The TEE's own gateway must refuse to route the prompt to a
			// provider it cannot verify, rather than fall back to a plain one.
			body["provider"] = map[string]any{"aci_verified": true}
		}
		if n.cfg.CacheSalt {
			if !n.cfg.PaidPeers[from] {
				given = "" // only a pool separates its buyers; others get one salt each
			}
			body["cache_salt"] = n.cacheSalt(from, given)
		}
	}
	resp, stream, err := n.sendUpstream(ctx, path, body, sealed)
	if err != nil {
		return nil, false, peerFacing(path, from, err.(*peerError))
	}
	return resp, stream, nil
}

func decodeRequest(raw []byte) (map[string]any, *peerError) {
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		return nil, &peerError{status: 400, msg: "bad json"}
	}
	return body, nil
}

// sendUpstream sends an OpenAI or Anthropic request for a public model name to our own server.
func (n *Node) sendUpstream(ctx context.Context, path string, body map[string]any, sealed map[string]string) (*http.Response, bool, error) {
	model, _ := body["model"].(string)
	up, ok := n.upstreamModel(model)
	if !ok {
		return nil, false, &peerError{status: 404, msg: fmt.Sprintf("model %q not served here", model)}
	}
	if sealed != nil && up != model {
		// The model name is part of what each sealed field is bound to.
		return nil, false, &peerError{status: 500, msg: fmt.Sprintf("this server renames %q, so sealed requests for it cannot open; its owner must share it under its own name", model)}
	}
	if left := n.upstreamCooling(up, time.Now()); left > 0 {
		return nil, false, upBusy(left)
	}
	body["model"] = up
	stream, _ := body["stream"].(bool)
	if sealedUnchanged(sealed) {
		// checkSealedBody found nothing this server would change, and nothing
		// may be changed: the TEE checks a digest of the body.
		resp, err := n.postUpstream(ctx, path, body, sealed)
		if err != nil {
			return nil, false, err
		}
		return resp, stream, nil
	}
	if defuses(path) {
		defuseRequest(body)
	}
	n.clamp(path, body)
	if lim, ok := n.imageLimit(up); ok {
		if d := trimImages(body, lim); d > 0 {
			log.Printf("dropped %d older image(s) from a %s request; the server takes %d", d, model, lim)
		}
	}
	if stream && path != "/messages" { // Anthropic streams always carry usage
		so, _ := body["stream_options"].(map[string]any)
		if so == nil {
			so = map[string]any{}
		}
		so["include_usage"] = true
		body["stream_options"] = so
	}
	resp, err := n.postUpstream(ctx, path, body, sealed)
	// A server that takes fewer images than the request carries says how
	// many it takes. Remember that and send the newest ones only, now and
	// from then on, rather than refuse every later turn of the session.
	if pe, ok := err.(*peerError); ok && pe.status == 400 {
		if lim, ok := imageLimitFrom(pe.msg); ok && trimImages(body, lim) > 0 {
			n.setImageLimit(up, lim)
			log.Printf("%s takes at most %d image(s) per request; sending only the newest %d", model, lim, lim)
			resp, err = n.postUpstream(ctx, path, body, sealed)
		}
	}
	if err != nil {
		return nil, false, err
	}
	return resp, stream, nil
}

// postUpstream sends a request to our own server. Any answer but 200 comes
// back as a *peerError carrying the server's status and message.
func (n *Node) postUpstream(ctx context.Context, path string, body map[string]any, sealed map[string]string) (*http.Response, error) {
	b, _ := json.Marshal(body)
	ctx, cancel := context.WithCancel(ctx)
	req, _ := http.NewRequestWithContext(ctx, "POST", n.cfg.Upstream+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if path == "/messages" {
		// Anthropic-style servers (NVIDIA Flare, Anthropic's own) refuse a
		// /messages request without it; vLLM and SGLang ignore it.
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	for k, v := range sealed {
		req.Header.Set(k, v)
	}
	n.upstreamAuth(req)
	resp, err := n.http.Do(req)
	if err != nil {
		// A transport timeout, not the caller's own deadline or hang-up.
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() && ctx.Err() == nil {
			n.upstreamDown("no response in time")
		}
		cancel()
		return nil, &peerError{status: 502, msg: "upstream: " + err.Error()}
	}
	first := max(n.timers.upstreamStall, n.cfg.UpstreamTimeout)
	resp.Body = &stallBody{ReadCloser: resp.Body, first: first, wait: n.timers.upstreamStall, cancel: cancel, fired: func() {
		n.upstreamDown("a response stopped sending")
		cancel()
	}}
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode == 429 {
			model, _ := body["model"].(string)
			return nil, n.coolUpstream(model, string(msg), resp.Header, time.Now())
		}
		return nil, &peerError{status: resp.StatusCode, msg: string(msg)}
	}
	return resp, nil
}

// specialOpen starts every DeepSeek chat-template token (<｜User｜>,
// <｜deepseek_image｜>, ...). Its bar is the full-width U+FF5C.
const specialOpen = "<｜"

// defuses reports whether requests on path get defused. Legacy /completions
// is left alone: a raw prompt may spell its template tokens on purpose.
func defuses(path string) bool { return path != "/completions" }

// defuse puts a zero-width space after the '<' of every special token in the
// strings of a decoded chat request, so the tokenizer reads them as plain text.
// vLLM refuses a request whose text holds <｜deepseek_image｜>, and a model can
// echo such a token into the history an agent resends on every turn.
func defuse(v any) (any, bool) {
	switch x := v.(type) {
	case string:
		if strings.Contains(x, specialOpen) {
			return strings.ReplaceAll(x, specialOpen, "<\u200b｜"), true
		}
	case map[string]any:
		changed := false
		for k, e := range x {
			if d, ok := defuse(e); ok {
				x[k], changed = d, true
			}
		}
		return x, changed
	case []any:
		changed := false
		for i, e := range x {
			if d, ok := defuse(e); ok {
				x[i], changed = d, true
			}
		}
		return x, changed
	}
	return v, false
}

// keepKeys are request fields passed on as sent: a stop sequence is matched
// against the model's output, where special tokens are not defused.
var keepKeys = map[string]bool{"stop": true, "stop_sequences": true}

// defuseRequest is defuse for a decoded request, except its keepKeys. Only
// top-level keys are kept: a tool argument named stop is still prompt text.
func defuseRequest(body map[string]any) bool {
	changed := false
	for k, e := range body {
		if keepKeys[k] {
			continue
		}
		if d, ok := defuse(e); ok {
			body[k], changed = d, true
		}
	}
	return changed
}

// defuseBody is defuseRequest for a raw request body. A body without special
// tokens comes back unchanged, byte for byte, and without being decoded.
func defuseBody(raw []byte) []byte {
	if !bytes.Contains(raw, []byte("｜")) && !bytes.Contains(raw, []byte(`\uff5c`)) &&
		!bytes.Contains(raw, []byte(`\uFF5C`)) {
		return raw
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var body map[string]any
	if d.Decode(&body) != nil || !defuseRequest(body) {
		return raw
	}
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false) // keep < > & as they are, so the body does not grow
	if e.Encode(body) != nil {
		return raw
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n"))
}

// clamp keeps a peer from asking for more than one bounded answer: one
// choice, and at most MaxTokens new tokens (set when the client gave none,
// except on legacy /completions whose servers default to a short answer).
func (n *Node) clamp(path string, body map[string]any) bool {
	return clampTokens(path, body, n.cfg.MaxTokens)
}

// clampTokens is clamp for a limit of new tokens (0: none). It reports whether
// it changed the body.
func clampTokens(path string, body map[string]any, limit int) (changed bool) {
	for _, k := range []string{"n", "best_of"} {
		if _, ok := body[k]; ok {
			delete(body, k)
			changed = true
		}
	}
	if limit <= 0 {
		return changed
	}
	set := false
	for _, k := range []string{"max_tokens", "max_completion_tokens"} {
		v, has := body[k]
		if f, ok := jsonNumber(v); ok {
			if f > float64(limit) {
				body[k], changed = float64(limit), true
			}
			set = true
		} else if has {
			delete(body, k)
			changed = true
		}
	}
	if !set && path != "/completions" {
		body["max_tokens"], changed = float64(limit), true
	}
	return changed
}

// jsonNumber reads a decoded JSON number, whichever way it was decoded.
func jsonNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

// sealedUnchanged reports whether a request with these E2EE headers must reach
// the TEE as its client sent it. E2EE v2.1 seals a digest of the whole body
// with the request (internal/aci), so a server can refuse such a request and
// cannot change it: the TEE would refuse the changed one.
func sealedUnchanged(sealed map[string]string) bool {
	return sealed["X-E2EE-Version"] == "2.1"
}

// aciVerified is the one provider preference a sealed request carries: the
// TEE's gateway may hand the prompt only to a provider it has verified. Under
// E2EE v2 the server adds it. Under v2.1 the client does, and the body digest
// keeps a server from taking it out.
func aciVerified() map[string]any { return map[string]any{"aci_verified": true} }

// overTokenLimit refuses a sealed request that asks for more than one answer
// within this server's token limit, and names the limit.
func (n *Node) overTokenLimit() *peerError {
	limit := "one answer per request"
	if n.cfg.MaxTokens > 0 {
		limit = fmt.Sprintf("one answer of at most %d new tokens per request", n.cfg.MaxTokens)
	}
	return &peerError{status: 400, maxTokens: n.cfg.MaxTokens,
		msg: "this server gives " + limit + "; a request sealed with E2EE v2.1 cannot be changed on the way: set max_tokens within that, and leave out n and best_of"}
}

// checkSealedBody is what a server does to a request it must pass on unchanged
// (sealedUnchanged): everything it would otherwise fix in a peer's request, it
// checks instead, and refuses the request if anything would change. The client
// applies the same rules before it seals (prepareSealed), so its requests pass.
func (n *Node) checkSealedBody(path string, body map[string]any) *peerError {
	const why = "; a request sealed with E2EE v2.1 cannot be changed on the way"
	provider, has := body["provider"]
	if has {
		if p, ok := provider.(map[string]any); !ok || len(p) != 1 || p["aci_verified"] != true {
			return &peerError{status: 400, msg: "a sealed request may carry no provider preference but aci_verified"}
		}
		delete(body, "provider") // not a field peers may send otherwise
	}
	dropped, replaced, pe := n.limitPeerRequest(path, body)
	if pe != nil {
		return pe
	}
	if has {
		body["provider"] = provider
	}
	if len(dropped) > 0 {
		return &peerError{status: 400, msg: "this server does not pass on the request field(s) " + fieldNames(dropped) + why + ": leave them out"}
	}
	if replaced > 0 {
		return &peerError{status: 400, msg: "this server takes only text and inline images" + why}
	}
	if n.clamp(path, body) {
		return n.overTokenLimit()
	}
	if stream, _ := body["stream"].(bool); stream {
		// The answer's text is sealed, so its usage report is all this
		// server has to count the tokens by.
		if so, _ := body["stream_options"].(map[string]any); so["include_usage"] != true {
			return &peerError{status: 400, msg: "a sealed streamed request must ask for usage (stream_options.include_usage)" + why}
		}
	}
	return nil
}

// handleInfer serves one inference request from a peer.
func (n *Node) handleInfer(s network.Stream) {
	remote := s.Conn().RemotePeer()
	// A failed write to the peer, or the peer leaving, stops the upstream
	// generation too.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &peerWriter{s: s, stall: n.timers.writeStall, lost: cancel}
	reply := out.reply
	// A peer may still be writing a request we will not read. Nothing tells it
	// that on every transport, so after the refusal its write is cut off.
	refuse := func(status int, msg string) {
		reply(status, msg)
		s.CloseWrite()
		time.AfterFunc(n.timers.refuseGrace, func() { s.Reset() })
	}
	if n.closing.Load() {
		refuse(503, "this node is shutting down")
		return
	}
	// The operator turned sharing off (share.go): peers that still have this
	// node from an earlier announce learn it here, before any slot or quota.
	// Holding the session keeps a job that finishes after "off" in it.
	sess := n.share.current()
	if sess == nil {
		refuse(503, msgSharingOff)
		return
	}
	// A denied peer is refused before its body is read, so it cannot hold a
	// reader slot or part of the byte budget while it waits. admit checks this
	// again, for callers that do not come through here.
	remoteAddr := s.Conn().RemoteMultiaddr().String()
	if n.cfg.Deny[remote] {
		n.refused.deny.Add(1)
		refuse(403, msgDenied)
		return
	}
	if e, ok := n.fileDenial(remote, remoteAddr); ok {
		n.refused.deny.Add(1)
		refuse(403, denyMsg(e))
		return
	}
	if len(n.cfg.Allow) > 0 && !n.cfg.Allow[remote] {
		n.refused.allow.Add(1)
		refuse(403, notAllowedText(remote))
		return
	}
	// Peer ids are free, so strangers may not use every place: part of them, and
	// of the byte budget, stays open for nodes this server knows.
	known := n.knownPeer(remote)
	if !n.gate.enter(remote, known) {
		n.refused.busy.Add(1)
		refuse(429, msgBusy)
		return
	}
	bytesHeld := &bodyHold{gate: &n.gate, known: known}
	defer bytesHeld.release()
	s.SetReadDeadline(time.Now().Add(readTimeout))
	req, err := readInferRequest(s, bytesHeld)
	s.SetReadDeadline(time.Time{})
	n.gate.leave(remote)
	if errors.Is(err, errBodyBudget) {
		n.refused.busy.Add(1)
		refuse(429, msgBusy)
		return
	}
	if err != nil {
		refuse(400, "bad request")
		return
	}
	defer s.Close()
	sealed := sealedHeaders(req.Headers)
	if n.cfg.E2EEOnly && (sealed == nil || req.Path != "/chat/completions") {
		reply(403, msgSealedOnly)
		return
	}
	if !n.cfg.E2EEOnly {
		sealed = nil // our server does not open sealed requests; pass nothing on
	}
	if sealed == nil {
		if k := n.markerHit(req.Body); k != "" {
			n.denyForMarker(remote, k)
			n.refused.deny.Add(1)
			reply(403, msgDenied)
			return
		}
	}
	if sealedUnchanged(sealed) && n.cfg.MaxTokens > 0 {
		// Said now, before the request waits for a slot: a client that does
		// not know this server's limit yet learns it from this refusal and
		// asks again. checkSealedBody makes the same check, in full, later.
		var asked struct {
			MaxTokens           *float64 `json:"max_tokens"`
			MaxCompletionTokens *float64 `json:"max_completion_tokens"`
		}
		if json.Unmarshal(req.Body, &asked) == nil {
			most, named := 0.0, false
			for _, v := range []*float64{asked.MaxTokens, asked.MaxCompletionTokens} {
				if v != nil {
					most, named = max(most, *v), true
				}
			}
			if !named || most > float64(n.cfg.MaxTokens) {
				out.replyErr(n.overTokenLimit())
				return
			}
		}
	}
	go out.watch(ctx, n.timers.gonePoll)
	// What the request may cost at most, reserved against the daily quota
	// while it runs. clamp() in callUpstream applies the same bound.
	var meta struct {
		Model               string `json:"model"`
		MaxTokens           int64  `json:"max_tokens"`
		MaxCompletionTokens int64  `json:"max_completion_tokens"`
	}
	json.Unmarshal(req.Body, &meta)
	worst := max(meta.MaxTokens, meta.MaxCompletionTokens)
	if worst <= 0 {
		worst = int64(n.cfg.MaxTokens)
	}
	if n.cfg.MaxTokens > 0 {
		worst = min(worst, int64(n.cfg.MaxTokens)) // clamp() applies the same cap
	}
	worst = min(worst, maxCount)
	// A job also pays for its prompt (a quarter credit per token), so leave
	// room for it. The body is at most maxRequest bytes, so this is bounded.
	bodyLen := int64(len(req.Body))
	amount := receipts.Price(bodyLen/4, worst)
	wait := time.Duration(0)
	if s.Protocol() == protocol.InferProto2 {
		ms := min(req.Wait, int64(maxWait/time.Millisecond)) // clamp first: no overflow
		if ms < 0 {
			ms = 0
		}
		wait = time.Duration(ms) * time.Millisecond
	}
	if e, ok := n.fileDenial(remote, remoteAddr); ok {
		n.refused.deny.Add(1)
		reply(403, denyMsg(e))
		return
	}
	status, msg, a := n.admitWithAddr(remote, remoteAddr, meta.Model, time.Now(), wait, amount)
	if a.w == nil && status != 0 {
		reply(status, msg)
		return
	}
	tk, held := a.t, a.w == nil
	m := meter{sealed: sealed != nil}
	promptFloor := false // the job charges at least its body size; see quotaCredits
	defer func() {
		if held {
			n.done(tk, quotaCredits(&m, bodyLen, promptFloor), time.Now())
		}
	}()
	if a.w != nil {
		// Say where it stands, then wait on this stream for a slot. A line
		// every second also tells us the peer is still there: the write
		// fails once it gave up, and the place goes to someone else.
		say := func() bool {
			pos := n.position(a.w)
			hdr, _ := json.Marshal(inferHdr{Status: 202, Position: pos, ETA: n.eta(pos)})
			_, err := out.Write(append(hdr, '\n'))
			return err == nil
		}
		leave := func() {
			if !n.cancelWait(a.w) { // it was granted as the peer left
				n.done(a.w.t, 0, time.Now())
			}
		}
		if !say() {
			leave()
			return
		}
		timer := time.NewTimer(wait)
		defer timer.Stop()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		waiting := true
		for waiting {
			select {
			case <-a.w.ready:
				waiting = false
			case <-a.w.evicted:
				reply(429, msgQueueFull)
				return
			case <-ctx.Done():
				leave()
				return
			case <-tick.C:
				// A slot may have come free without a done() call here
				// (an operator's own request, say), so check again.
				n.dispatch()
				if !say() {
					leave()
					return
				}
			case <-timer.C:
				if n.cancelWait(a.w) {
					if a.w.late && a.w.class == classIdle {
						reply(429, msgUninvited)
						return
					}
					reply(429, msgBusy)
					return
				}
				<-a.w.ready // lost the race: the slot is ours
				waiting = false
			}
		}
		tk, held = a.w.t, true
	}
	bytesHeld.release() // the job started, so its slot now bounds its body

	stopProgress := func() {}
	if wait > 0 {
		stopProgress = out.progress(n.timers.progress)
	}
	resp, stream, pe := n.callUpstreamForPeer(ctx, req.Path, req.Body, remote, sealed)
	var answer io.Reader
	if pe == nil {
		defer resp.Body.Close()
		answer = resp.Body
		if wait > 0 && req.Progress {
			// A long prompt can keep the first byte minutes away. Waiting for it
			// here keeps the progress lines going, and a server that fails
			// before it sends anything gives an error, not an empty answer.
			first := bufio.NewReaderSize(resp.Body, 64<<10)
			if _, err := first.Peek(1); err != nil {
				pe = &peerError{status: 502, msg: msgUpstream}
			}
			answer = first
		}
	}
	stopProgress() // no 202 line can follow this, so none lands after the 200
	req.Body = nil // a long generation does not need it
	if pe != nil {
		promptFloor = ctx.Err() != nil // the peer left while our server worked
		out.replyErr(pe)
		return
	}
	reply(200, "")
	err = pipe(out, nil, answer, stream, &m)
	if err == nil && !m.done {
		err = io.ErrUnexpectedEOF // our server closed it in good order, but before the end
	}
	m.whole = err == nil && !m.odd            // an odd end changes no quota
	promptFloor = m.whole || ctx.Err() != nil // not when our own server broke
	if err != nil && !m.done {
		if m.text > 0 {
			// Our server broke it off, and its last lines often say why. A reset
			// drops what the peer has not read yet, so give it a moment. Not when
			// it wrote nothing: the peer had better ask another server at once.
			select {
			case <-ctx.Done():
			case <-time.After(cutGrace):
			}
		}
		s.Reset() // a cut answer must not end like a complete one
	}
	n.ledger.Served(remote, m.credits())
	prompt, completion := m.tokens()
	shown, credits := completion, m.credits()
	if !m.reported { // the receipt leaves this text out, the operator's own view does not
		shown += (m.legacy + m.untold) / 4
		credits = receipts.Price(prompt, shown)
	}
	n.share.served(sess, remote.String(), prompt, shown, credits)
	if req.Job != "" {
		n.receipts.Served(req.Job, remote, meta.Model, prompt, completion, m.sum(), m.credits())
	}
}

// quotaCredits is what a job counts against daily quotas. A job that ends with
// no usage reported still made our server read its prompt, so that part is
// estimated from the body: four bytes per token, a quarter credit per token.
// A stream whose client left before the final usage counts what it was sent, at
// four bytes per token: Anthropic's first event already reports a usage, with
// next to no output in it.
//
// m.credits and m.tokens go into the signed receipt, and client and server must
// compute the same value there, so they are never adjusted for this.
func quotaCredits(m *meter, bodyLen int64, promptFloor bool) int64 {
	if m.reported && (!promptFloor || m.whole || m.final || m.end) {
		return m.credits()
	}
	if !promptFloor {
		if m.sealed {
			return min(m.credits(), m.wrote/4) // m.credits counts the ciphertext
		}
		return m.credits()
	}
	prompt, completion := m.tokens()
	if prompt == 0 {
		prompt = bodyLen / 4
	}
	if !m.reported {
		completion += m.legacy / 4
		if m.sealed {
			completion = 0 // counted from ciphertext
		}
	}
	return receipts.Price(prompt, max(completion, m.wrote/4))
}

// infer runs a request on peer p and writes the response to w. started reports
// whether anything reached w; until then the caller may retry another peer.
// A nil error means a complete response, and only that earns a receipt.
// wait is how long the peer may queue it; a peer that predates the queue
// answers at once, as before.
func (n *Node) infer(ctx context.Context, p peer.ID, path string, body []byte, stream bool,
	w http.ResponseWriter, wait time.Duration) (started bool, err error) {
	return n.inferSealed(ctx, p, path, body, stream, w, wait, nil, "")
}

// minSpeedTokens is the shortest streamed answer whose speed is recorded: a
// few tokens say more about the first byte than about the speed.
const minSpeedTokens = 32

// inferSealed is infer for a body sealed to the server's TEE: sealed holds its
// E2EE headers, which the server passes on to its upstream. When speedKey is
// set, a whole streamed answer records the server's speed under that model.
func (n *Node) inferSealed(ctx context.Context, p peer.ID, path string, body []byte, stream bool,
	w http.ResponseWriter, wait time.Duration, sealed map[string]string, speedKey string) (started bool, err error) {
	n.addRelayPaths(p)
	proto := p2pproto.ID(protocol.InferProto2)
	req := inferReq{Job: rand.Text(), Path: path, Body: body, Headers: sealed}
	if wait > 0 {
		req.Wait, req.Progress = wait.Milliseconds(), true
	}
	s, err := n.openInfer(ctx, p, proto)
	if errors.Is(err, multistream.ErrNotSupported[p2pproto.ID]{}) {
		// An older node has no queue: ask it the old way. Any other error says
		// nothing about its version, and it goes straight back.
		proto, req.Wait, req.Progress = protocol.InferProto, 0, false
		s, err = n.openInfer(ctx, p, proto)
	}
	if err != nil {
		return false, err
	}
	// A refusal or a whole answer closes the stream. Anything else resets it,
	// so the peer stops sending.
	defer func() {
		var pe *peerError
		if err != nil && !errors.As(err, &pe) {
			s.Reset()
			return
		}
		s.Close()
	}()
	// A client that leaves once it has the whole text (at finish_reason) must
	// not cost the server its receipt: the usage that both sign comes just
	// after. So the stream may still reach its end, for a moment.
	var whole atomic.Bool
	ended := make(chan struct{})
	defer close(ended)
	stop := context.AfterFunc(ctx, func() {
		if whole.Load() {
			select {
			case <-ended:
				return
			case <-time.After(usageWait):
			}
		}
		s.Reset()
	})
	defer stop()

	// A peer that stops reading must not hold the request here.
	s.SetWriteDeadline(time.Now().Add(requestWriteStall))
	if _, err := s.Write(requestLine(req)); err != nil {
		return false, err
	}
	s.CloseWrite()
	// Bound the wait for a header: a peer that keeps sending 202 lines must
	// not hold this request (and the gateway's writer) forever. Once the
	// header is in, the deadline restarts with each read, so a long generation
	// is not cut and a silent peer ends.
	grace := headerGrace
	if stream {
		grace = streamHeaderGrace
	}
	deadline := time.Now().Add(wait + grace)
	s.SetReadDeadline(deadline)
	in := &stallReader{s: s}
	r := bufio.NewReaderSize(in, 64<<10)
	var hdr inferHdr
	var firstBeat time.Time
	for {
		// ReadSlice keeps one header line inside the buffer, so a peer
		// cannot make us grow it without bound.
		line, err := r.ReadSlice('\n')
		if err != nil {
			return false, err
		}
		hdr = inferHdr{} // a field this line leaves out must not keep the last line's value
		if err := json.Unmarshal(line, &hdr); err != nil {
			return false, err
		}
		if hdr.Status != 202 {
			break
		}
		if hdr.Position != 0 { // queued; the slot comes on this stream
			continue
		}
		// Position 0: the job holds a slot and waits on its model server.
		now := time.Now()
		if firstBeat.IsZero() {
			firstBeat = now
		}
		next := now.Add(progressStall)
		if last := firstBeat.Add(maxGenerate); next.After(last) {
			next = last
		}
		if next.After(deadline) {
			deadline = next
			s.SetReadDeadline(deadline)
		}
	}
	if hdr.Status != 200 {
		return false, &peerError{status: hdr.Status, msg: cleanPeerText(hdr.Error, maxPeerText), maxTokens: max(hdr.MaxTokens, 0)}
	}
	in.stall = peerStall
	var m meter
	head := &firstByte{w: w, stream: stream, served: p}
	ow, opening := w.(*openWriter)
	err = pipePeer(&tailWriter{w: head, m: &m, whole: &whole, sealed: ow}, head.flush, r, stream, &m)
	started = head.flusher != nil
	// A sealed answer is checked as it opens, and once more when it is all
	// in. One that fails earns the server no receipt and no ledger credit:
	// what arrived was not the TEE's answer, or not all of it. The meter has
	// seen [DONE] or a whole body by then, so this comes before m.done.
	if opening && m.done {
		ow.end()
	}
	refused := opening && ow.err != nil
	switch {
	case refused:
		err = ow.err
	case m.done:
		// The response reached its last event. A client that hangs up here
		// (agents close the request once they see [DONE]) resets the stream
		// while we wait for EOF; the peer did not fail.
		err = nil
	case head.werr != nil:
		err = errLocalGone
	case err == nil && started:
		err = errPeerCut
	case err == nil:
		err = errPeerNoAnswer
	}
	if started && !refused {
		n.ledger.Received(p, m.credits())
	}
	if err == nil && stream && speedKey != "" {
		if c := m.speedTokens(); c >= minSpeedTokens {
			if d := time.Since(head.at); d > 0 {
				// The first token came with the first byte: the rest took d.
				n.peerMem.measured(p, speedKey, float64(c-1)/d.Seconds(), time.Now())
			}
		}
	}
	if err == nil {
		var model struct{ Model string }
		json.Unmarshal(body, &model)
		go func() {
			if err := n.sendReceipt(p, req.Job, model.Model, m); err != nil {
				log.Printf("receipt to %s: %v", p, err)
			}
		}()
	}
	return started, err
}

// usageWait is how long an answer whose text is complete may take to its last
// event after the local client left.
var usageWait = 2 * time.Second

// tailWriter passes an answer on to the local client. Once its text is
// complete, a client that has left is no reason to stop reading. A sealed
// answer that does not open is one, always.
type tailWriter struct {
	w      io.Writer
	m      *meter
	whole  *atomic.Bool
	sealed *openWriter // nil: not a sealed answer
}

func (t *tailWriter) Write(b []byte) (int, error) {
	n, err := t.w.Write(b)
	if t.m.done && (t.sealed == nil || t.sealed.err == nil) {
		t.whole.Store(true)
		var bad badMessage
		if err != nil && !errors.As(err, &bad) {
			return len(b), nil
		}
	}
	return n, err
}

// requestLine is the line that starts an inference stream. HTML escaping stays
// off so the body goes out no larger than it came: < would take six bytes, and
// a body within maxGatewayBody could then pass the peer's limit.
func requestLine(req inferReq) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	e.Encode(req) // ends the line
	return b.Bytes()
}

// openInfer opens one inference stream to p. The time limit covers the opening
// only: the stream outlives this context.
func (n *Node) openInfer(ctx context.Context, p peer.ID, proto p2pproto.ID) (network.Stream, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	s, err := n.host.NewStream(network.WithAllowLimitedConn(ctx, "infer"), p, proto)
	return s, n.dialFailed(p, err)
}

// errDial marks a request that failed because no connection to the server could
// be made.
var errDial = errors.New("no connection")

// dialFailed marks err, from opening a stream to p, with errDial when there is
// no connection to p at all.
func (n *Node) dialFailed(p peer.ID, err error) error {
	if err == nil {
		return nil
	}
	switch n.host.Network().Connectedness(p) {
	case network.Connected, network.Limited:
		return err
	}
	return fmt.Errorf("%w: %w", errDial, err)
}

// firstByte writes the response head on the first body byte. Until then
// nothing has reached the local client, so the gateway can still try another
// peer. It remembers a failed write: that is the local client gone, not the
// peer failing.
type firstByte struct {
	w       http.ResponseWriter
	stream  bool
	served  peer.ID
	flusher func()    // set once the head is written
	at      time.Time // when the first body byte came
	werr    error
}

func (h *firstByte) Write(b []byte) (int, error) {
	if h.flusher == nil {
		h.at = time.Now()
		h.flusher = writeHead(h.w, h.stream, h.served)
	}
	n, err := h.w.Write(b)
	if err != nil {
		h.werr = err
	}
	return n, err
}

func (h *firstByte) flush() {
	if h.flusher != nil {
		h.flusher()
	}
}

// writeHead sets response headers and returns a flusher.
func writeHead(w http.ResponseWriter, stream bool, served peer.ID) func() {
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	if served != "" {
		w.Header().Set("X-Bitllm-Peer", served.String())
	}
	w.WriteHeader(200)
	f, _ := w.(http.Flusher)
	return func() {
		if f != nil {
			f.Flush()
		}
	}
}
