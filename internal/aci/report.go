package aci

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/go-tdx-guest/abi"
	pb "github.com/google/go-tdx-guest/proto/tdx"
	"github.com/google/go-tdx-guest/verify"
	"strings"
)

// MaxReport bounds an attestation report. A live one is about 60 KB.
const MaxReport = 512 << 10

// Report is the part of an ACI attestation report (spec/aci.md §4.1) that the
// checks below read.
type Report struct {
	APIVersion           string `json:"api_version"`
	WorkloadKeysetDigest string `json:"workload_keyset_digest"`
	Attestation          struct {
		TeeType        string          `json:"tee_type"`
		WorkloadKeyset json.RawMessage `json:"workload_keyset"`
		ReportData     string          `json:"report_data"`
		Source         struct {
			RepoURL    string `json:"repo_url"`
			RepoCommit string `json:"repo_commit"`
		} `json:"source_provenance"`
		Evidence struct {
			Quote      string `json:"quote"`
			EventLog   string `json:"event_log"`
			AppCompose string `json:"app_compose"`
		} `json:"evidence"`
	} `json:"attestation"`
	Capabilities struct {
		E2EEVersions []string `json:"supported_e2ee_versions"`
	} `json:"service_capabilities"`
}

type keyset struct {
	NotAfter int64 `json:"not_after"`
	E2EE     []struct {
		KeyID     string `json:"key_id"`
		Algo      string `json:"algo"`
		PublicKey string `json:"public_key"`
	} `json:"e2ee_public_keys"`
}

// Verified is what a report proved: the TEE that holds Key, until NotAfter.
type Verified struct {
	Digest   string    // workload keyset digest
	NotAfter time.Time // keyset expiry
	Key      []byte    // X25519 E2EE v2 public key of the workload, if it lists one
	// KeyV21 is the workload's E2EE v2.1 key, nil when its keyset lists none.
	// The keyset is what the quote covers, so nobody on the way can take this
	// key out of a report: when it is there, every request is sealed with
	// v2.1 and none ever falls back to v2 (spec/e2ee-v2.md §10.1).
	KeyV21      []byte
	ComposeHash string // measured sha256 of the app compose
	RepoCommit  string // source commit the service names
	Trust       string // TrustReviewed or TrustOnchain
	App         string // for TrustOnchain, the app whose contract lists the build
	TCB         string // TCBUpToDate or TCBUnchecked once CheckTCB ran, else empty
}

// E2EE names the encryption a request to this workload gets: "v2.1" or "v2".
func (v *Verified) E2EE() string {
	if v.KeyV21 != nil {
		return "v2.1"
	}
	return "v2"
}

// Measurements are one accepted TEE build: the dstack OS image (MRTD, RTMR1,
// RTMR2) and the application compose measured into RTMR3. RTMR0 carries the
// VM's CPU and memory layout, which differ between replicas, so it is not
// pinned.
//
// AppID and KeyProvider are the dstack app and the KMS the TEE got its keys
// from, both measured into RTMR3. They say whose deployment
// a build is. A --tee-policy file may leave them out;
// they are then not checked.
type Measurements struct {
	Name        string `json:"name,omitempty"` // for error messages
	MRTD        string `json:"mrtd"`
	RTMR1       string `json:"rtmr1"`
	RTMR2       string `json:"rtmr2"`
	ComposeHash string `json:"compose_hash"`
	AppID       string `json:"app_id,omitempty"`       // hex
	KeyProvider string `json:"key_provider,omitempty"` // the event payload as is, e.g. {"name":"kms","id":"…"}
}

// Policy lists the builds a client accepts: the reviewed builds in Accept,
// and, unless ReviewedOnly, any build of one of Apps whose app contract lists
// it, read through Chain. Empty accepts nothing.
type Policy struct {
	Accept       []Measurements `json:"accept"`
	Apps         []App          `json:"-"`
	Chain        Allowlist      `json:"-"` // nil: builds of Apps are refused
	ReviewedOnly bool           `json:"-"`
}

