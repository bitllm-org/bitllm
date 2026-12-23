// Package protocol is the wire contract every node shares: protocol ids,
// gossip topics, the announce message, and the bounds a stranger's message
// must pass before it is stored.
//
// Changing a name or a signed field here splits the network. Add a new
// version and keep accepting the old one for a release.
package protocol

import (
	"strings"

	"github.com/bitllm-org/bitllm/internal/models"
	"github.com/libp2p/go-libp2p/core/peer"
)

// Protocol ids and gossip topics.
const (
	Rendezvous    = "bitllm/v1"
	AnnounceTopic = "bitllm/announce/1"
	// HelloProto answers with a node's current announce. It is how a node
	// that found a provider in the DHT learns its models at once, instead of
	// waiting for the next gossip round (up to an announce period).
	HelloProto = "/bitllm/hello/1.0.0"

	InferProto  = "/bitllm/infer/1.0.0"
	InferProto2 = "/bitllm/infer/1.1.0"

	// ACIProto fetches a TEE attestation report through a server whose model
	// runs behind Attested Confidential Inference (--e2ee-only), so a client can
	// seal its prompt to that TEE before sending it through the server.
	ACIProto = "/bitllm/aci/1.0.0"

	ClaimTopic   = "bitllm/claims/1"
	MembersTopic = "bitllm/invites/1"
	ReceiptTopic = "bitllm/receipts/1"
	ReceiptProto = "/bitllm/receipt/1.0.0"
	SyncProto    = "/bitllm/receipts-sync/1.0.0"
	SyncProto2   = "/bitllm/sync/2.0.0" // from a cursor; a node asks for it first and falls back to SyncProto
)

// Gossip bounds. Peer ids cost nothing, so these do not stop a determined
// attacker alone; they keep gossip state from growing without limit.
const (
	MaxPeers          = 4096 // announcing peers we remember
	MaxAnnounceModels = 16
	MaxModelName      = 128
	MaxAnnounceSlots  = 256
	MaxLocJSON        = 16 // longest "loc" we accept from a peer (later versions may send other forms)
	MaxNodeName       = 32 // longest --name
	MaxNameJSON       = 64 // longest "name" we accept from a peer (later versions may allow more)
	MaxQueueDepth     = 64 // waiters one server holds; see the queue package
)

// Announce is what a serving node gossips about itself.
type Announce struct {
	Version string   `json:"v,omitempty"` // program version, so a future release can tell old nodes apart
	Models  []string `json:"models"`
	Free    int      `json:"free"`
	Max     int      `json:"max"`
	// Added in v0.2 (older nodes ignore them):
	Audit   []string          `json:"audit,omitempty"`   // models our server can score (prompt logprobs): we can be an auditor
	Weights map[string]string `json:"weights,omitempty"` // model -> hash of the weight files, as the operator states it
	// Added in v0.2.1:
	Loc string `json:"loc,omitempty"` // geohash cell (~156 km) for the node map, only if the operator set --location
	// Added in v0.3:
	Q int `json:"q,omitempty"` // requests waiting for a slot right now
	// Added in v0.4.5:
	Relay bool `json:"relay,omitempty"` // publicly reachable and running the relay service; a relay may announce no models (from v0.5.0)
	// Added in v0.7:
	Sealed []string `json:"sealed,omitempty"` // models this node serves only sealed to a TEE (--e2ee-only). It is a claim: a client checks the TEE's attestation itself before it seals anything
	// Added in v0.8.16:
	Context map[string]int `json:"ctx,omitempty"` // model -> context length in tokens, as the model server states it
	// Added in v0.8.19:
	Name string `json:"name,omitempty"` // what the operator calls the node (--name). Anyone can choose any name: show it, never trust it. Read it through NodeName
	// Added in v0.8.21:
	Terms *Terms `json:"terms,omitempty"` // what the server gives for free, as its operator set it. A claim: read it through FreeTerms
}

// Terms is what a server gives nodes that did not pay, as set by its operator.
// Credits are what receipts count: one per answer token, a quarter per prompt
// token. Nothing enforces that a server keeps to what it states.
type Terms struct {
	Allow     bool  `json:"allow,omitempty"`     // serves only the nodes on its allow list
	Open      bool  `json:"open,omitempty"`      // serves any node like a member (--open), not only when idle
	Daily     int64 `json:"daily,omitempty"`     // credits one node may use per UTC day (--free-daily); 0 = no limit
	New       int64 `json:"new,omitempty"`       // credits per day for a node first seen here less than a day ago (--new-daily)
	Probation int64 `json:"probation,omitempty"` // seconds a new node is served on spare slots only (--probation)
	Spare     bool  `json:"spare,omitempty"`     // past its quota, a node is still served on idle slots (--spare-over-quota)
}

// FreeTerms returns the terms a node states, with numbers that make no sense
// dropped, and false when it states none.
func (a Announce) FreeTerms() (Terms, bool) {
	if a.Terms == nil {
		return Terms{}, false
	}
	t := *a.Terms
	t.Daily, t.New, t.Probation = max(t.Daily, 0), max(t.New, 0), max(t.Probation, 0)
	return t, true
}

