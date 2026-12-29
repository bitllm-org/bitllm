package node

import (
	"net/http/httptest"
	"testing"
)

// HTTP host names are case-insensitive (RFC 9110 s4.2.3, RFC 3986 s3.2.2).
// A local client given http://Localhost:7778 or http://LOCALHOST:7778 sends
// that Host header verbatim (curl and the Go http client keep the case), and
// reaches the same local gateway as http://localhost:7778, so the gateway
// must not refuse it as if it were another machine name.
func TestHostIsCaseInsensitive(t *testing.T) {
	t.Parallel()
	n := testNode(t, t.Context(), Config{})
	h := n.Gateway()
	for _, host := range []string{"Localhost:7778", "LOCALHOST:7778"} {
		r := httptest.NewRequest("GET", "/status", nil)
		r.Host = host
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Errorf("Host %s: %d (%s), want 200", host, w.Code, w.Body.String())
		}
	}
}