// A policy file is small: these bound what ParsePolicy reads.
const (
	maxPolicyBuilds = 256
	MaxPolicyBytes  = 1 << 20
)

// ParsePolicy reads a policy file: {"accept": [{"name", "mrtd", "rtmr1",
// "rtmr2", "compose_hash", "app_id", "key_provider"}, ...]}, the measurements in hex as Verify reports
// them for a build it does not know. The file decides what a client seals
// prompts to, and a person reads it to decide whether to use it, so it has one
// reading only: member names are exact, none comes twice, none is unknown,
// every value is there at its full length (app_id and key_provider may be left
// out), and nothing follows the policy.
func ParsePolicy(b []byte) (Policy, error) {
	if len(b) > MaxPolicyBytes {
		return Policy{}, fmt.Errorf("aci: bad policy: over %d bytes", MaxPolicyBytes)
	}
	var p Policy
	d := json.NewDecoder(bytes.NewReader(b))
	err := strictObject(d, func(key string) error {
		if key != "accept" {
			return fmt.Errorf("unknown member %q", key)
		}
		if t, err := d.Token(); err != nil || t != json.Delim('[') {
			return errors.New("accept must be a list")
		}
		for d.More() {
			if len(p.Accept) == maxPolicyBuilds {
				return fmt.Errorf("more than %d builds", maxPolicyBuilds)
			}
			var m Measurements
			n := len(p.Accept) + 1
			if err := strictObject(d, func(key string) error {
				var into *string
				switch key {
				case "name":
					into = &m.Name
				case "mrtd":
					into = &m.MRTD
				case "rtmr1":
					into = &m.RTMR1
				case "rtmr2":
					into = &m.RTMR2
				case "compose_hash":
					into = &m.ComposeHash
				case "app_id":
					into = &m.AppID
				case "key_provider":
					into = &m.KeyProvider
				default:
					return fmt.Errorf("build %d: unknown member %q", n, key)
				}
				t, err := d.Token()
				v, ok := t.(string)
				if err != nil || !ok {
					return fmt.Errorf("build %d: %s must be a string", n, key)
				}
				if v == "" && (key == "app_id" || key == "key_provider") {
					return fmt.Errorf("build %d: %s is empty; leave it out to accept any", n, key)
				}
				*into = v
				return nil
			}); err != nil {
				return err
			}
			for _, f := range []struct {
				name  string
				v     *string
				bytes int
			}{{"mrtd", &m.MRTD, 48}, {"rtmr1", &m.RTMR1, 48}, {"rtmr2", &m.RTMR2, 48}, {"compose_hash", &m.ComposeHash, 32}} {
				*f.v = strings.ToLower(trim0x(*f.v))
				if raw, err := hex.DecodeString(*f.v); err != nil || len(raw) != f.bytes {
					return fmt.Errorf("build %d: %s must be %d bytes in hex", n, f.name, f.bytes)
				}
			}
			if m.AppID != "" {
				m.AppID = strings.ToLower(trim0x(m.AppID))
				if raw, err := hex.DecodeString(m.AppID); err != nil || len(raw) != 20 {
					return fmt.Errorf("build %d: app_id must be 20 bytes in hex", n)
				}
			}
			if len(m.Name) > 200 {
				return fmt.Errorf("build %d: name is too long", n)
			}
			p.Accept = append(p.Accept, m)
		}
		_, err := d.Token() // the closing bracket
		return err
	})
	if err == nil {
		if _, more := d.Token(); more != io.EOF {
			err = errors.New("text after the policy")
		}
	}
	if err == nil && len(p.Accept) == 0 {
		err = errors.New("it lists no build")
	}
	if err != nil {
		return Policy{}, fmt.Errorf("aci: bad policy: %w", err)
	}
	return p, nil
}

// strictObject reads one JSON object from d, calling member for each name. The
// callback reads the value. A name that comes twice is an error: decoders
// differ on which one wins.
func strictObject(d *json.Decoder, member func(key string) error) error {
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return errors.New("want an object")
	}
	seen := map[string]bool{}
	for d.More() {
		t, err := d.Token()
		key, ok := t.(string)
		if err != nil || !ok {
			return errors.New("want a member name")
		}
		if seen[key] {
			return fmt.Errorf("member %q comes twice", key)
		}
		seen[key] = true
		if err := member(key); err != nil {
			return err
		}
	}
	_, err := d.Token() // the closing brace
	return err
}

