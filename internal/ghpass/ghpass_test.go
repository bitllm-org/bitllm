package ghpass

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func TestPassVerify(t *testing.T) {
	pub, priv := testKey(t)
	other, _ := testKey(t)
	now := time.Now()
	sub := strings.Repeat("ab", SubLen/2)
	p := Sign(priv, Pass{Node: "12D3KooWNode", Sub: sub, Exp: now.Add(time.Hour).Unix()})
	if err := p.Verify("12D3KooWNode", now, []ed25519.PublicKey{other, pub}); err != nil {
		t.Fatalf("good pass: %v", err)
	}
	cases := map[string]struct {
		mut  func(*Pass)
		node string
		keys []ed25519.PublicKey
		want error
	}{
		"other node":     {node: "12D3KooWOther", want: ErrNode},
		"unknown issuer": {keys: []ed25519.PublicKey{other}, want: ErrSig},
		"no issuers":     {keys: []ed25519.PublicKey{}, want: ErrSig},
		"sub changed":    {mut: func(p *Pass) { p.Sub = strings.Repeat("cd", SubLen/2) }, want: ErrSig},
		"exp moved":      {mut: func(p *Pass) { p.Exp++ }, want: ErrSig},
		"expired":        {mut: func(p *Pass) { p.Exp = now.Unix() }, want: ErrExpired},
		"too long": {mut: func(p *Pass) {
			*p = Sign(priv, Pass{Node: p.Node, Sub: p.Sub, Exp: now.Add(MaxTTL + time.Minute).Unix()})
		}, want: ErrShape},
		"short sub":        {mut: func(p *Pass) { p.Sub = "ab" }, want: ErrShape},
		"non-hex sub":      {mut: func(p *Pass) { p.Sub = strings.Repeat("zz", SubLen/2) }, want: ErrShape},
		"garbage sig":      {mut: func(p *Pass) { p.Sig = "!!" }, want: ErrShape},
		"huge node":        {mut: func(p *Pass) { p.Node = strings.Repeat("x", 500) }, node: strings.Repeat("x", 500), want: ErrShape},
		"sig of other msg": {mut: func(p *Pass) { p.Sig = Sign(priv, Pass{Node: "x", Sub: sub, Exp: p.Exp}).Sig }, want: ErrSig},
	}
	for name, c := range cases {
		q := p
		if c.mut != nil {
			c.mut(&q)
		}
		node, keys := c.node, c.keys
		if node == "" {
			node = "12D3KooWNode"
		}
		if keys == nil {
			keys = []ed25519.PublicKey{pub}
		}
		if err := q.Verify(node, now, keys); !errors.Is(err, c.want) {
			t.Errorf("%s: got %v, want %v", name, err, c.want)
		}
	}
	var nilPass *Pass
	if nilPass.Verify("x", now, []ed25519.PublicKey{pub}) == nil {
		t.Fatal("nil pass verified")
	}
}

// fakeGitHub trades codes "code-<id>-<ageDays>" for tokens "tok-<id>-<ageDays>"
// and serves /user for them.
func fakeGitHub(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			r.ParseForm()
			if r.Form.Get("client_id") != "cid" || r.Form.Get("client_secret") != "csecret" {
				fmt.Fprint(w, `{"error":"incorrect_client_credentials"}`)
				return
			}
			code := r.Form.Get("code")
			if !strings.HasPrefix(code, "code-") {
				fmt.Fprint(w, `{"error":"bad_verification_code"}`)
				return
			}
			fmt.Fprintf(w, `{"access_token":"tok-%s"}`, strings.TrimPrefix(code, "code-"))
		case "/user":
			var id, age int
			if _, err := fmt.Sscanf(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), "tok-%d-%d", &id, &age); err != nil {
				http.Error(w, "bad token", http.StatusUnauthorized)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"id": id, "type": "User", "created_at": time.Now().Add(-time.Duration(age) * 24 * time.Hour)})
		default:
			http.NotFound(w, r)
		}
	}))
}

