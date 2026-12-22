package aci

import (
	"bytes"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-tdx-guest/abi"
	pb "github.com/google/go-tdx-guest/proto/tdx"
	"github.com/google/go-tdx-guest/testing/testdata"
)

// reviewedReports are real reports of every build DefaultPolicy accepts.
var reviewedReports = []string{"redpill-attestation", "redpill-attestation-0515", "redpill-attestation-9bbd127", "redpill-attestation-be2eb41", "redpill-attestation-a4b52d3"}

func loadNamed(t *testing.T, name string) (raw []byte, nonce string, at time.Time) {
	t.Helper()
	read := func(ext string) []byte {
		b, err := os.ReadFile("testdata/" + name + ext)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sec, err := strconv.ParseInt(strings.TrimSpace(string(read(".time"))), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return read(".json"), strings.TrimSpace(string(read(".nonce"))), time.Unix(sec, 0)
}

// editReportQuote changes the parsed quote of a report. Only a test that stubs
// verifyQuote can use the result: Intel's signature no longer covers it.
func editReportQuote(t *testing.T, raw []byte, f func(r *Report, q *pb.QuoteV4)) []byte {
	t.Helper()
	return editReport(t, raw, func(r *Report) {
		qb, err := hex.DecodeString(r.Attestation.Evidence.Quote)
		if err != nil {
			t.Fatal(err)
		}
		qa, err := abi.QuoteToProto(qb)
		if err != nil {
			t.Fatal(err)
		}
		q := qa.(*pb.QuoteV4)
		f(r, q)
		if qb, err = abi.QuoteToAbiBytes(q); err != nil {
			t.Fatal(err)
		}
		r.Attestation.Evidence.Quote = hex.EncodeToString(qb)
	})
}

// withEvent sets the payload of one RTMR3 event and replays the log, as a boot
// that measured that payload would have left it.
func withEvent(t *testing.T, r *Report, q *pb.QuoteV4, name string, payload []byte) {
	t.Helper()
	var evs []map[string]any
	if err := json.Unmarshal([]byte(r.Attestation.Evidence.EventLog), &evs); err != nil {
		t.Fatal(err)
	}
	rtmr := make([]byte, 48)
	for _, e := range evs {
		if e["imr"].(float64) != 3 {
			continue
		}
		if e["event"] == name {
			e["event_payload"] = hex.EncodeToString(payload)
		}
		p, _ := hex.DecodeString(e["event_payload"].(string))
		h := sha512.New384()
		binary.Write(h, binary.LittleEndian, uint32(e["event_type"].(float64)))
		h.Write([]byte(":" + e["event"].(string) + ":"))
		h.Write(p)
		d := h.Sum(nil)
		e["digest"] = hex.EncodeToString(d)
		x := sha512.Sum384(append(rtmr, d...))
		rtmr = x[:]
	}
	b, _ := json.Marshal(evs)
	r.Attestation.Evidence.EventLog = string(b)
	q.TdQuoteBody.Rtmrs[3] = rtmr
}

// TestReviewedBuildNeedsItsKMS: every build the release lists is accepted from
// its real report, and refused when the same image and compose got their keys
// from another KMS or run as another app.
func TestReviewedBuildNeedsItsKMS(t *testing.T) {
	stubVerifyQuote(t)
	if len(reviewedReports) != len(DefaultPolicy.Accept) {
		t.Fatalf("%d recorded reports for %d reviewed builds", len(reviewedReports), len(DefaultPolicy.Accept))
	}
	pol := Policy{Accept: DefaultPolicy.Accept}
	for _, name := range reviewedReports {
		raw, nonce, at := loadNamed(t, name)
		if _, err := Verify(raw, nonce, at, pol); err != nil {
			t.Errorf("%s: the real report is refused: %v", name, err)
		}
		for event, payload := range map[string][]byte{
			"app-id":       bytes.Repeat([]byte{0x66}, 20),
			"key-provider": []byte(kmsProvider("66")),
		} {
			other := editReportQuote(t, raw, func(r *Report, q *pb.QuoteV4) { withEvent(t, r, q, event, payload) })
			if _, err := Verify(other, nonce, at, pol); err == nil || !strings.Contains(err.Error(), "not on the accepted list") {
				t.Errorf("%s with another %s: %v", name, event, err)
			}
		}
	}
}

// TestDefaultPolicyNamesAppAndKMS: every build the release lists has both.
func TestDefaultPolicyNamesAppAndKMS(t *testing.T) {
	for _, m := range DefaultPolicy.Accept {
		if m.AppID == "" || m.KeyProvider == "" {
			t.Errorf("%s has no app id or key provider", m.Name)
		}
	}
}

// TestQuotingEnclave: a quote signed by any enclave but Intel's TD quoting
// enclave is refused by Verify, which needs no network for it.
func TestQuotingEnclave(t *testing.T) {
	stubVerifyQuote(t)
	raw, nonce, at := loadNamed(t, "redpill-attestation-a4b52d3")
	for name, f := range map[string]func(*pb.EnclaveReport){
		"signer":     func(e *pb.EnclaveReport) { e.MrSigner = bytes.Repeat([]byte{0xee}, 32) },
		"product":    func(e *pb.EnclaveReport) { e.IsvProdId = 1 },
		"debuggable": func(e *pb.EnclaveReport) { e.Attributes[0] |= 2 },
		"misc":       func(e *pb.EnclaveReport) { e.MiscSelect = 1 },
	} {
		bad := editReportQuote(t, raw, func(_ *Report, q *pb.QuoteV4) {
			f(q.SignedData.CertificationData.QeReportCertificationData.QeReport)
		})
		if _, err := Verify(bad, nonce, at, DefaultPolicy); err == nil || !strings.Contains(err.Error(), "quoting enclave") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// errGetter fails its fetches in turn with errs, the last one from then on.
type errGetter struct{ errs []error }

func (g *errGetter) Get(string) (map[string][]string, []byte, error) {
	err := g.errs[0]
	if len(g.errs) > 1 {
		g.errs = g.errs[1:]
	}
	return nil, nil, err
}

// TestCheckTCBAnswers: only an Intel that cannot be reached leaves a platform
// unchecked. An answer that it knows no such platform refuses it.
func TestCheckTCBAnswers(t *testing.T) {
	raw, _, at := loadReport(t)
	for _, code := range []int{302, 400, 401, 403, 404, 410} {
		if st, err := CheckTCB(raw, at, &errGetter{[]error{&pcsStatus{"u", code}}}); err == nil || st != "" {
			t.Errorf("%d: %q, %v; want a refusal", code, st, err)
		}
	}
	for _, code := range []int{408, 429, 500, 502, 503, 504} {
		if st, err := CheckTCB(raw, at, &errGetter{[]error{fmt.Errorf("fetch: %w", &pcsStatus{"u", code})}}); err != nil || st != TCBUnchecked {
			t.Errorf("%d: %q, %v; want unchecked", code, st, err)
		}
	}
}

// recordedPCS gives the answers of Intel's service in testdata/intel-collateral.json,
// taken on 2026-12-21. A URL that contains one of down gets no answer.
type recordedPCS struct {
	At      int64
	Answers map[string]struct {
		Header map[string][]string
		Body   []byte
	}
	down []string
}

func (g *recordedPCS) Get(url string) (map[string][]string, []byte, error) {
	for _, d := range g.down {
		if strings.Contains(url, d) {
			return nil, nil, errors.New("no route to host")
		}
	}
	a, ok := g.Answers[url]
	if !ok {
		return nil, nil, &pcsStatus{url, 404}
	}
	return a.Header, a.Body, nil
}

// TestCheckTCBWithoutRevocationLists: what Intel did say about a platform counts
// when its revocation lists cannot be had. They come last.
func TestCheckTCBWithoutRevocationLists(t *testing.T) {
	b, err := os.ReadFile("testdata/intel-collateral.json")
	if err != nil {
		t.Fatal(err)
	}
	var pcs recordedPCS
	if err := json.Unmarshal(b, &pcs); err != nil {
		t.Fatal(err)
	}
	good, _, _ := loadReport(t)
	var r Report
	r.Attestation.Evidence.Quote = hex.EncodeToString(testdata.RawQuote) // Intel lists no TCB level this old
	old, _ := json.Marshal(r)
	for _, tc := range []struct {
		down      []string
		good, old string // "" is a refusal
	}{
		{nil, TCBUpToDate, ""},
		{[]string{"pckcrl"}, TCBUnchecked, ""},
		{[]string{"RootCA"}, TCBUnchecked, ""},
		{[]string{"qe/identity"}, TCBUnchecked, TCBUnchecked},
		{[]string{"/tcb?"}, TCBUnchecked, TCBUnchecked},
	} {
		pcs.down = tc.down
		for _, p := range []struct {
			name string
			raw  []byte
			want string
		}{{"current", good, tc.good}, {"outdated", old, tc.old}} {
			if st, err := CheckTCB(p.raw, time.Unix(pcs.At, 0), &pcs); st != p.want || (err == nil) != (p.want != "") {
				t.Errorf("%s platform without %v: %q, %v; want %q", p.name, tc.down, st, err, p.want)
			}
		}
	}
}

// TestParsePolicyAppAndKMS: a file may name the app and KMS, and what it names
// is checked; a file from before those members still works.
func TestParsePolicyAppAndKMS(t *testing.T) {
	d := DefaultPolicy.Accept[0]
	file := func(extra string) string {
		return fmt.Sprintf(`{"accept":[{"mrtd":%q,"rtmr1":%q,"rtmr2":%q,"compose_hash":%q%s}]}`, d.MRTD, d.RTMR1, d.RTMR2, d.ComposeHash, extra)
	}
	raw, nonce, at := loadReport(t)
	kp, _ := json.Marshal(d.KeyProvider)
	for extra, ok := range map[string]bool{
		"": true,
		`,"app_id":"0x` + strings.ToUpper(d.AppID) + `","key_provider":` + string(kp): true,
		`,"app_id":"` + strings.Repeat("66", 20) + `"`:                                false,
		`,"key_provider":"{\"name\":\"kms\",\"id\":\"66\"}"`:                          false,
	} {
		p, err := ParsePolicy([]byte(file(extra)))
		if err != nil {
			t.Fatalf("%s: %v", extra, err)
		}
		if _, err := Verify(raw, nonce, at, p); (err == nil) != ok {
			t.Errorf("%q: %v, want accepted %v", extra, err, ok)
		}
	}
	for _, extra := range []string{`,"app_id":""`, `,"app_id":"66"`, `,"key_provider":""`} {
		if _, err := ParsePolicy([]byte(file(extra))); err == nil {
			t.Errorf("%s parsed", extra)
		}
	}
}