// With returns p with the builds and apps of more added. It keeps p's Chain
// unless p has none, and is ReviewedOnly when either is.
func (p Policy) With(more Policy) Policy {
	out := Policy{
		Accept:       append(append([]Measurements{}, p.Accept...), more.Accept...),
		Apps:         append(append([]App{}, p.Apps...), more.Apps...),
		Chain:        p.Chain,
		ReviewedOnly: p.ReviewedOnly || more.ReviewedOnly,
	}
	if out.Chain == nil {
		out.Chain = more.Chain
	}
	return out
}

// chainTimeout bounds the on-chain allowlist read inside Verify.
const chainTimeout = 15 * time.Second

// Verify checks a report fetched with nonce against the TEE vendor root, the
// event log, the policy, and the keyset binding (spec/aci.md §9.1, checks 1-4
// and 6; key custody is not checked), and that the TD is not debuggable. It
// returns the X25519 E2EE key to seal requests to.
func Verify(raw []byte, nonce string, now time.Time, pol Policy) (*Verified, error) {
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("aci: bad report: %w", err)
	}
	if r.APIVersion != "aci/1" {
		return nil, fmt.Errorf("aci: api_version %q, want aci/1", r.APIVersion)
	}
	if r.Attestation.TeeType != "tdx" {
		return nil, fmt.Errorf("aci: tee_type %q, want tdx", r.Attestation.TeeType)
	}

	// Binding and freshness: the keyset hashes to the digest, and the digest
	// with our nonce hashes to the report data.
	d := json.NewDecoder(bytes.NewReader(r.Attestation.WorkloadKeyset))
	d.UseNumber()
	var ksAny any
	if err := d.Decode(&ksAny); err != nil {
		return nil, fmt.Errorf("aci: bad keyset: %w", err)
	}
	jcs, err := canonical(ksAny)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(jcs)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	if digest != r.WorkloadKeysetDigest {
		return nil, errors.New("aci: keyset does not match its digest")
	}
	statement := `{"keyset_digest":"` + digest + `","nonce":"` + nonce + `","purpose":"aci.report_data.v1"}`
	rd := sha256.Sum256([]byte(statement))
	if hex.EncodeToString(rd[:]) != r.Attestation.ReportData {
		return nil, errors.New("aci: report data does not bind this keyset and nonce")
	}

	// Hardware: the quote verifies to Intel's root and carries that report data.
	qb, err := hex.DecodeString(r.Attestation.Evidence.Quote)
	if err != nil {
		return nil, errors.New("aci: quote is not hex")
	}
	qa, err := abi.QuoteToProto(qb)
	if err != nil {
		return nil, fmt.Errorf("aci: bad quote: %w", err)
	}
	q, ok := qa.(*pb.QuoteV4)
	if !ok {
		return nil, fmt.Errorf("aci: quote type %T, want TDX v4", qa)
	}
	opts := verify.DefaultOptions()
	opts.Now = now
	if err := verifyQuote(q, opts); err != nil {
		return nil, fmt.Errorf("aci: quote does not verify: %w", err)
	}
	if err := checkQE(q); err != nil {
		return nil, err
	}
	body := q.GetTdQuoteBody()
	want := make([]byte, 64)
	copy(want, rd[:])
	if !bytes.Equal(body.GetReportData(), want) {
		return nil, errors.New("aci: quote does not carry the report data")
	}
	if err := checkTDAttributes(body.GetTdAttributes()); err != nil {
		return nil, err
	}

	// Measured workload: replay the event log into RTMR3 and read the
	// compose hash it recorded.
	rtmrs := body.GetRtmrs()
	if len(rtmrs) != 4 {
		return nil, errors.New("aci: quote has no RTMRs")
	}
	ev, err := replayRTMR3(r.Attestation.Evidence.EventLog, rtmrs[3])
	if err != nil {
		return nil, err
	}
	compose := ev.compose
	cs := sha256.Sum256([]byte(r.Attestation.Evidence.AppCompose))
	if hex.EncodeToString(cs[:]) != compose {
		return nil, errors.New("aci: app compose does not match its measured hash")
	}
	got := Measurements{
		MRTD:        hex.EncodeToString(body.GetMrTd()),
		RTMR1:       hex.EncodeToString(rtmrs[1]),
		RTMR2:       hex.EncodeToString(rtmrs[2]),
		ComposeHash: compose,
		AppID:       ev.appID,
		KeyProvider: ev.keyProvider,
	}
	trust, app := TrustReviewed, ""
	if !pol.accepts(got) {
		// The whole entry, so someone who has read that build's compose and
		// decided to trust it can put it in a --tee-policy file as it is.
		entry, _ := json.Marshal(got)
		a := matchApp(pol.Apps, got, ev)
		if a == nil || pol.ReviewedOnly {
			return nil, fmt.Errorf("aci: TEE build not on the accepted list; update bitllm, or accept it yourself with --tee-policy: %s", entry)
		}
		if pol.Chain == nil {
			return nil, fmt.Errorf("aci: TEE build of %s not reviewed and no chain to check it against: %s", a.Name, entry)
		}
		ctx, cancel := context.WithTimeout(context.Background(), chainTimeout)
		listed, err := pol.Chain.ComposeAllowed(ctx, a.AppID, compose)
		cancel()
		if err != nil {
			return nil, err
		}
		if !listed {
			return nil, fmt.Errorf("aci: TEE build is not on %s's on-chain allowlist (app 0x%s): %s", a.Name, a.AppID, entry)
		}
		trust, app = TrustOnchain, a.Name
	}

	// Expiry and the E2EE key.
	var ks keyset
	if err := json.Unmarshal(r.Attestation.WorkloadKeyset, &ks); err != nil {
		return nil, fmt.Errorf("aci: bad keyset: %w", err)
	}
	notAfter := time.Unix(ks.NotAfter, 0)
	if !now.Before(notAfter) {
		return nil, errors.New("aci: keyset expired")
	}
	if notAfter.After(now.Add(400 * 24 * time.Hour)) {
		return nil, errors.New("aci: keyset expiry implausibly far")
	}
	out := &Verified{Digest: digest, NotAfter: notAfter, ComposeHash: compose, RepoCommit: r.Attestation.Source.RepoCommit, Trust: trust, App: app}
	for _, k := range ks.E2EE {
		into := &out.Key
		switch k.Algo {
		case AlgoX25519:
		case AlgoX25519V21:
			into = &out.KeyV21
		default:
			continue
		}
		if *into != nil {
			continue // the first key of a suite is the one used
		}
		key, err := hex.DecodeString(trim0x(k.PublicKey))
		if err != nil || len(key) != 32 {
			return nil, errors.New("aci: bad X25519 key in keyset")
		}
		*into = key
	}
	if out.KeyV21 != nil {
		// The keyset says the workload takes E2EE v2.1, and the quote covers
		// the keyset. What service_capabilities says is not covered, so it is
		// not asked.
		return out, nil
	}
	v2 := false
	for _, v := range r.Capabilities.E2EEVersions {
		v2 = v2 || v == "2"
	}
	if !v2 {
		return nil, errors.New("aci: service does not offer E2EE v2")
	}
	if out.Key == nil {
		return nil, errors.New("aci: keyset has no X25519 E2EE key")
	}
	return out, nil
}

