package ghpass

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/bitllm-org/bitllm/internal/store"
)

// Saved is what a node keeps in its data directory: the current pass and the
// token that renews it.
type Saved struct {
	Issuer string `json:"issuer"`
	Pass   Pass   `json:"pass"`
	Renew  string `json:"renew"`
}

// FileName is the pass file in the data directory.
const FileName = "github-pass.json"

// Load reads a saved pass. A missing file is (nil, nil).
func Load(path string) (*Saved, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s Saved
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &s, nil
}

// Save writes s to path, readable by its owner only: the renew token is a secret.
func (s *Saved) Save(path string) error {
	b, _ := json.MarshalIndent(s, "", "  ")
	return store.WriteFile(path, b, 0o600)
}

// Client talks to an issuer.
type Client struct {
	Issuer string       // base URL of the issuer
	HTTP   *http.Client //
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// Config asks the issuer for its public key and minimum account age.
func (c *Client) Config(ctx context.Context) (Config, error) {
	var cfg Config
	req, _ := http.NewRequestWithContext(ctx, "GET", c.Issuer+"/v1/config", nil)
	resp, err := c.http().Do(req)
	if err != nil {
		return cfg, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return cfg, fmt.Errorf("issuer %s: %s", c.Issuer, resp.Status)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&cfg)
	return cfg, err
}

// Begin starts a browser sign-in for node. It returns the poll key, which
// stays on this machine, and the URL to open, which carries only its hash.
func (c *Client) Begin(node string) (key, link string) {
	key = rand.Text()
	q := url.Values{"h": {hashToken(key)}, "node": {node}}
	return key, c.Issuer + "/v1/start?" + q.Encode()
}

// Wait polls until the sign-in that Begin started is done, then returns the
// pass. It gives up after the issuer forgets the sign-in (15 min).
func (c *Client) Wait(ctx context.Context, key string, every time.Duration) (*Saved, error) {
	for {
		b, _ := json.Marshal(map[string]string{"key": key})
		req, _ := http.NewRequestWithContext(ctx, "POST", c.Issuer+"/v1/poll", bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.http().Do(req)
		if err == nil {
			var out Response
			json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out)
			resp.Body.Close()
			switch {
			case resp.StatusCode == 200 && out.Pass != nil:
				return &Saved{Issuer: c.Issuer, Pass: *out.Pass, Renew: out.Renew}, nil
			case resp.StatusCode != 202:
				msg := out.Error
				if msg == "" {
					msg = resp.Status
				}
				return nil, &IssuerError{Status: resp.StatusCode, Msg: msg}
			}
		}
		// A network error is retried: the person may still be in the browser.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(every):
		}
	}
}

func (c *Client) call(ctx context.Context, path string, in any) (Response, error) {
	var out Response
	b, _ := json.Marshal(in)
	req, _ := http.NewRequestWithContext(ctx, "POST", c.Issuer+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http().Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&out)
	if resp.StatusCode != 200 || out.Pass == nil {
		msg := out.Error
		if msg == "" {
			msg = resp.Status
		}
		return out, &IssuerError{Status: resp.StatusCode, Msg: msg}
	}
	return out, nil
}

// IssuerError is a refusal from the issuer.
type IssuerError struct {
	Status int
	Msg    string
}

func (e *IssuerError) Error() string { return "pass issuer: " + e.Msg }

// Renew replaces s.Pass with a fresh pass for node.
func (c *Client) Renew(ctx context.Context, s *Saved, node string) error {
	out, err := c.call(ctx, "/v1/renew", RenewRequest{Renew: s.Renew, Node: node})
	if err != nil {
		return err
	}
	s.Pass = *out.Pass
	return nil
}
