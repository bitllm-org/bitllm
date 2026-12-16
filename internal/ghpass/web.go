package ghpass

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// The browser sign-in, the way `claude` or `gh auth login` do it:
//
//  1. `bitllm verify` makes a random poll key K and opens
//     PublicURL/v1/start?h=sha256(K)&node=<node id> in a browser (or prints it).
//  2. The page names the node, so a person can see it is theirs, and links to
//     GitHub's authorize page with state = h.
//  3. GitHub sends the browser back to /v1/callback. The issuer trades the code
//     for a token with its client secret, checks the account, and keeps the
//     pass under h.
//  4. The CLI polls /v1/poll with K and gets the pass and a renew token.
//
// Only the holder of K can collect the result; the URL carries only its hash.
// Nothing listens on the user's machine, so it works over ssh too.

// webLogin is one sign-in in progress.
type webLogin struct {
	node    string
	created time.Time
	done    bool
	resp    Response
	code    int
}

const (
	webTTL       = 15 * time.Minute
	maxWebLogins = 10000
)

// ShortNode is what the page and the terminal both show, so a person can tell
// the sign-in is for the node in front of them.
func ShortNode(node string) string {
	if len(node) > 6 {
		return node[len(node)-6:]
	}
	return node
}

var page = template.Must(template.New("p").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>BitLLM sign-in</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:32rem;margin:4rem auto;padding:0 1rem;color:#111}
code{font-size:1.4rem;letter-spacing:.1em;background:#eee;padding:.1rem .4rem}
a.b{display:inline-block;margin-top:1rem;padding:.6rem 1.2rem;background:#111;color:#fff;text-decoration:none}</style>
</head><body>
<h1>{{.Title}}</h1>
{{if .Node}}<p>This signs in the BitLLM node ending in <code>{{.Node}}</code>. Your terminal shows the same code.
Continue only if you just ran <b>bitllm verify</b> yourself.</p>
<p>BitLLM asks GitHub for no permissions. It reads your account id and age, and servers never see your GitHub name.</p>
<a class="b" href="{{.Link}}">Continue with GitHub</a>{{end}}
{{if .Msg}}<p>{{.Msg}}</p>{{end}}
</body></html>`))

type pageData struct {
	Title, Node, Msg string
	Link             template.URL
}

func showPage(w http.ResponseWriter, code int, d pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	w.Header().Set("X-Frame-Options", "DENY")
	w.WriteHeader(code)
	page.Execute(w, d)
}

func validHash(h string) bool {
	if len(h) != 64 {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil
}

// sweepLocked drops sign-ins older than webTTL, at most once a minute.
func (is *Issuer) sweepLocked(now time.Time) {
	if now.Sub(is.webSeen) < time.Minute {
		return
	}
	is.webSeen = now
	for h, l := range is.logins {
		if now.Sub(l.created) > webTTL {
			delete(is.logins, h)
		}
	}
}

func (is *Issuer) webStart(w http.ResponseWriter, r *http.Request) {
	h, node := r.URL.Query().Get("h"), r.URL.Query().Get("node")
	if !validHash(h) || node == "" || len(node) > maxNode {
		showPage(w, 400, pageData{Title: "Bad link", Msg: "Run bitllm verify again to get a new one."})
		return
	}
	now := time.Now()
	is.webMu.Lock()
	is.sweepLocked(now)
	l := is.logins[h]
	switch {
	case l == nil && len(is.logins) >= maxWebLogins:
		is.webMu.Unlock()
		showPage(w, 503, pageData{Title: "Busy", Msg: "Too many sign-ins right now. Try again in a few minutes."})
		return
	case l == nil:
		is.logins[h] = &webLogin{node: node, created: now}
	case l.node != node:
		is.webMu.Unlock()
		showPage(w, 400, pageData{Title: "Bad link", Msg: "Run bitllm verify again to get a new one."})
		return
	}
	is.webMu.Unlock()
	q := url.Values{"client_id": {is.cfg.ClientID}, "redirect_uri": {is.cfg.PublicURL + "/v1/callback"},
		"state": {h}, "allow_signup": {"false"}}
	showPage(w, 200, pageData{Title: "Sign in to BitLLM", Node: ShortNode(node),
		Link: template.URL(is.cfg.GitHubWeb + "/login/oauth/authorize?" + q.Encode())})
}

// exchange trades the code from GitHub's redirect for a token.
func (is *Issuer) exchange(ctx context.Context, code string) (string, error) {
	v := url.Values{"client_id": {is.cfg.ClientID}, "client_secret": {is.cfg.ClientSecret}, "code": {code},
		"redirect_uri": {is.cfg.PublicURL + "/v1/callback"}}
	req, _ := http.NewRequestWithContext(ctx, "POST", is.cfg.GitHubWeb+"/login/oauth/access_token", strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := is.cfg.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out); err != nil {
		return "", err
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("github: %s", out.Error)
	}
	return out.AccessToken, nil
}

func (is *Issuer) webCallback(w http.ResponseWriter, r *http.Request) {
	h, code := r.URL.Query().Get("state"), r.URL.Query().Get("code")
	is.webMu.Lock()
	l := is.logins[h]
	if l != nil && (l.done || time.Since(l.created) > webTTL) {
		l = nil
	}
	is.webMu.Unlock()
	if l == nil || code == "" || len(code) > 256 {
		showPage(w, 400, pageData{Title: "Sign-in expired", Msg: "Run bitllm verify again."})
		return
	}
	finish := func(status int, resp Response) {
		is.webMu.Lock()
		l.done, l.code, l.resp = true, status, resp
		is.webMu.Unlock()
	}
	token, err := is.exchange(r.Context(), code)
	if err != nil {
		finish(401, Response{Error: "GitHub did not accept the sign-in"})
		showPage(w, 401, pageData{Title: "GitHub did not accept the sign-in", Msg: "Run bitllm verify again."})
		return
	}
	p, rt, err := is.Login(r.Context(), token, l.node, time.Now())
	if err != nil {
		he, _ := err.(*httpError)
		if he == nil {
			he = &httpError{500, "internal error"}
		}
		finish(he.code, Response{Error: he.msg})
		showPage(w, he.code, pageData{Title: "No pass", Msg: he.msg})
		return
	}
	log.Printf("login sub=%s node=%s", p.Sub, p.Node)
	finish(200, Response{Pass: &p, Renew: rt})
	showPage(w, 200, pageData{Title: "Signed in", Msg: "You can close this tab and go back to the terminal."})
}

func (is *Issuer) webPoll(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key string `json:"key"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req) != nil || req.Key == "" || len(req.Key) > 128 {
		writeJSON(w, 400, Response{Error: "bad json"})
		return
	}
	h := hashToken(req.Key)
	is.webMu.Lock()
	l := is.logins[h]
	if l != nil && time.Since(l.created) > webTTL {
		is.webMu.Unlock()
		writeJSON(w, 404, Response{Error: "the sign-in expired; run bitllm verify again"})
		return
	}
	// Unknown is "not yet": the CLI starts polling before the browser has
	// opened the start page. It gives up after webTTL by itself.
	if l == nil || !l.done {
		is.webMu.Unlock()
		writeJSON(w, 202, Response{})
		return
	}
	delete(is.logins, h) // the renew token is handed out once
	is.webMu.Unlock()
	writeJSON(w, l.code, l.resp)
}
