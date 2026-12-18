package aci

import (
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-tdx-guest/abi"
	pb "github.com/google/go-tdx-guest/proto/tdx"
	"github.com/google/go-tdx-guest/verify"
)

func stubVerifyQuote(t *testing.T) {
	t.Helper()
	old := verifyQuote
	verifyQuote = func(any, *verify.Options) error { return nil }
	t.Cleanup(func() { verifyQuote = old })
}

// editReport returns raw with the report's fields changed by f.
func editReport(t *testing.T, raw []byte, f func(r *Report)) []byte {
	t.Helper()
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	f(&r)
	out, err := json.Marshal(&r)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// editQuote returns raw with the quote's TDX v4 body changed by f.
func editQuote(t *testing.T, raw []byte, f func(q *pb.QuoteV4)) []byte {
	t.Helper()
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	qb, err := hex.DecodeString(r.Attestation.Evidence.Quote)
	if err != nil {
		t.Fatal(err)
	}
	qa, err := abi.QuoteToProto(qb)
	if err != nil {
		t.Fatal(err)
	}
	q, ok := qa.(*pb.QuoteV4)
	if !ok {
		t.Fatalf("quote type %T, want TDX v4", qa)
	}
	f(q)
	nb, err := abi.QuoteToAbiBytes(q)
	if err != nil {
		t.Fatal(err)
	}
	r.Attestation.Evidence.Quote = hex.EncodeToString(nb)
	out, err := json.Marshal(&r)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestParsePolicyBounds: the bounds on a policy file: its number of builds and
// the length of a build's name, and the shapes accepted is not.
func TestParsePolicyBounds(t *testing.T) {
	d := DefaultPolicy.Accept[0]
	entry := func(name string) string {
		s := fmt.Sprintf(`{"mrtd":%q,"rtmr1":%q,"rtmr2":%q,"compose_hash":%q`, d.MRTD, d.RTMR1, d.RTMR2, d.ComposeHash)
		if name != "" {
			s += fmt.Sprintf(`,"name":%q`, name)
		}
		return s + "}"
	}
	if p, err := ParsePolicy([]byte(`{"accept":[` + entry(strings.Repeat("n", 200)) + `]}`)); err != nil || len(p.Accept) != 1 {
		t.Fatalf("a 200-character name: %v %d", err, len(p.Accept))
	}
	if _, err := ParsePolicy([]byte(`{"accept":[` + entry(strings.Repeat("n", 201)) + `]}`)); err == nil || !strings.Contains(err.Error(), "name is too long") {
		t.Fatalf("a 201-character name: %v", err)
	}
	list := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = entry("")
		}
		return `{"accept":[` + strings.Join(parts, ",") + `]}`
	}
	if p, err := ParsePolicy([]byte(list(maxPolicyBuilds))); err != nil || len(p.Accept) != maxPolicyBuilds {
		t.Fatalf("%d builds: %v %d", maxPolicyBuilds, err, len(p.Accept))
	}
	if _, err := ParsePolicy([]byte(list(maxPolicyBuilds + 1))); err == nil || !strings.Contains(err.Error(), "more than 256 builds") {
		t.Fatalf("%d builds: %v", maxPolicyBuilds+1, err)
	}
	for name, bad := range map[string]string{
		"accept object":         `{"accept":{}}`,
		"accept null":           `{"accept":null}`,
		"accept holds a number": `{"accept":[1]}`,
		"object key not name":   `{1:2}`,
	} {
		if _, err := ParsePolicy([]byte(bad)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := ParsePolicy([]byte(`{"accept":{}}`)); err == nil || !strings.Contains(err.Error(), "accept must be a list") {
		t.Errorf("accept object error: %v", err)
	}
}

// TestVerifyReportShapeErrors: Verify's refusals of a report that is not one,
// or carries no usable keyset.
func TestVerifyReportShapeErrors(t *testing.T) {
	now := time.Unix(1750000000, 0)
	for name, tc := range map[string]struct {
		raw, want string
	}{
		"not JSON":                 {"not json", "bad report"},
		"wrong api version":        {`{"api_version":"aci/2","attestation":{"tee_type":"tdx"}}`, "api_version"},
		"wrong tee type":           {`{"api_version":"aci/1","attestation":{"tee_type":"sgx"}}`, "tee_type"},
		"no keyset":                {`{"api_version":"aci/1","attestation":{"tee_type":"tdx"}}`, "bad keyset"},
		"keyset not canonicalable": {`{"api_version":"aci/1","attestation":{"tee_type":"tdx","workload_keyset":1e400}}`, "does not fit a double"},
	} {
		if _, err := Verify([]byte(tc.raw), "n", now, DefaultPolicy); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// TestVerifyQuoteFieldErrors: a quote that is not hex or not a quote at all is
// refused before its signature is checked.
func TestVerifyQuoteFieldErrors(t *testing.T) {
	raw, nonce, at := loadReport(t)
	for name, tc := range map[string]struct{ quote, want string }{
		"not hex":     {"zz", "quote is not hex"},
		"not a quote": {"0000", "bad quote"},
	} {
		b := editReport(t, raw, func(r *Report) { r.Attestation.Evidence.Quote = tc.quote })
		if _, err := Verify(b, nonce, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// TestVerifyQuoteBodyErrors: a quote that does not carry the report data, or
// has no RTMRs, is refused.
func TestVerifyQuoteBodyErrors(t *testing.T) {
	raw, nonce, at := loadReport(t)
	stubVerifyQuote(t)
	b := editQuote(t, raw, func(q *pb.QuoteV4) {
		q.GetTdQuoteBody().ReportData = make([]byte, 64)
	})
	if _, err := Verify(b, nonce, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), "does not carry the report data") {
		t.Errorf("other report data: %v", err)
	}
	b = editReport(t, raw, func(r *Report) { r.Attestation.Evidence.EventLog = "[]" })
	if _, err := Verify(b, nonce, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), "does not replay") {
		t.Errorf("an empty event log: %v", err)
	}
}

// TestVerifyKeysetChecks: the keyset's type, expiry window, the first key of a
// suite winning, and the v2 key and capability rules.
func TestVerifyKeysetChecks(t *testing.T) {
	raw, nonce, at := loadReport(t)
	orig, err := Verify(raw, nonce, at, DefaultPolicy)
	if err != nil {
		t.Fatal(err)
	}
	stubVerifyQuote(t)

	// A keyset whose fields have the wrong type.
	b := withKeyset(t, raw, nonce, func(ks map[string]any) { ks["not_after"] = "soon" })
	if _, err := Verify(b, nonce, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), "bad keyset") {
		t.Errorf("bad keyset type: %v", err)
	}

	// An expiry 400 days out is fine; one past it is not.
	b = withKeyset(t, raw, nonce, func(ks map[string]any) {
		ks["not_after"] = json.Number(strconv.FormatInt(at.Unix()+400*24*3600, 10))
	})
	if _, err := Verify(b, nonce, at, DefaultPolicy); err != nil {
		t.Errorf("expiry 400 days out: %v", err)
	}
	b = withKeyset(t, raw, nonce, func(ks map[string]any) {
		ks["not_after"] = json.Number(strconv.FormatInt(at.Unix()+401*24*3600, 10))
	})
	if _, err := Verify(b, nonce, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), "implausibly far") {
		t.Errorf("expiry 401 days out: %v", err)
	}

	// The first key of a suite is the one used.
	b = withKeyset(t, raw, nonce, func(ks map[string]any) {
		ks["e2ee_public_keys"] = append(ks["e2ee_public_keys"].([]any), map[string]any{
			"key_id": "second", "algo": AlgoX25519, "public_key": strings.Repeat("77", 32),
		})
	})
	v, err := Verify(b, nonce, at, DefaultPolicy)
	if err != nil || hex.EncodeToString(v.Key) != hex.EncodeToString(orig.Key) {
		t.Errorf("two keys of one suite: %v key %x, want %x", err, v, orig.Key)
	}

	// Without a v2 capability and no v2.1 key, the service is refused.
	b = editReport(t, raw, func(r *Report) { r.Capabilities.E2EEVersions = []string{"1.9"} })
	if _, err := Verify(b, nonce, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), "does not offer E2EE v2") {
		t.Errorf("no v2 capability: %v", err)
	}

	// A keyset with no X25519 key, and no v2.1 key, is refused.
	b = withKeyset(t, raw, nonce, func(ks map[string]any) {
		ks["e2ee_public_keys"] = []any{map[string]any{"key_id": "ed", "algo": "ed25519", "public_key": strings.Repeat("11", 32)}}
	})
	if _, err := Verify(b, nonce, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), "no X25519 E2EE key") {
		t.Errorf("no X25519 key: %v", err)
	}
}

// TestCheckTDAttributesLength: the attribute field must be the eight bytes the
// quote carries; shorter or longer is refused.
func TestCheckTDAttributesLength(t *testing.T) {
	for _, attrs := range [][]byte{nil, {}, make([]byte, 1), make([]byte, 7), make([]byte, 9)} {
		if err := checkTDAttributes(attrs); err == nil || !strings.Contains(err.Error(), "no TD attributes") {
			t.Errorf("%d bytes: %v, want no TD attributes", len(attrs), err)
		}
	}
	if err := checkTDAttributes(make([]byte, 8)); err != nil {
		t.Errorf("zero attributes: %v", err)
	}
	attrs := make([]byte, 8)
	attrs[0] = tdDebug
	if err := checkTDAttributes(attrs); err == nil || !strings.Contains(err.Error(), "debuggable") {
		t.Errorf("debug bit: %v", err)
	}
	attrs = make([]byte, 8)
	attrs[1] = 1 // bit 8, outside the debug group
	if err := checkTDAttributes(attrs); err != nil {
		t.Errorf("bit 8: %v", err)
	}
}

type rtmrEvent struct {
	typ     uint32
	name    string
	payload string
}

// buildEventLog makes an IMR 3 event log and the RTMR3 it extends to, with
// each digest computed correctly.
func buildEventLog(t *testing.T, events []rtmrEvent) (string, []byte) {
	t.Helper()
	wire := make([]map[string]any, 0, len(events))
	rtmr := make([]byte, 48)
	for _, e := range events {
		payload, err := hex.DecodeString(e.payload)
		if err != nil {
			t.Fatal(err)
		}
		h := sha512.New384()
		binary.Write(h, binary.LittleEndian, e.typ)
		h.Write([]byte(":" + e.name + ":"))
		h.Write(payload)
		dg := h.Sum(nil)
		wire = append(wire, map[string]any{
			"imr": 3, "event_type": e.typ, "digest": hex.EncodeToString(dg),
			"event": e.name, "event_payload": e.payload,
		})
		ext := sha512.Sum384(append(rtmr, dg...))
		rtmr = ext[:]
	}
	b, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	return string(b), rtmr
}

// TestReplayRTMR3Errors: each malformed event log is refused with its reason.
func TestReplayRTMR3Errors(t *testing.T) {
	for name, tc := range map[string]struct {
		log  string
		want []byte
		err  string
	}{
		"not JSON":        {"not json", nil, "bad event log"},
		"payload not hex": {`[{"imr":3,"event_type":1,"digest":"00","event":"x","event_payload":"zz"}]`, nil, "payload is not hex"},
		"digest mismatch": {`[{"imr":3,"event_type":1,"digest":"00","event":"x","event_payload":""}]`, nil, "digest does not match"},
		"does not replay": {"[]", []byte{1}, "does not replay to RTMR3"},
		"no compose-hash": {"[]", make([]byte, 48), "no compose-hash event"},
	} {
		if _, err := replayRTMR3(tc.log, tc.want); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Errorf("%s: %v, want %q", name, err, tc.err)
		}
	}
}

