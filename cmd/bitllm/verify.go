package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/bitllm-org/bitllm/internal/ghpass"
	"github.com/bitllm-org/bitllm/internal/node"
	"github.com/libp2p/go-libp2p/core/peer"
)

const verifyUsage = `bitllm verify: sign in with GitHub so servers that give away free
capacity (started with --verified-only) serve this node.

  bitllm verify            sign in with GitHub in the browser
  bitllm verify --no-browser   print the link instead (for a server over ssh)
  bitllm verify status     show this node's pass

The issuer sees your GitHub id and account age, nothing else, and asks GitHub
for no permissions. Servers see only an opaque id, never your GitHub name, and
only the servers that ask for a pass get it. The running node renews the pass
by itself.
`

func verifyCmd(args []string, home string) {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	data := fs.String("data", filepath.Join(home, ".bitllm"), "identity and ledger directory")
	issuer := fs.String("issuer", ghpass.DefaultIssuer, "pass issuer URL")
	noBrowser := fs.Bool("no-browser", false, "print the sign-in link instead of opening a browser")
	fs.Usage = func() { fmt.Fprint(os.Stderr, verifyUsage) }
	sub := "login"
	if len(args) > 0 && args[0] == "status" {
		sub, args = "status", args[1:]
	}
	fs.Parse(args)

	os.MkdirAll(*data, 0o700)
	key, err := node.LoadKey(filepath.Join(*data, "identity.key"))
	if err != nil {
		fail(err)
	}
	self, _ := peer.IDFromPrivateKey(key)
	path := filepath.Join(*data, ghpass.FileName)

	if sub == "status" {
		s, err := ghpass.Load(path)
		switch {
		case err != nil:
			fail(err)
		case s == nil:
			fmt.Println("no GitHub pass. Run: bitllm verify")
		case s.Pass.Node != self.String():
			fmt.Println("the pass is for another node id; the running node renews it for this one, or run: bitllm verify")
		default:
			exp := time.Unix(s.Pass.Exp, 0)
			state := "valid until " + exp.Format(time.RFC3339)
			if time.Now().After(exp) {
				state = "expired " + exp.Format(time.RFC3339) + " (the running node renews it; if this stays, run bitllm verify)"
			}
			fmt.Printf("GitHub pass for %s, account %s, %s\n", self, s.Pass.Sub, state)
		}
		return
	}

	ctx := context.Background()
	c := &ghpass.Client{Issuer: *issuer}
	cfg, err := c.Config(ctx)
	if err != nil {
		fail(fmt.Errorf("pass issuer %s: %w", *issuer, err))
	}
	pollKey, link := c.Begin(self.String())
	fmt.Printf("Sign in with GitHub in your browser. The page shows the code %s for this node.\n\n", ghpass.ShortNode(self.String()))
	if *noBrowser || openBrowser(link) != nil {
		fmt.Printf("Open this link (on any device):\n\n    %s\n\n", link)
	} else {
		fmt.Printf("If no browser opened, open this link (on any device):\n\n    %s\n\n", link)
	}
	if cfg.MinAgeDays > 0 {
		fmt.Printf("The GitHub account must be at least %d days old.\n", cfg.MinAgeDays)
	}
	fmt.Println("Waiting for the sign-in...")
	wctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	s, err := c.Wait(wctx, pollKey, 2*time.Second)
	if err != nil {
		fail(err)
	}
	if err := s.Save(path); err != nil {
		fail(err)
	}
	fmt.Printf("Verified. Pass for %s saved to %s, valid until %s.\n", self, path,
		time.Unix(s.Pass.Exp, 0).Format(time.RFC3339))
	fmt.Println("A running node picks it up within 10 minutes; restart it to use it now.")
}

// openBrowser opens link in the default browser.
func openBrowser(link string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", link)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", link)
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return errors.New("no display")
		}
		cmd = exec.Command("xdg-open", link)
	}
	return cmd.Start()
}
