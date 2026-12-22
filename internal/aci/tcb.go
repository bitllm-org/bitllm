package aci

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/google/go-tdx-guest/abi"
	pb "github.com/google/go-tdx-guest/proto/tdx"
	"github.com/google/go-tdx-guest/verify"
	"github.com/google/go-tdx-guest/verify/trust"
)

// What CheckTCB can report about a platform's TCB.
const (
	TCBUpToDate  = "up-to-date" // Intel's collateral says the platform is patched and not revoked
	TCBUnchecked = "unchecked"  // Intel's collateral service could not be reached
)

// CheckTCB asks Intel's collateral service (PCS) whether the platform behind
// a report Verify already accepted is up to date and its certificates are not
// revoked. Verify alone proves the quote chains to Intel's root but not that
// the platform has the current microcode and TDX module.
//
// It fails closed on what Intel says: any status other than UpToDate, a
// revoked certificate, or an answer that it has no collateral for the platform
// (any 4xx but 408 and 429) is an error. Only when Intel cannot be reached (no
// connection, a timeout, a 5xx, a 408 or 429) does it return TCBUnchecked, so an
// outage at Intel does not take the model down; callers show such a TEE as not
// verified. If only the revocation lists are missing, the rest is still checked
// and can refuse. What needs no
// network, the certificate chain and checkQE, Verify has checked by then.
// getter nil means the network.
func CheckTCB(raw []byte, now time.Time, getter trust.HTTPSGetter) (string, error) {
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", fmt.Errorf("aci: bad report: %w", err)
	}
	qb, err := hex.DecodeString(r.Attestation.Evidence.Quote)
	if err != nil {
		return "", fmt.Errorf("aci: quote is not hex")
	}
	qa, err := abi.QuoteToProto(qb)
	if err != nil {
		return "", fmt.Errorf("aci: bad quote: %w", err)
	}
	q, ok := qa.(*pb.QuoteV4)
	if !ok {
		return "", fmt.Errorf("aci: quote type %T, want TDX v4", qa)
	}
	if getter == nil {
		getter = pcsGetter{&http.Client{Timeout: 10 * time.Second}}
	}
	g := &watchGetter{inner: getter, got: map[string]pcsAnswer{}}
	opts := verify.DefaultOptions()
	opts.Now = now
	opts.GetCollateral = true
	opts.CheckRevocations = true
	opts.Getter = g
	err = verify.TdxQuote(q, opts)
	if g.down.Load() && !g.refused.Load() {
		opts.CheckRevocations = false
		r := &replayGetter{got: g.got}
		opts.Getter = r
		if err = verify.TdxQuote(q, opts); err == nil || r.missing {
			return TCBUnchecked, nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("aci: Intel does not vouch for this platform's TCB: %w", err)
	}
	return TCBUpToDate, nil
}

// Intel's TD quoting enclave, the only one that may sign a TDX quote, as
// https://api.trustedservices.intel.com/tdx/certification/v4/qe/identity names
// it. Its version (ISVSVN) moves with TCB recoveries and is left to CheckTCB.
var (
	tdQESigner, _ = hex.DecodeString("dc9e2a7c6f948f17474e34a7fc43ed030f7c1563f1babddf6340c82e0e54a8c5")
)

const (
	tdQEProdID   = 2
	tdQEAttrs    = 0x11               // initialized, holds the provisioning key, not debuggable
	tdQEAttrMask = 0xfffffffffffffffb // Intel's mask: all flags but MODE64BIT
)

// checkQE refuses a quote signed by any other enclave. The certificate chain
// proves that the enclave ran on a genuine Intel CPU, not which enclave it was.
// go-tdx-guest checks that only with Intel's collateral, so it is checked here too.
func checkQE(q *pb.QuoteV4) error {
	qe := q.GetSignedData().GetCertificationData().GetQeReportCertificationData().GetQeReport()
	attrs := qe.GetAttributes()
	if len(attrs) != 16 || !bytes.Equal(qe.GetMrSigner(), tdQESigner) || qe.GetIsvProdId() != tdQEProdID ||
		qe.GetMiscSelect() != 0 || binary.LittleEndian.Uint64(attrs)&tdQEAttrMask != tdQEAttrs {
		return errors.New("aci: the quote was not signed by Intel's TD quoting enclave")
	}
	return nil
}

// watchGetter notes how fetches failed, which is how CheckTCB tells "Intel
// unreachable" from "Intel says no", and keeps what did arrive.
type watchGetter struct {
	inner         trust.HTTPSGetter
	down, refused atomic.Bool
	got           map[string]pcsAnswer
}

type pcsAnswer struct {
	header map[string][]string
	body   []byte
}

// replayGetter answers from what a watchGetter kept and fetches nothing.
type replayGetter struct {
	got     map[string]pcsAnswer
	missing bool
}

func (r *replayGetter) Get(url string) (map[string][]string, []byte, error) {
	a, ok := r.got[url]
	if !ok {
		r.missing = true
		return nil, nil, fmt.Errorf("%s: not fetched", url)
	}
	return a.header, a.body, nil
}

// pcsStatus is an answer from Intel other than 200.
type pcsStatus struct {
	url  string
	code int
}

// busy is an answer that says nothing about the platform: try again later.
func (e *pcsStatus) busy() bool {
	return e.code >= 500 || e.code == http.StatusTooManyRequests || e.code == http.StatusRequestTimeout
}

func (e *pcsStatus) Error() string { return fmt.Sprintf("%s: status %d", e.url, e.code) }

func (w *watchGetter) Get(url string) (map[string][]string, []byte, error) {
	h, b, err := w.inner.Get(url)
	if err != nil {
		var st *pcsStatus
		if errors.As(err, &st) && !st.busy() {
			w.refused.Store(true)
		} else {
			w.down.Store(true)
		}
		return h, b, err
	}
	w.got[url] = pcsAnswer{h, b}
	return h, b, nil
}

// pcsGetter is one attempt with a timeout: the library's default getter
// retries for minutes, and a request is waiting on this.
type pcsGetter struct{ c *http.Client }

func (p pcsGetter) Get(url string) (map[string][]string, []byte, error) {
	resp, err := p.c.Get(url)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, nil, &pcsStatus{url, resp.StatusCode}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.Header, b, err
}