func testIssuer(t *testing.T, gh string) (*Issuer, ed25519.PublicKey, string) {
	pub, priv := testKey(t)
	dir := t.TempDir()
	is, err := NewIssuer(IssuerConfig{Key: priv, Secret: []byte("0123456789abcdef0123"), ClientID: "cid", ClientSecret: "csecret",
		PublicURL: "https://pass.example", MinAge: 90 * 24 * time.Hour, NodesPerDay: 2, LoginsPerDay: 3, GitHubAPI: gh, GitHubWeb: gh,
		StorePath: filepath.Join(dir, "store.json"), BannedPath: filepath.Join(dir, "banned.txt")})
	if err != nil {
		t.Fatal(err)
	}
	return is, pub, dir
}

func status(err error) int {
	var he *httpError
	if errors.As(err, &he) {
		return he.code
	}
	return 0
}

func TestIssuer(t *testing.T) {
	gh := fakeGitHub(t)
	defer gh.Close()
	is, pub, dir := testIssuer(t, gh.URL)
	ctx, now := t.Context(), time.Now()

	if _, _, err := is.Login(ctx, "tok-1-30", "n1", now); status(err) != 403 {
		t.Fatalf("30-day-old account: %v", err)
	}
	if _, _, err := is.Login(ctx, "nonsense", "n1", now); status(err) != 401 {
		t.Fatalf("bad token: %v", err)
	}
	p, rt, err := is.Login(ctx, "tok-1-400", "n1", now)
	if err != nil {
		t.Fatal(err)
	}
	if p.Verify("n1", now, []ed25519.PublicKey{pub}) != nil || p.Sub != is.Sub(1) {
		t.Fatalf("pass %+v", p)
	}
	if is.Sub(1) == is.Sub(2) {
		t.Fatal("two accounts share a sub")
	}
	// Renew the same node, then a second; a third node today is refused.
	if _, err := is.Renew(rt, "n1", now); err != nil {
		t.Fatal(err)
	}
	if _, err := is.Renew(rt, "n2", now); err != nil {
		t.Fatal(err)
	}
	if _, err := is.Renew(rt, "n3", now); status(err) != 429 {
		t.Fatalf("third node: %v", err)
	}
	// A day later the old node ids have aged out.
	if _, err := is.Renew(rt, "n3", now.Add(25*time.Hour)); err != nil {
		t.Fatalf("next day: %v", err)
	}
	// A new sign-in ends the old renew token.
	_, rt2, err := is.Login(ctx, "tok-1-400", "n3", now.Add(25*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := is.Renew(rt, "n3", now.Add(25*time.Hour)); status(err) != 401 {
		t.Fatalf("old renew token still works: %v", err)
	}
	// Banning stops renewals and sign-ins.
	if err := os.WriteFile(filepath.Join(dir, "banned.txt"), []byte("# abuse\n"+is.Sub(1)+" # farm\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := is.Renew(rt2, "n3", now.Add(25*time.Hour)); status(err) != 403 {
		t.Fatalf("banned renew: %v", err)
	}
	if _, _, err := is.Login(ctx, "tok-1-400", "n3", now.Add(25*time.Hour)); status(err) != 403 {
		t.Fatalf("banned login: %v", err)
	}
	// Login rate per account.
	for i := range 3 {
		if _, _, err := is.Login(ctx, "tok-5-400", "m", now); err != nil {
			t.Fatalf("login %d: %v", i, err)
		}
	}
	if _, _, err := is.Login(ctx, "tok-5-400", "m", now); status(err) != 429 {
		t.Fatalf("fourth login: %v", err)
	}

	// The store survives a restart, renew tokens included.
	_, rt6, err := is.Login(ctx, "tok-6-400", "x", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := is.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := is.cfg
	is2, err := NewIssuer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := is2.Renew(rt6, "x", now); err != nil {
		t.Fatalf("renew after restart: %v", err)
	}
	b, _ := os.ReadFile(cfg.StorePath)
	if strings.Contains(string(b), rt6) {
		t.Fatal("store holds a renew token in the clear")
	}
}

// The whole browser sign-in: open the start page, come back from GitHub to
// the callback, and the CLI's poll collects the pass, once.
func TestBrowserFlow(t *testing.T) {
	gh := fakeGitHub(t)
	defer gh.Close()
	is, pub, _ := testIssuer(t, gh.URL)
	srv := httptest.NewServer(is.Handler())
	defer srv.Close()
	ctx := t.Context()
	get := func(u string) (int, string) {
		resp, err := http.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	c := &Client{Issuer: srv.URL}
	cfg, err := c.Config(ctx)
	if err != nil || cfg.MinAgeDays != 90 {
		t.Fatalf("config %+v %v", cfg, err)
	}
	if k, err := ParseKey(cfg.PublicKey); err != nil || !k.Equal(pub) {
		t.Fatalf("public key %q", cfg.PublicKey)
	}
	node := "12D3KooWNodeXYZ123"
	key, link := c.Begin(node)
	if strings.Contains(link, key) {
		t.Fatal("the link carries the poll key itself")
	}
	h := hashToken(key)

	// Before the browser comes back, a poll says "not yet".
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	if _, err := c.Wait(short, key, 50*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("early poll: %v", err)
	}
	cancel()

	code, body := get(link)
	if code != 200 || !strings.Contains(body, ShortNode(node)) || !strings.Contains(body, "state="+h) ||
		!strings.Contains(body, "/login/oauth/authorize") || !strings.Contains(body, url.QueryEscape("https://pass.example/v1/callback")) {
		t.Fatalf("start page %d: %s", code, body)
	}
	// The same hash with another node is refused: a link cannot be re-aimed.
	if code, _ := get(srv.URL + "/v1/start?h=" + h + "&node=other"); code != 400 {
		t.Fatalf("re-aimed link: %d", code)
	}
	if code, _ := get(srv.URL + "/v1/callback?state=" + strings.Repeat("0", 64) + "&code=code-7-400"); code != 400 {
		t.Fatalf("unknown state: %d", code)
	}
	if code, body := get(srv.URL + "/v1/callback?state=" + h + "&code=code-7-400"); code != 200 || !strings.Contains(body, "Signed in") {
		t.Fatalf("callback %d: %s", code, body)
	}
	s, err := c.Wait(ctx, key, 50*time.Millisecond)
	if err != nil || s.Pass.Verify(node, time.Now(), []ed25519.PublicKey{pub}) != nil || s.Renew == "" {
		t.Fatalf("collected %+v %v", s, err)
	}
	// Collected once only.
	short, cancel = context.WithTimeout(ctx, 300*time.Millisecond)
	if _, err := c.Wait(short, key, 50*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second collect: %v", err)
	}
	cancel()
	var ie *IssuerError

	path := filepath.Join(t.TempDir(), FileName)
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("pass file mode %v", st.Mode())
	}
	got, err := Load(path)
	if err != nil || got.Pass != s.Pass || got.Issuer != srv.URL {
		t.Fatalf("load %+v %v", got, err)
	}
	if err := c.Renew(ctx, got, "nodeB"); err != nil || got.Pass.Verify("nodeB", time.Now(), []ed25519.PublicKey{pub}) != nil {
		t.Fatalf("renew %+v %v", got.Pass, err)
	}
	got.Renew = "wrong"
	if err := c.Renew(ctx, got, "nodeB"); !errors.As(err, &ie) || ie.Status != 401 {
		t.Fatalf("wrong renew token: %v", err)
	}

	// A too-young account: the page says why, and so does the CLI.
	key2, link2 := c.Begin(node)
	get(link2)
	if code, body := get(srv.URL + "/v1/callback?state=" + hashToken(key2) + "&code=code-8-10"); code != 403 || !strings.Contains(body, "too new") {
		t.Fatalf("young account page %d: %s", code, body)
	}
	if _, err := c.Wait(ctx, key2, 50*time.Millisecond); !errors.As(err, &ie) || ie.Status != 403 || !strings.Contains(ie.Msg, "too new") {
		t.Fatalf("young account poll: %v", err)
	}
	if s, err := Load(filepath.Join(t.TempDir(), "none.json")); s != nil || err != nil {
		t.Fatalf("missing file: %v %v", s, err)
	}
}
