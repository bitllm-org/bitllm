package node

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bitllm-org/bitllm/internal/account"
	"github.com/bitllm-org/bitllm/internal/aci"
	"github.com/bitllm-org/bitllm/internal/assets"
	"github.com/bitllm-org/bitllm/internal/models"
	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/libp2p/go-libp2p/core/peer"
)

// busyWait is how long a request queues when every peer serving its model is
// busy. The waiting itself happens on one stream, in the server's queue; this
// is the longest the gateway keeps trying.
var busyWait = 60 * time.Second

// busyBackoff is how long the gateway waits before trying again when every
// peer refused at once (its queue full, or a node too old to queue at all).
var busyBackoff = time.Second

// peerWait is the longest one peer may hold the request while another
// candidate is still untried. Without it a deep queue on the first peer
// hides an idle second one for the whole busyWait.
var peerWait = 15 * time.Second

// New does not wait for the network, so right after a start the gateway may
// not have heard of any peer yet. A request for a peer model made within
// startupWindow of the start waits up to startupWait for a first candidate,
// looking again every startupPoll. When every server it has heard of is closed
// to this node, it waits up to closedWait for one that is not: two servers of
// one model were seen to show up as much as six seconds apart.
var (
	startupWindow = 30 * time.Second
	startupWait   = 15 * time.Second
	closedWait    = 8 * time.Second
	startupPoll   = 250 * time.Millisecond
)

// Gateway is the local OpenAI-compatible endpoint. Point any agent at it; it
// answers from our own upstream when we serve the model, otherwise from a peer.
func (n *Node) Gateway() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", n.listModels)
	mux.HandleFunc("POST /v1/chat/completions", n.complete("/chat/completions"))
	mux.HandleFunc("POST /v1/completions", n.complete("/completions"))
	mux.HandleFunc("POST /v1/messages", n.complete("/messages"))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(assets.UI)
	})
	mux.HandleFunc("GET /status", n.status)
	mux.HandleFunc("GET /share", n.shareGet)
	mux.HandleFunc("POST /share", n.sharePost)
	mux.HandleFunc("GET /queue", n.queueView)
	mux.HandleFunc("GET /network", n.network)
	mux.HandleFunc("GET /logs", n.logs)
	mux.HandleFunc("GET /audits", n.auditList)
	mux.HandleFunc("GET /account", n.account)
	mux.HandleFunc("POST /account/message", n.accountMessage)
	mux.HandleFunc("POST /account/link", n.accountLink)
	mux.HandleFunc("GET /members/me", n.membersMe)
	mux.HandleFunc("GET /members", n.membersList)
	mux.HandleFunc("POST /members", n.membersPost)
	mux.HandleFunc("GET /credits", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(n.creditsTable())
	})
	return sameOrigin(requireKey(n.cfg.GatewayKey, mux))
}