// verifyQuote checks a quote's signature chain to Intel's root. Tests stand in
// for it: changing one bit of a real quote breaks Intel's signature over it.
var verifyQuote = verify.TdxQuote

// tdDebug is bit 0 of TD_ATTRIBUTES. In a debuggable TD the host can read and
// change the TD's private memory and CPU state, so it can read the E2EE key
// and every prompt sealed to it. tdUnderDebug is the whole group Intel sets
// aside for such flags, bits 0 to 7: a TD with any of them set is not to be
// trusted, whatever a later TDX module uses the other seven for.
const (
	tdDebug      = 1 << 0
	tdUnderDebug = 0xff
)

// checkTDAttributes refuses a debuggable TD. The same image measures the same
// with debug on or off, so MRTD and the RTMRs the policy pins do not catch it,
// and verifyQuote checks only the signatures.
func checkTDAttributes(attrs []byte) error {
	if len(attrs) != 8 {
		return errors.New("aci: quote has no TD attributes")
	}
	if a := binary.LittleEndian.Uint64(attrs); a&tdUnderDebug != 0 {
		return fmt.Errorf("aci: the TD is debuggable (td_attributes %#x), so its host can read it", a)
	}
	return nil
}

func (p Policy) accepts(m Measurements) bool {
	for _, a := range p.Accept {
		if a.MRTD == m.MRTD && a.RTMR1 == m.RTMR1 && a.RTMR2 == m.RTMR2 && a.ComposeHash == m.ComposeHash &&
			(a.AppID == "" || a.AppID == m.AppID) && (a.KeyProvider == "" || a.KeyProvider == m.KeyProvider) {
			return true
		}
	}
	return false
}

