package ghpass

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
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

// Client talks to GitHub and to an issuer.
type Client struct {
	Issuer string       // base URL of the issuer
	GitHub string       // https://github.com, or a test server
	HTTP   *http.Client //
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (c *Client) github() string {
	if c.GitHub != "" {
		return c.GitHub
	}
	return "https://github.com"
}

// Config asks the issuer which GitHub app to sign in with.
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

// DeviceCode is GitHub's answer to the first step of the device flow.
type DeviceCode struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

func (c *Client) postForm(ctx context.Context, u string, v url.Values, out any) error {
	req, _ := http.NewRequestWithContext(ctx, "POST", u, strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("github: %s", resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(out)
}

// StartDevice begins GitHub's device flow. No scope is asked for: the issuer
// reads only the public profile (id, account age).
func (c *Client) StartDevice(ctx context.Context, clientID string) (DeviceCode, error) {
	var dc DeviceCode
	err := c.postForm(ctx, c.github()+"/login/device/code", url.Values{"client_id": {clientID}}, &dc)
	if err == nil && dc.DeviceCode == "" {
		err = errors.New("github returned no device code")
	}
	return dc, err
}

// WaitDevice polls until the user has entered the code, and returns the
// GitHub token. The token goes to the issuer once and is not kept.
func (c *Client) WaitDevice(ctx context.Context, clientID string, dc DeviceCode) (string, error) {
	interval := time.Duration(max(dc.Interval, 1)) * time.Second
	deadline := time.Now().Add(time.Duration(max(dc.ExpiresIn, 60)) * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(interval):
		}
		var r struct {
			AccessToken string `json:"access_token"`
			Error       string `json:"error"`
			Interval    int    `json:"interval"`
		}
		err := c.postForm(ctx, c.github()+"/login/oauth/access_token", url.Values{
			"client_id": {clientID}, "device_code": {dc.DeviceCode},
			"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}}, &r)
		if err != nil {
			return "", err
		}
		switch r.Error {
		case "":
			if r.AccessToken != "" {
				return r.AccessToken, nil
			}
		case "authorization_pending":
		case "slow_down":
			interval = time.Duration(max(r.Interval, int(interval/time.Second)+5)) * time.Second
		default:
			return "", fmt.Errorf("github: %s", r.Error)
		}
	}
	return "", errors.New("the code expired before it was entered")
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

// Login trades a GitHub token for a pass for node.
func (c *Client) Login(ctx context.Context, token, node string) (*Saved, error) {
	out, err := c.call(ctx, "/v1/login", LoginRequest{GitHubToken: token, Node: node})
	if err != nil {
		return nil, err
	}
	return &Saved{Issuer: c.Issuer, Pass: *out.Pass, Renew: out.Renew}, nil
}

// Renew replaces s.Pass with a fresh pass for node.
func (c *Client) Renew(ctx context.Context, s *Saved, node string) error {
	out, err := c.call(ctx, "/v1/renew", RenewRequest{Renew: s.Renew, Node: node})
	if err != nil {
		return err
	}
	s.Pass = *out.Pass
	return nil
}
