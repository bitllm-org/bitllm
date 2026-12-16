package ghpass

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/bitllm-org/bitllm/internal/store"
)

// IssuerConfig is how a pass issuer runs.
type IssuerConfig struct {
	Key          ed25519.PrivateKey
	Secret       []byte        // keys Sub: without it nobody can tell which GitHub account a Sub is
	ClientID     string        // the GitHub OAuth app people sign in with
	ClientSecret string        // its secret: the code GitHub returns is traded here, never on a client
	PublicURL    string        // where browsers reach this issuer, e.g. https://pass.bitllm.org; the app's callback is PublicURL + "/v1/callback"
	GitHubWeb    string        // https://github.com, or a test server
	MinAge       time.Duration // youngest GitHub account that gets a pass
	TTL          time.Duration // how long a pass lasts; a ban takes effect within it
	NodesPerDay  int           // most distinct node ids one account may hold passes for in 24 h
	StorePath    string        // accounts and renew tokens
	BannedPath   string        // one Sub per line; read again whenever it changes
	GitHubAPI    string        // https://api.github.com, or a test server
	HTTP         *http.Client
	MaxAccounts  int // bound on the store
	LoginsPerDay int // most logins per account per day, so one token cannot mint renew tokens in a loop
}

type record struct {
	Renew   string           `json:"renew"`   // sha256 hex of the current renew token
	Nodes   map[string]int64 `json:"nodes"`   // node id -> last pass issued, unix
	Logins  []int64          `json:"logins"`  // recent logins, unix
	Created int64            `json:"created"` // first login, unix
}

// Issuer signs passes for GitHub accounts it has checked.
type Issuer struct {
	cfg  IssuerConfig
	mu   sync.Mutex
	recs map[string]*record // by Sub
	byRT map[string]string  // renew hash -> Sub
	save *store.Debounced

	webMu   sync.Mutex
	logins  map[string]*webLogin // by hash of the client's poll key
	webSeen time.Time            // last sweep of expired logins

	banMu    sync.Mutex
	banned   map[string]bool
	banStamp time.Time
}

// NewIssuer loads the store at cfg.StorePath.
func NewIssuer(cfg IssuerConfig) (*Issuer, error) {
	if cfg.GitHubWeb == "" {
		cfg.GitHubWeb = "https://github.com"
	}
	if cfg.GitHubAPI == "" {
		cfg.GitHubAPI = "https://api.github.com"
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 15 * time.Second}
	}
	if cfg.TTL <= 0 || cfg.TTL > MaxTTL {
		cfg.TTL = 24 * time.Hour
	}
	if cfg.NodesPerDay <= 0 {
		cfg.NodesPerDay = 5
	}
	if cfg.MaxAccounts <= 0 {
		cfg.MaxAccounts = 200000
	}
	if cfg.LoginsPerDay <= 0 {
		cfg.LoginsPerDay = 10
	}
	if len(cfg.Secret) < 16 {
		return nil, errors.New("issuer secret must be at least 16 bytes")
	}
	is := &Issuer{cfg: cfg, recs: map[string]*record{}, byRT: map[string]string{}, logins: map[string]*webLogin{}}
	if b, err := os.ReadFile(cfg.StorePath); err == nil {
		if err := json.Unmarshal(b, &is.recs); err != nil {
			return nil, fmt.Errorf("store %s: %w", cfg.StorePath, err)
		}
		for sub, r := range is.recs {
			if r.Renew != "" {
				is.byRT[r.Renew] = sub
			}
		}
	}
	is.save = store.NewDebounced(cfg.StorePath, 0o600, 0, is.snapshot)
	return is, nil
}

func (is *Issuer) snapshot() ([]byte, error) {
	is.mu.Lock()
	defer is.mu.Unlock()
	return json.Marshal(is.recs)
}

// Close writes the store.
func (is *Issuer) Close() error { return is.save.Close() }

