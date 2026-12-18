package aci

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// emptyCollateralGetter answers every URL with an empty JSON object, so Intel
// answers but the collateral does not verify.
type emptyCollateralGetter struct{}

func (emptyCollateralGetter) Get(string) (map[string][]string, []byte, error) {
	return nil, []byte("{}"), nil
}

// TestCheckTCBInputErrors: a report that is not JSON, or whose quote is not
// hex or not a quote, is refused with what is wrong.
func TestCheckTCBInputErrors(t *testing.T) {
	for name, tc := range map[string]struct{ raw, want string }{
		"not JSON":      {"not json", "bad report"},
		"quote not hex": {`{"attestation":{"evidence":{"quote":"zz"}}}`, "quote is not hex"},
		"not a quote":   {`{"attestation":{"evidence":{"quote":"0000"}}}`, "bad quote"},
	} {
		if _, err := CheckTCB([]byte(tc.raw), time.Time{}, downGetter{}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// TestCheckTCBIntelSaysNo: when Intel's collateral service answers but does not
// vouch for the platform, CheckTCB fails closed rather than saying unchecked.
func TestCheckTCBIntelSaysNo(t *testing.T) {
	raw, _, at := loadReport(t)
	st, err := CheckTCB(raw, at, emptyCollateralGetter{})
	if err == nil || st != "" || !strings.Contains(err.Error(), "does not vouch") {
		t.Fatalf("got %q, %v; want an error saying Intel does not vouch", st, err)
	}
}

// TestPCSGetter: one attempt with a timeout returns the body and headers of a
// 2xx response, and an error for a status of 300 or more or a failed request.
func TestPCSGetter(t *testing.T) {
	const body = "collateral bytes"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test", "yes")
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	p := pcsGetter{&http.Client{}}
	h, b, err := p.Get(srv.URL)
	if err != nil || string(b) != body || http.Header(h).Get("X-Test") != "yes" {
		t.Fatalf("Get: body %q header %v err %v", b, h, err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusBadGateway)
	}))
	t.Cleanup(bad.Close)
	if h, b, err := p.Get(bad.URL); err == nil || !strings.Contains(err.Error(), "status 502") || h != nil || b != nil {
		t.Fatalf("502: header %v body %q err %v", h, b, err)
	}

	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	if h, b, err := p.Get(closedURL); err == nil || h != nil || b != nil {
		t.Fatalf("closed server: header %v body %q err %v", h, b, err)
	}

	// The body is capped at 4 MiB.
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("a", (4<<20)+10)))
	}))
	t.Cleanup(big.Close)
	if _, b, err := p.Get(big.URL); err != nil || len(b) != 4<<20 {
		t.Fatalf("large body: %d bytes, %v", len(b), err)
	}
}