// TestReplayRTMR3EventOrder: the app's events must come before system-ready and
// only once; the found payloads are returned hex-encoded.
func TestReplayRTMR3EventOrder(t *testing.T) {
	compose := strings.Repeat("aa", 32)
	log, want := buildEventLog(t, []rtmrEvent{{1, "compose-hash", compose}})
	ev, err := replayRTMR3(log, want)
	if err != nil || ev.compose != compose {
		t.Fatalf("a good log: %v %+v", err, ev)
	}
	log, want = buildEventLog(t, []rtmrEvent{{1, "system-ready", ""}, {1, "compose-hash", compose}})
	if _, err := replayRTMR3(log, want); err == nil || !strings.Contains(err.Error(), "compose-hash event after system-ready") {
		t.Errorf("compose-hash after system-ready: %v", err)
	}
	log, want = buildEventLog(t, []rtmrEvent{{1, "app-id", "ab"}, {1, "app-id", "ab"}})
	if _, err := replayRTMR3(log, want); err == nil || !strings.Contains(err.Error(), "two app-id events") {
		t.Errorf("two app-id events: %v", err)
	}
	log, want = buildEventLog(t, []rtmrEvent{{1, "app-id", "ab"}})
	if _, err := replayRTMR3(log, want); err == nil || !strings.Contains(err.Error(), "no compose-hash event") {
		t.Errorf("no compose-hash event: %v", err)
	}
}

// TestVerifyRefusesBadSignature: a quote whose bytes Intel did not sign is
// refused by the real quote check.
func TestVerifyRefusesBadSignature(t *testing.T) {
	raw, nonce, at := loadReport(t)
	b := editQuote(t, raw, func(q *pb.QuoteV4) {
		q.GetTdQuoteBody().ReportData = make([]byte, 64)
	})
	if _, err := Verify(b, nonce, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), "does not verify") {
		t.Fatalf("changed quote: %v", err)
	}
}