// Sub is the opaque id of a GitHub account.
func (is *Issuer) Sub(githubID int64) string {
	m := hmac.New(sha256.New, is.cfg.Secret)
	fmt.Fprintf(m, "github:%d", githubID)
	return hex.EncodeToString(m.Sum(nil))[:SubLen]
}

// isBanned reads the ban file again when its modification time changes.
func (is *Issuer) isBanned(sub string) bool {
	if is.cfg.BannedPath == "" {
		return false
	}
	is.banMu.Lock()
	defer is.banMu.Unlock()
	if st, err := os.Stat(is.cfg.BannedPath); err == nil && !st.ModTime().Equal(is.banStamp) {
		if f, err := os.Open(is.cfg.BannedPath); err == nil {
			m := map[string]bool{}
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				if s := strings.TrimSpace(strings.SplitN(sc.Text(), "#", 2)[0]); s != "" {
					m[s] = true
				}
			}
			f.Close()
			is.banned, is.banStamp = m, st.ModTime()
		}
	}
	return is.banned[sub]
}

type ghUser struct {
	ID        int64     `json:"id"`
	Type      string    `json:"type"`
	CreatedAt time.Time `json:"created_at"`
}

// checkGitHub asks GitHub whose token this is. The token is used once and
// never stored.
func (is *Issuer) checkGitHub(ctx context.Context, token string) (ghUser, error) {
	var u ghUser
	req, _ := http.NewRequestWithContext(ctx, "GET", is.cfg.GitHubAPI+"/user", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := is.cfg.HTTP.Do(req)
	if err != nil {
		return u, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return u, fmt.Errorf("github said %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&u); err != nil {
		return u, err
	}
	if u.ID <= 0 {
		return u, errors.New("github returned no user")
	}
	return u, nil
}

// httpError is a refusal the client is shown as is.
type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return e.msg }

func refuse(code int, format string, a ...any) error {
	return &httpError{code, fmt.Sprintf(format, a...)}
}

// Login checks a GitHub token and returns a pass for node and a renew token.
func (is *Issuer) Login(ctx context.Context, token, node string, now time.Time) (Pass, string, error) {
	if token == "" || len(token) > 512 || node == "" || len(node) > maxNode {
		return Pass{}, "", refuse(400, "need github_token and node")
	}
	u, err := is.checkGitHub(ctx, token)
	if err != nil {
		return Pass{}, "", refuse(401, "GitHub did not accept the sign-in: %v", err)
	}
	if u.Type != "" && u.Type != "User" {
		return Pass{}, "", refuse(403, "sign in with a personal GitHub account")
	}
	if age := now.Sub(u.CreatedAt); age < is.cfg.MinAge {
		days := int(is.cfg.MinAge.Hours()/24) - int(age.Hours()/24)
		return Pass{}, "", refuse(403, "this GitHub account is too new; it can get a pass in %d days", max(days, 1))
	}
	sub := is.Sub(u.ID)
	if is.isBanned(sub) {
		return Pass{}, "", refuse(403, "this GitHub account is banned from BitLLM passes")
	}
	rt := rand.Text()
	is.mu.Lock()
	defer is.mu.Unlock()
	r := is.recs[sub]
	if r == nil {
		if len(is.recs) >= is.cfg.MaxAccounts {
			return Pass{}, "", refuse(503, "the issuer is full; try later")
		}
		r = &record{Nodes: map[string]int64{}, Created: now.Unix()}
		is.recs[sub] = r
	}
	day := now.Add(-24 * time.Hour).Unix()
	logins := r.Logins[:0]
	for _, t := range r.Logins {
		if t > day {
			logins = append(logins, t)
		}
	}
	if len(logins) >= is.cfg.LoginsPerDay {
		r.Logins = logins
		return Pass{}, "", refuse(429, "too many sign-ins for this GitHub account today")
	}
	r.Logins = append(logins, now.Unix())
	p, err := is.issueLocked(sub, r, node, now)
	if err != nil {
		return Pass{}, "", err
	}
	delete(is.byRT, r.Renew) // one live renew token per account: a new sign-in ends the old one
	r.Renew = hashToken(rt)
	is.byRT[r.Renew] = sub
	is.save.Mark()
	return p, rt, nil
}

// Renew returns a fresh pass for node to whoever holds a renew token.
func (is *Issuer) Renew(renew, node string, now time.Time) (Pass, error) {
	if renew == "" || len(renew) > 128 || node == "" || len(node) > maxNode {
		return Pass{}, refuse(400, "need renew and node")
	}
	is.mu.Lock()
	sub, ok := is.byRT[hashToken(renew)]
	is.mu.Unlock()
	if !ok {
		return Pass{}, refuse(401, "unknown renew token; run `bitllm verify` again")
	}
	if is.isBanned(sub) {
		return Pass{}, refuse(403, "this GitHub account is banned from BitLLM passes")
	}
	is.mu.Lock()
	defer is.mu.Unlock()
	r := is.recs[sub]
	if r == nil {
		return Pass{}, refuse(401, "unknown renew token; run `bitllm verify` again")
	}
	p, err := is.issueLocked(sub, r, node, now)
	if err == nil {
		is.save.Mark()
	}
	return p, err
}

// issueLocked signs a pass, holding the account to NodesPerDay distinct node
// ids in 24 h.
func (is *Issuer) issueLocked(sub string, r *record, node string, now time.Time) (Pass, error) {
	day := now.Add(-24 * time.Hour).Unix()
	for n, t := range r.Nodes {
		if t <= day {
			delete(r.Nodes, n)
		}
	}
	if _, known := r.Nodes[node]; !known && len(r.Nodes) >= is.cfg.NodesPerDay {
		return Pass{}, refuse(429, "this GitHub account already has passes for %d nodes today", is.cfg.NodesPerDay)
	}
	r.Nodes[node] = now.Unix()
	return Sign(is.cfg.Key, Pass{Node: node, Sub: sub, Exp: now.Add(is.cfg.TTL).Unix()}), nil
}

func hashToken(t string) string {
	h := sha256.Sum256([]byte(t))
	return hex.EncodeToString(h[:])
}

// RenewRequest and Response are the issuer's JSON API.
type RenewRequest struct {
	Renew string `json:"renew"`
	Node  string `json:"node"`
}

type Response struct {
	Pass  *Pass  `json:"pass,omitempty"`
	Renew string `json:"renew,omitempty"`
	Error string `json:"error,omitempty"`
}

// Config is what GET /v1/config tells a client.
type Config struct {
	MinAgeDays int    `json:"min_age_days"`
	PublicKey  string `json:"public_key"`
}

// Handler serves the issuer API.
func (is *Issuer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/config", func(w http.ResponseWriter, r *http.Request) {
		pub := is.cfg.Key.Public().(ed25519.PublicKey)
		writeJSON(w, 200, Config{MinAgeDays: int(is.cfg.MinAge.Hours() / 24), PublicKey: encodeKey(pub)})
	})
	mux.HandleFunc("GET /v1/start", is.webStart)
	mux.HandleFunc("GET /v1/callback", is.webCallback)
	mux.HandleFunc("POST /v1/poll", is.webPoll)
	mux.HandleFunc("POST /v1/renew", func(w http.ResponseWriter, r *http.Request) {
		var req RenewRequest
		if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req) != nil {
			writeJSON(w, 400, Response{Error: "bad json"})
			return
		}
		p, err := is.Renew(req.Renew, req.Node, time.Now())
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, 200, Response{Pass: &p})
	})
	return mux
}

func writeErr(w http.ResponseWriter, err error) {
	var he *httpError
	if errors.As(err, &he) {
		writeJSON(w, he.code, Response{Error: he.msg})
		return
	}
	log.Printf("issuer: %v", err)
	writeJSON(w, 500, Response{Error: "internal error"})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func encodeKey(k ed25519.PublicKey) string { return base64.StdEncoding.EncodeToString(k) }