// sameOrigin refuses requests from other web pages. The gateway listens on
// localhost without auth, so without this any website you visit could spend
// your credits or relink your node through your browser. Checking Origin
// alone is not enough: with DNS rebinding a page at evil.example resolves its
// own name to 127.0.0.1, and then Origin and Host agree. So the Host must
// also be an IP literal or localhost, which a rebinding page cannot send.
func sameOrigin(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !localHost(r.Host) {
			jsonErr(w, 403, "use http://127.0.0.1 or http://localhost to reach the gateway")
			return
		}
		if o := r.Header.Get("Origin"); r.Method != "GET" && o != "" &&
			o != "http://"+r.Host && o != "https://"+r.Host {
			jsonErr(w, 403, "cross-origin request refused")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// requireKey asks every request for the gateway key, when there is one. Only
// GET / goes without: that page holds no data, and it is how a browser gets the
// key to attach to its own requests. The key is hashed first so the comparison
// takes the same time whatever the length of what was sent.
func requireKey(key string, h http.Handler) http.Handler {
	if key == "" {
		return h
	}
	want := sha256.Sum256([]byte(key))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method != "GET" || r.URL.Path != "/") && !carriesKey(r, want) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="bitllm"`)
			jsonErr(w, 401, "this gateway has a key: send it as Authorization: Bearer or x-api-key")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// carriesKey checks the two headers clients send their API key in: OpenAI
// clients use Authorization, Claude Code x-api-key. Both are always compared.
func carriesKey(r *http.Request, want [sha256.Size]byte) bool {
	bearer := ""
	if scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
		bearer = strings.TrimSpace(token)
	}
	a, b := sha256.Sum256([]byte(bearer)), sha256.Sum256([]byte(r.Header.Get("x-api-key")))
	return subtle.ConstantTimeCompare(a[:], want[:])|subtle.ConstantTimeCompare(b[:], want[:]) == 1
}

func localHost(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	host = strings.ToLower(strings.Trim(host, "[]")) // a name in any case is the same name
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	return host == "localhost" || strings.HasSuffix(host, ".localhost")
}

func jsonErr(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"message": msg}})
}

// A request line to a peer must fit maxRequest, the limit the peer reads it
// under, so the gateway keeps room for what goes around the body: the job id,
// the path, wait_ms, the field names and the newline.
const (
	inferWrapper   = 256
	maxGatewayBody = maxRequest - inferWrapper
)

var msgTooLarge = fmt.Sprintf("request body is over this gateway's limit of %d bytes (about %d MiB)", maxGatewayBody, maxRequest>>20)

// retryAfter is the Retry-After of a 429, in seconds. By then the gateway has
// already waited out busyWait, so the client need not hold back for long.
const retryAfter = "10"

// gatewayErr answers an error from a completions route in the shape of the API
// the client is speaking.
func gatewayErr(w http.ResponseWriter, path string, status int, msg string) {
	if status == 429 {
		w.Header().Set("Retry-After", retryAfter)
	}
	if path != "/messages" {
		jsonErr(w, status, msg)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": anthropicErrType(status), "message": msg},
	})
}

// anthropicErrType is the error type Anthropic's API uses for a status.
func anthropicErrType(status int) string {
	switch status {
	case 401:
		return "authentication_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 413:
		return "request_too_large"
	case 429:
		return "rate_limit_error"
	case 504:
		return "timeout_error"
	}
	if status >= 400 && status < 500 {
		return "invalid_request_error"
	}
	return "api_error"
}

// askPeerHeader on a gateway request names the only server to ask.
const askPeerHeader = "X-Bitllm-Ask-Peer"

func (n *Node) listModels(w http.ResponseWriter, r *http.Request) {
	nodes := map[string]int{}
	// The shortest context any server of a model states: a request that fits
	// it fits whichever server answers.
	ctxLen := map[string]int{}
	shortest := func(m string, c int) {
		if c > 0 && (ctxLen[m] == 0 || c < ctxLen[m]) {
			ctxLen[m] = c
		}
	}
	// What a user of this node can expect: a model that answered it goes
	// first, then one not tried yet, then one whose every server failed when
	// last asked, then one whose every server says it gives nothing for free.
	const answered, unknown, failing, notFree = 0, 1, 2, 3
	stateNames := []string{"answered", "untested", "failing", "not_free"}
	seen := map[string]int{}
	own := n.contexts()
	for _, m := range n.modelNames() {
		if n.ownModel(m) {
			nodes[m]++
			seen[m] = answered
			shortest(m, own[m])
		}
	}
	now := time.Now()
	withPeers := r.URL.Query().Get("peers") == "1"
	peersOf, peerNames, peerTerms := map[string][]string{}, map[string]string{}, map[string]protocol.Terms{}
	for p, a := range n.alive() {
		if name := a.NodeName(); name != "" {
			peerNames[p.String()] = name
		}
		if t, ok := a.FreeTerms(); ok {
			peerTerms[p.String()] = t
		}
		for _, m := range a.Models {
			nodes[m]++
			if withPeers {
				peersOf[m] = append(peersOf[m], p.String())
			}
			shortest(m, a.Context[strings.TrimPrefix(m, protocol.SealedPrefix)])
			state := unknown
			_, recent := n.peerMem.rank(p, m, now)
			switch {
			case n.closedTo(p, a, m):
				state = notFree
			case n.peerMem.failing(p, m, now):
				state = failing
			case recent:
				state = answered
			}
			if best, ok := seen[m]; !ok || state < best {
				seen[m] = state
			}
		}
	}
	names := make([]string, 0, len(nodes))
	for m := range nodes {
		// Announces are checked when they arrive; this keeps the list clean
		// whatever reached the table.
		if protocol.ValidModelName(strings.TrimPrefix(m, protocol.SealedPrefix)) {
			names = append(names, m)
		}
	}
	sort.Slice(names, func(i, j int) bool {
		if a, b := seen[names[i]], seen[names[j]]; a != b {
			return a < b
		}
		// Then the one with more servers, which is likelier to answer.
		if a, b := nodes[names[i]], nodes[names[j]]; a != b {
			return a > b
		}
		return names[i] < names[j]
	})
	data := []map[string]any{}
	for _, m := range names {
		_, canonical := models.Manifest[strings.TrimPrefix(m, protocol.SealedPrefix)]
		entry := map[string]any{"id": m, "object": "model", "owned_by": "bitllm", "nodes": nodes[m], "canonical": canonical, "privacy": privacyOf(m), "state": stateNames[seen[m]]}
		if withPeers {
			ps := peersOf[m]
			sort.Strings(ps)
			entry["peers"] = ps
		}
		if c := ctxLen[m]; c > 0 {
			entry["context_length"] = c
			entry["max_model_len"] = c // the name vLLM uses, which some clients read
		}
		data = append(data, entry)
	}
	out := map[string]any{"object": "list", "data": data}
	if withPeers {
		out["names"] = peerNames // peer id -> the name its operator chose (--name)
		out["terms"] = peerTerms // peer id -> what it gives for free, as it states
	}
	json.NewEncoder(w).Encode(out)
}

func (n *Node) complete(path string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n.gatewayLive.Add(1)
		defer n.gatewayLive.Add(-1)
		body, err := io.ReadAll(io.LimitReader(r.Body, maxGatewayBody+1))
		if err != nil {
			gatewayErr(w, path, 400, err.Error())
			return
		}
		if len(body) > maxGatewayBody {
			gatewayErr(w, path, 413, msgTooLarge)
			return
		}
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		if json.Unmarshal(body, &req) != nil {
			gatewayErr(w, path, 400, "bad json")
			return
		}
		if defuses(path) {
			body = defuseBody(body) // also here, for peers running an older version
			if len(body) > maxGatewayBody {
				gatewayErr(w, path, 413, msgTooLarge)
				return
			}
		}

		// X-Bitllm-Ask-Peer names the one server to ask, for a client that
		// tests servers one by one. Only that server is tried; no other
		// answers in its place, our own model server included.
		var pinned peer.ID
		if v := strings.TrimSpace(r.Header.Get(askPeerHeader)); v != "" {
			p, err := peer.Decode(v)
			if err != nil {
				gatewayErr(w, path, 400, askPeerHeader+": not a peer id")
				return
			}
			pinned = p
		}
		elsewhere := pinned != "" && pinned != n.host.ID()

		// Our own model: private and free, no network hop. While our server
		// is down the request stays here too, unless the operator chose to
		// let peers, who can read it, answer instead. A node that has not yet
		// reached its server cannot tell which names are its own, so until it
		// can, every request stays here.
		if !elsewhere && n.cfg.Upstream != "" && !n.upOK.Load() && !n.cfg.PeerFallback {
			if _, ours := n.upstreamModel(req.Model); ours || len(n.modelMap()) == 0 {
				gatewayErr(w, path, 503, fmt.Sprintf("your own model server is down, so this request for %q went nowhere; start it, or run bitllm with --peer-fallback to send such requests to peers (they can read them)", req.Model))
				return
			}
		}
		if !elsewhere && n.ownModel(req.Model) {
			n.localTake()
			defer n.localDone()
			resp, stream, err := n.callUpstream(r.Context(), path, body)
			if err != nil {
				pe := err.(*peerError)
				gatewayErr(w, path, pe.status, pe.msg)
				return
			}
			defer resp.Body.Close()
			head := &firstByte{w: w, stream: stream}
			err = pipeOwn(head, resp.Body)
			switch {
			case r.Context().Err() != nil || head.werr != nil: // the client left
			case err != nil && head.flusher == nil:
				gatewayErr(w, path, 502, "your own model server broke off before it answered")
			case err != nil:
				// Part of an answer went out as a 200. Only dropping the
				// connection tells the client that it did not end.
				log.Printf("own model server broke off mid-answer: %v", err)
				panic(http.ErrAbortHandler)
			}
			return
		}

		// A name that starts with tee/ asks for a model sealed to a TEE. Its
		// servers are a separate set from the plain servers of the same name:
		// the request goes to none of those, and never in the clear.
		offer, wireModel, tee := sealedModel(req.Model)
		only := func(c []peer.ID) []peer.ID {
			if pinned == "" {
				return c
			}
			if slices.Contains(c, pinned) {
				return []peer.ID{pinned}
			}
			return nil
		}
		cands := only(n.candidates(offer))
		if len(cands) == 0 && time.Since(n.started) < startupWindow {
			cands = await(r.Context(), startupWait, func() []peer.ID { return only(n.candidates(offer)) })
		}
		if len(cands) == 0 {
			// Gossip may not have reached us yet. Ask the DHT for providers
			// of this model, which is what a node that just started sees.
			n.findModelPeers(r.Context(), wireModel)
			cands = only(n.candidates(offer))
		}
		if len(cands) == 0 && pinned != "" {
			gatewayErr(w, path, 503, "peer "+pinned.String()+" does not serve "+req.Model+" now; see GET /v1/models?peers=1")
			return
		}
		if len(cands) == 0 {
			msg := "no peer serves model " + req.Model + "; see GET /v1/models" + n.instead(offer)
			if !tee && len(n.candidates(protocol.SealedPrefix+req.Model)) > 0 {
				msg = req.Model + " is served only sealed to a TEE: ask for " + protocol.SealedPrefix + req.Model
			}
			gatewayErr(w, path, 503, msg)
			return
		}
		var asMessages *messagesWriter
		wire := path                       // the route the serving peer is asked for
		var opened http.ResponseWriter = w // where an opened answer goes
		if tee {
			switch path {
			case "/chat/completions":
			case "/messages":
				// Only chat completions can be sealed, so an Anthropic
				// request crosses as one and its answer is turned back here.
				b, err := messagesToChat(body)
				if err != nil {
					gatewayErr(w, path, 400, err.Error())
					return
				}
				asMessages = &messagesWriter{ResponseWriter: w, stream: req.Stream, model: req.Model}
				body, wire, opened = b, "/chat/completions", asMessages
			default:
				gatewayErr(w, path, 400, req.Model+" is end-to-end encrypted, which covers chat (/v1/chat/completions and /v1/messages) only")
				return
			}
		}
		// Try the best few peers. A peer that has no free slot keeps the
		// request in its own queue for as long as we allow, so this loop only
		// spins when every peer refused at once.
		var last, denied error
		refused := map[peer.ID]bool{} // servers that serve only an allow list we are not on
		capped := map[peer.ID]bool{}  // sealed servers asked again within the token limit they named
		saidBusy := map[peer.ID]bool{}
		failed := map[peer.ID]bool{} // servers that failed this request, not asked again
		known := map[peer.ID]bool{}  // every server this request has had in its list
		for _, p := range cands {
			known[p] = true
		}
		// A request that names one server never waits for others.
		starting := pinned == "" && time.Since(n.started) < startupWindow
		var closedBy time.Time // when to stop waiting for a server that is not closed
		deadline := time.Now().Add(busyWait)
		for {
			waiting, tried := false, 0 // waiting: a server we asked is busy
			for i := 0; i < len(cands); i++ {
				p := cands[i]
				if tried == 3 {
					break
				}
				if refused[p] || failed[p] || r.Context().Err() != nil {
					continue
				}
				remaining := time.Until(deadline)
				if remaining <= 0 {
					break
				}
				wait := remaining
				if left := len(cands) - tried; left > 1 {
					wait = min(remaining, peerWait)
				}
				var out http.ResponseWriter = w
				send := body
				var sealed *openWriter
				var sealHdr map[string]string
				var sess *aci.Session
				if tee {
					// Seal to the TEE behind this server, which we check
					// ourselves: its announce is only a claim. Each try is
					// sealed anew, as a sealed request is good for one use.
					v, err := n.teeKeyOf(r.Context(), p, offer)
					if r.Context().Err() != nil {
						return
					}
					if err != nil {
						n.peerMem.failed(p, offer, time.Now())
						tried++
						failed[p] = true
						last = &peerError{status: 502, msg: teeErr(err)}
						if next := time.Now().Add(peerWait); next.After(deadline) {
							deadline = next
						}
						continue
					}
					var b []byte
					b, sess, err = sealRequest(v, wireModel, body, n.teeCap(p))
					if err != nil {
						w.Header().Del(teeHeader) // an earlier try may have set it
						gatewayErr(w, path, 400, "could not encrypt this request: "+err.Error())
						return
					}
					if len(b) > maxGatewayBody {
						w.Header().Del(teeHeader)
						gatewayErr(w, path, 413, msgTooLarge)
						return
					}
					sealed = &openWriter{ResponseWriter: opened, sess: sess, stream: req.Stream}
					send, sealHdr, out = b, sess.Headers(), sealed
					// Tell the caller what the request was sealed to: a TEE this
					// client checked itself, which is all "verified" says. Whether
					// the answer is proven to be that TEE's depends on the version
					// the header names: under e2ee=v2.1 it is, under e2ee=v2 it is
					// only private. The header also names the limits that
					// apply to this request (sealNote).
					w.Header().Set(teeHeader, teeSummary(v)+sealNote(sess, req.Stream))
				}
				started, err := n.inferSealed(r.Context(), p, wire, send, req.Stream, out, wait, sealHdr, offer)
				if sealed != nil && sealed.err != nil {
					// The answer did not open, or did not end the way the
					// TEE ends one (inferSealed ran that last check): it did
					// not come from the TEE we sealed the request to.
					log.Printf("peer %s: sealed answer: %v", p, sealed.err)
					n.peerMem.failed(p, offer, time.Now())
					if sealed.sent {
						// A stream's head is out, and maybe part of the
						// answer: only dropping the connection tells the
						// client. A buffered answer's head was held, so it
						// is refused properly below.
						panic(http.ErrAbortHandler)
					}
					w.Header().Del(teeHeader)
					gatewayErr(w, path, 502, "the answer failed its end-to-end check: "+sealed.err.Error())
					return
				}
				if asMessages != nil && asMessages.bad != nil {
					// The answer opened, but it is no chat completion we can
					// hand on as a message. Its head is out already, so only
					// dropping the connection tells the client.
					log.Printf("peer %s: sealed answer: %v", p, asMessages.bad)
					n.peerMem.failed(p, offer, time.Now())
					if started {
						panic(http.ErrAbortHandler)
					}
					w.Header().Del(teeHeader)
					gatewayErr(w, path, 502, "the answer was not a chat completion: "+asMessages.bad.Error())
					return
				}
				if err == nil {
					if asMessages != nil {
						asMessages.end()
					}
					n.peerMem.answered(p, offer, time.Now())
					if n.audits != nil && !tee {
						n.audits.observe(p, req.Model, body)
					}
					return
				}
				// A local client that hangs up (the user stopped the answer, or
				// the agent closed the request) resets our stream; that is not
				// the peer's failure.
				if r.Context().Err() != nil || errors.Is(err, errLocalGone) {
					return
				}
				if started {
					// Part of an answer went out as a 200. Only dropping the
					// connection tells the client that it did not end.
					log.Printf("peer %s broke mid-response: %s", p, cleanPeerText(err.Error(), maxPeerText))
					n.peerMem.failed(p, offer, time.Now())
					panic(http.ErrAbortHandler)
				}
				var pe *peerError
				if sess != nil && sess.Version() == "2.1" && errors.As(err, &pe) {
					if pe.maxTokens > 0 && !capped[p] {
						// The server cannot lower max_tokens in a sealed body.
						// It named its limit: seal the request again within
						// it, and ask this server once more.
						capped[p] = true
						n.setTEECap(p, pe.maxTokens)
						log.Printf("peer %s gives at most %d new tokens per sealed request: asking within that", p, pe.maxTokens)
						i--
						continue
					}
					if pe.status == 403 && strings.Contains(pe.msg, "takes only chat requests sealed to its TEE") {
						// Its bitllm predates E2EE v2.1 and dropped the request
						// key. Say that, and never send the request as v2.
						err = &peerError{status: 502, msg: msgOldServer}
					}
				}
				if errors.As(err, &pe) && notAllowed(pe.status, pe.msg) {
					// Skip it, here and in the retries; another server may answer.
					refused[p], denied = true, err
					n.peerMem.failed(p, offer, time.Now())
					continue
				}
				tried++
				if !errors.As(err, &pe) || !isBusy(pe.status, pe.msg) {
					log.Printf("peer %s: %s", p, cleanPeerText(err.Error(), maxPeerText))
					if pe != nil && (pe.status == 400 || pe.status == 413 || pe.status == 422) {
						n.peerMem.refusedRequest(p, offer, time.Now())
					} else {
						n.peerMem.failed(p, offer, time.Now())
					}
					failed[p] = true
					// The time spent on a failure is no reason to skip the next
					// peer: this round is bounded by its three tries.
					if next := time.Now().Add(peerWait); next.After(deadline) {
						deadline = next
					}
				} else {
					saidBusy[p], waiting = true, true
				}
				last = err
			}
			if tried == 0 || !waiting || time.Now().After(deadline) || r.Context().Err() != nil {
				// A node that just started may know only the first server it
				// heard of, and that one may be out of reach. Others can
				// announce while we wait on it: ask those before giving up.
				if (tried > 0 && !waiting || tried == 0 && denied != nil) && time.Now().Before(deadline) && r.Context().Err() == nil {
					if c := heardSince(only(n.candidates(offer)), known); len(c) > 0 {
						cands = c
						continue
					}
				}
				// Only closed servers so far, on a node that has been up for
				// seconds: the open ones may not have announced yet.
				if tried == 0 && denied != nil && starting {
					if closedBy.IsZero() {
						closedBy = time.Now().Add(closedWait)
					}
					c := await(r.Context(), time.Until(closedBy), func() []peer.ID { return heardSince(only(n.candidates(offer)), known) })
					if len(c) > 0 {
						cands = c
						continue
					}
				}
				break
			}
			// A server we asked is busy, though another may have failed: the
			// busy one may answer before the deadline (#74). Wait a little,
			// then look at the freshest announces rather than the same stale
			// list. A server that failed is not asked again.
			time.Sleep(busyBackoff)
			if c := only(n.candidates(offer)); len(c) > 0 {
				cands = c
			}
			for _, p := range cands {
				known[p] = true
			}
			cands = askedLast(cands, saidBusy)
		}
		w.Header().Del(teeHeader) // nothing was answered, so nothing was sealed to it
		if last == nil {
			last = denied // every server for this model serves only its own allow list
		}
		if last == nil {
			last = errors.New("no peer answered before the wait ran out")
		}
		var pe *peerError
		if errors.As(last, &pe) {
			if rest, ok := strings.CutPrefix(pe.msg, msgPoolSpent); ok && n.allClosed(offer) {
				// A seller on a version before v0.8.26 blames today's quota,
				// which would send the user back tomorrow for nothing.
				pe = &peerError{status: 403, msg: msgNoFree + msgClosed + rest}
			}
			msg := "all peers refused: " + refusalText(pe)
			// A refusal of the request itself is the same everywhere; any other
			// one leaves the user looking for a model that does answer.
			if st := peerStatus(pe.status); st == 403 || st == 429 || st >= 500 {
				msg += n.instead(offer)
			}
			gatewayErr(w, path, peerStatus(pe.status), msg)
		} else if errors.Is(last, errDial) {
			// The log has every address that was tried. The person or agent
			// reading this needs to know what to do.
			next := "; it is online but cannot be reached from here right now, so wait a minute or use another model"
			if n.allClosed(offer) {
				next = "; also, " + msgClosed
			}
			gatewayErr(w, path, 502, "all peers failed: failed to dial any server for "+req.Model+next+n.instead(offer))
		} else {
			gatewayErr(w, path, 502, "all peers failed: "+cleanPeerText(last.Error(), maxPeerText)+n.instead(offer))
		}
	}
}

// msgClosed says what a server that states no free terms means for the user.
const (
	msgNoFree = "not allowed: "
	msgClosed = "this model's servers say that they answer only nodes that pay or that their owner listed. If this node is neither, use another model, or see if " + protocol.PoolURL + " sells this one"
)

// allClosed reports whether every server of model is closed to us, by closedTo.
func (n *Node) allClosed(model string) bool {
	found := false
	for p, a := range n.alive() {
		if !slices.Contains(a.Models, model) {
			continue
		}
		if !n.closedTo(p, a, model) {
			return false
		}
		found = true
	}
	return found
}

// refusalText is a peer's refusal as the local client reads it. A host whose own
// model server fails passes that server's JSON on: only its message is of use.
func refusalText(pe *peerError) string {
	var v struct{ Error struct{ Message string } }
	if peerStatus(pe.status) >= 500 && json.Unmarshal([]byte(pe.msg), &v) == nil && v.Error.Message != "" {
		return "the model server behind this host says: " + cleanPeerText(v.Error.Message, maxPeerText)
	}
	return strings.TrimRight(cleanPeerText(pe.msg, maxPeerText), ". ")
}

// instead ends an error about model with what to use in its place: up to three
// models that answered this node within the last hour, the ones with the most
// similar names first, or how to find one. In place of a sealed model it names
// only sealed ones: whoever follows it must not end up sending in the clear.
func (n *Node) instead(model string) string {
	now := time.Now()
	sealed := strings.HasPrefix(model, protocol.SealedPrefix)
	var names []string
	for p, a := range n.alive() {
		for _, m := range a.Models {
			if m == model || slices.Contains(names, m) || !protocol.ValidModelName(m) ||
				sealed && !strings.HasPrefix(m, protocol.SealedPrefix) {
				continue
			}
			if cooling, recent := n.peerMem.rank(p, m, now); recent && !cooling {
				names = append(names, m)
			}
		}
	}
	if len(names) == 0 {
		if sealed {
			return ". Another tee/ model may answer: bitllm models --test shows which. Names without tee/ are not encrypted"
		}
		return ". To see which models answer now, run: bitllm models --test (or read https://bitllm.org/models.txt)"
	}
	parts := func(s string) []string {
		return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return strings.ContainsRune("/-_:.", r) })
	}
	want := parts(model)
	alike := func(s string) (shared int) {
		has := parts(s)
		for i, w := range want {
			if slices.Contains(has, w) && !slices.Contains(want[:i], w) {
				shared++
			}
		}
		return shared
	}
	sort.Slice(names, func(i, j int) bool {
		if a, b := alike(names[i]), alike(names[j]); a != b {
			return a > b
		}
		return names[i] < names[j]
	})
	return ". These answered recently: " + strings.Join(names[:min(len(names), 3)], ", ")
}

// heardSince returns the servers in cands that are not in known, in order, and
// adds them to known.
func heardSince(cands []peer.ID, known map[peer.ID]bool) []peer.ID {
	var out []peer.ID
	for _, p := range cands {
		if !known[p] {
			known[p] = true
			out = append(out, p)
		}
	}
	return out
}

// askedLast moves the peers that refused this request behind the ones not asked
// yet, keeping each group's order. Each round tries only a few peers, so without
// this the same few could refuse every round and hide the rest.
func askedLast(cands []peer.ID, asked map[peer.ID]bool) []peer.ID {
	out := make([]peer.ID, 0, len(cands))
	for _, p := range cands {
		if !asked[p] {
			out = append(out, p)
		}
	}
	for _, p := range cands {
		if asked[p] {
			out = append(out, p)
		}
	}
	return out
}

// await asks find again and again, until it returns a server, wait runs out
// or the request goes away.
func await(ctx context.Context, wait time.Duration, find func() []peer.ID) []peer.ID {
	limit := time.NewTimer(wait)
	defer limit.Stop()
	poll := time.NewTicker(startupPoll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-limit.C:
			return nil
		case <-poll.C:
			if c := find(); len(c) > 0 {
				return c
			}
		}
	}
}

func (n *Node) status(w http.ResponseWriter, r *http.Request) {
	serving := n.modelNames()
	conns := []map[string]any{}
	for _, c := range n.host.Network().Conns() {
		conns = append(conns, map[string]any{
			"peer":    c.RemotePeer().String(),
			"addr":    c.RemoteMultiaddr().String(),
			"dir":     c.Stat().Direction.String(),
			"relayed": strings.Contains(c.RemoteMultiaddr().String(), "/p2p-circuit"),
		})
	}
	out := map[string]any{
		"version":     Version,
		"id":          n.host.ID().String(),
		"addrs":       n.Addrs(),
		"conns":       conns,
		"serving":     serving,
		"upstream_up": n.cfg.Upstream != "" && n.upOK.Load(),
		"sharing":     n.cfg.Upstream != "" && !n.share.isOff(), // GET /share has the session's count
		"inflight":    n.inflight.Load(),
		"queued":      n.queueDepth(),
		"refusals":    n.refused.snapshot(),
		"uptime":      int64(time.Since(n.started).Seconds()),
		"ledger":      n.ledger.Snapshot(),
		// true: this node holds only recent receipts, so GET /credits is low
		"credits_partial": n.syncCursors.partial(),
	}
	if n.cfg.UpdateStatus != nil {
		out["update"] = n.cfg.UpdateStatus()
	}
	if n.limits != nil {
		out["limits"] = n.limits
	}
	if tee := n.teeStatus(); len(tee) > 0 {
		out["tee"] = tee
	}
	if e := n.announceErr.Load(); e != nil && *e != "" {
		out["announce_error"] = *e
	}
	if w := n.ReachWarning(); w != "" {
		out["reach_warning"] = w
	}
	json.NewEncoder(w).Encode(out)
}

func (n *Node) account(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"node": n.host.ID().String(), "claim": nil}
	if c, ok := n.claims.Get(n.host.ID().String()); ok {
		out["claim"] = c
		out["owner"] = account.ChecksumAddress(c.Owner)
	}
	json.NewEncoder(w).Encode(out)
}

// accountMessage returns the text a wallet must sign to claim this node.
func (n *Node) accountMessage(w http.ResponseWriter, r *http.Request) {
	var req struct{ Owner, Name string }
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
	c, err := account.NewClaim(n.host.ID(), req.Owner, req.Name)
	if err != nil {
		jsonErr(w, 400, err.Error())
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"message": c.Message(), "time": c.Time})
}

func (n *Node) accountLink(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Owner, Name string
		Time        int64
		OwnerSig    string `json:"owner_sig"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req)
	if err := account.SignatureShapeError(req.OwnerSig); err != nil {
		jsonErr(w, 400, err.Error())
		return
	}
	c, err := n.Link(req.Owner, req.Name, req.Time, req.OwnerSig)
	if err != nil {
		jsonErr(w, 400, err.Error())
		return
	}
	json.NewEncoder(w).Encode(map[string]any{"claim": c, "owner": account.ChecksumAddress(c.Owner)})
}