// rtmr3 is what the measured IMR 3 events of a dstack boot say.
type rtmr3 struct {
	compose     string // compose-hash, hex
	appID       string // app-id, hex
	keyProvider string // key-provider payload as is, e.g. {"name":"kms","id":"…"}
}

// replayRTMR3 extends the IMR 3 events of a dstack event log, checks each
// event's digest and the result against the quote, and returns the payloads
// of the compose-hash, app-id and key-provider events. The OS records those
// three before system-ready, when the app starts; on dstack 0.5 the app can
// extend RTMR3 itself, so one of those names after system-ready, or twice, is
// refused.
func replayRTMR3(log string, want []byte) (rtmr3, error) {
	var out rtmr3
	seen := map[string]bool{}
	var events []struct {
		IMR     int    `json:"imr"`
		Type    uint32 `json:"event_type"`
		Digest  string `json:"digest"`
		Event   string `json:"event"`
		Payload string `json:"event_payload"`
	}
	if err := json.Unmarshal([]byte(log), &events); err != nil {
		return out, fmt.Errorf("aci: bad event log: %w", err)
	}
	rtmr := make([]byte, 48)
	for _, e := range events {
		if e.IMR != 3 {
			continue
		}
		payload, err := hex.DecodeString(e.Payload)
		if err != nil {
			return out, errors.New("aci: event payload is not hex")
		}
		h := sha512.New384()
		binary.Write(h, binary.LittleEndian, e.Type)
		h.Write([]byte(":" + e.Event + ":"))
		h.Write(payload)
		dg := h.Sum(nil)
		if hex.EncodeToString(dg) != e.Digest {
			return out, fmt.Errorf("aci: event %q digest does not match its content", e.Event)
		}
		ext := sha512.Sum384(append(rtmr, dg...))
		rtmr = ext[:]
		switch e.Event {
		case "compose-hash", "app-id", "key-provider":
			if seen[e.Event] {
				return out, fmt.Errorf("aci: two %s events", e.Event)
			}
			if seen["system-ready"] {
				return out, fmt.Errorf("aci: %s event after system-ready", e.Event)
			}
		}
		seen[e.Event] = true
		switch e.Event {
		case "compose-hash":
			out.compose = hex.EncodeToString(payload)
		case "app-id":
			out.appID = hex.EncodeToString(payload)
		case "key-provider":
			// Matched byte for byte, against the reviewed list and an App's KMS.
			out.keyProvider = string(payload)
		}
	}
	if !bytes.Equal(rtmr, want) {
		return out, errors.New("aci: event log does not replay to RTMR3")
	}
	if out.compose == "" {
		return out, errors.New("aci: no compose-hash event")
	}
	return out, nil
}

func trim0x(s string) string {
	if len(s) >= 2 && s[0] == '0' && (s[1] == 'x' || s[1] == 'X') {
		return s[2:]
	}
	return s
}