// MinFree is the smallest daily allowance, in credits, that counts as free
// tokens. A server that only sells states one credit a day, which is spent with
// the first answer.
const MinFree = 10

// NoFree reports whether t has nothing for a node its owner does not know: the
// server answers only the nodes on its list, or its daily allowance is a token
// one, also for a node it has known for a day, and it does not serve past it.
// It is still a claim, and a node on the list, or one that pays, is answered
// all the same: use it to order and to explain, never to skip a server.
func (t Terms) NoFree() bool {
	return t.Allow || !t.Spare && t.Daily > 0 && t.Daily < MinFree && t.New < MinFree
}

// PoolNode is the node of the pool at PoolURL, which sells tokens of servers
// that let it in with --paid-peer or --allow.
const (
	PoolNode = "12D3KooWBoKcjeyjNauJu3e35g88n5puGYBjnUkn6mRvYktWpy76"
	PoolURL  = "https://api.bitllm.org"
)

// MaxContext is the longest context an announce may state, in tokens.
const MaxContext = 1 << 30

// SealedPrefix names, on a node's own gateway, a model that peers serve only
// sealed to a TEE: a client asks for tee/<model>, and its gateway then sends
// the request to no server it has not verified, and never in the clear. The
// prefix is local to each node. On the wire a model keeps its plain name and
// the announce lists it in Sealed, so no model may be announced under it.
const SealedPrefix = "tee/"

// ReservedName reports whether a model name starts with SealedPrefix in any
// letter case. No node may announce such a name.
func ReservedName(s string) bool {
	return len(s) >= len(SealedPrefix) && strings.EqualFold(s[:len(SealedPrefix)], SealedPrefix)
}

// modelNameMarks are the characters a model name may use besides letters and
// digits. They cover Hugging Face ids (org/Name-1.5), Ollama tags (name:8b) and
// the canonical names in models.json.
const modelNameMarks = "._:/@+=-"

// ValidModelName reports whether s may name a model on the network: 1 to
// MaxModelName characters from the allow-list, not starting with a dash.
func ValidModelName(s string) bool {
	if s == "" || len(s) > MaxModelName || s[0] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9') ||
			strings.IndexByte(modelNameMarks, c) >= 0 {
			continue
		}
		return false
	}
	return true
}

// ValidNodeName reports whether s may name a node: 2 to MaxNodeName ASCII
// letters, digits, spaces and "._-", with a letter or digit at both ends. Plain
// ASCII, so that no name can be drawn to look like another or break a page.
func ValidNodeName(s string) bool {
	if len(s) < 2 || len(s) > MaxNodeName {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9'):
		case strings.IndexByte(" ._-", c) >= 0 && i > 0 && i < len(s)-1:
		default:
			return false
		}
	}
	return true
}

// NodeName is the name a announces, or "" when it has none or one this version
// does not accept. Such an announce is still good: only the name is left out.
func (a *Announce) NodeName() string {
	if !ValidNodeName(a.Name) {
		return ""
	}
	return a.Name
}

// ValidAnnounce reports whether a is a well formed announce we would store.
// Audit and sealed entries and weights keys must be announced models, so they
// pass the same name check. An announce with no models is valid only from a relay.
func ValidAnnounce(a *Announce) bool {
	if (len(a.Models) == 0 && !a.Relay) || len(a.Models) > MaxAnnounceModels ||
		a.Free < 0 || a.Max < 1 || a.Free > a.Max || a.Max > MaxAnnounceSlots || len(a.Version) > 64 ||
		len(a.Loc) > MaxLocJSON || len(a.Name) > MaxNameJSON || a.Q < 0 || a.Q > MaxQueueDepth*64 {
		return false
	}
	served := map[string]bool{}
	for _, m := range a.Models {
		if !ValidModelName(m) || ReservedName(m) {
			return false
		}
		served[m] = true
	}
	if len(a.Audit) > len(a.Models) || len(a.Weights) > len(a.Models) || len(a.Sealed) > len(a.Models) {
		return false
	}
	for _, m := range a.Sealed {
		if !served[m] {
			return false
		}
	}
	for _, m := range a.Audit {
		if !served[m] {
			return false
		}
	}
	for m, h := range a.Weights {
		if !served[m] || !models.ValidHash(h) {
			return false
		}
	}
	for m, c := range a.Context {
		if !served[m] || c < 1 || c > MaxContext {
			return false
		}
	}
	return true
}

// VerifySig checks a libp2p signature by the peer named id.
func VerifySig(id string, data, sig []byte) bool {
	p, err := peer.Decode(id)
	if err != nil {
		return false
	}
	pk, err := p.ExtractPublicKey()
	if err != nil {
		return false
	}
	ok, err := pk.Verify(data, sig)
	return err == nil && ok
}
