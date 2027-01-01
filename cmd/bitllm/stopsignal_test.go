package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/bitllm-org/bitllm/internal/account"
	"github.com/bitllm-org/bitllm/internal/node"
	"github.com/libp2p/go-libp2p/core/peer"
)

func deadAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

var zeroCode = inviteCodePrefix + hex.EncodeToString(make([]byte, 16))

// A SIGTERM sent right after node.lock appears must end the process, one way or
// the other. Alive 8 s later: the signal was swallowed.
func TestStopSignalAtTheLockIsNotLost(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip()
	}
	const runs = 48
	var mu sync.Mutex
	lost, clean, killed := 0, 0, 0
	sem := make(chan struct{}, 6)
	var wg sync.WaitGroup
	for i := range runs {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			dir := t.TempDir()
			cmd := runMain(ctx, dir, nodeArgs(dir)...)
			var out syncBuffer
			cmd.Stdout, cmd.Stderr = &out, &out
			if err := cmd.Start(); err != nil {
				t.Error(err)
				return
			}
			for {
				if _, err := os.Lstat(filepath.Join(dir, "node.lock")); err == nil || ctx.Err() != nil {
					break
				}
			}
			for s := time.Now(); time.Since(s) < time.Duration(i%24)*10*time.Microsecond; {
			}
			cmd.Process.Signal(syscall.SIGTERM)
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				mu.Lock()
				if err == nil {
					clean++
				} else {
					killed++
				}
				mu.Unlock()
			case <-time.After(8 * time.Second):
				mu.Lock()
				lost++
				if lost == 1 {
					t.Logf("delay %d0us, runs on after SIGTERM: %s", i%24, out.String())
				}
				mu.Unlock()
				cmd.Process.Kill()
				<-done
			}
		}()
	}
	wg.Wait()
	t.Logf("clean %d, killed by the signal %d, lost %d of %d", clean, killed, lost, runs)
	if lost > 0 || killed > 0 {
		t.Errorf("of %d stop signals %d were lost and %d ended the process the hard way", runs, lost, killed)
	}
}

// Several commands at the same time are not taken for a running node.
func TestParallelLinksAreNotANode(t *testing.T) {
	dir := t.TempDir()
	dead := deadAddr(t)
	if _, err := node.LoadKey(filepath.Join(dir, "identity.key")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, _ := runMain(ctx, dir, "accept", zeroCode, "--data", dir, "--gateway", dead, "--wait", "0s").CombinedOutput()
			if bytes.Contains(out, []byte("a node is running on")) {
				t.Errorf("no node runs, but: %s", out)
			}
		}()
	}
	wg.Wait()
}

// The node stores the claim, then dies before it answers.
func TestLinkStoredButUnanswered(t *testing.T) {
	dir := t.TempDir()
	key, err := node.LoadKey(filepath.Join(dir, "identity.key"))
	if err != nil {
		t.Fatal(err)
	}
	self, _ := peer.IDFromPrivateKey(key)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/account/link" {
			var b struct {
				Owner, Name string
				Time        int64
				OwnerSig    string `json:"owner_sig"`
			}
			json.NewDecoder(r.Body).Decode(&b)
			c := account.Claim{Node: self.String(), Owner: b.Owner, Name: b.Name, Time: b.Time, OwnerSig: b.OwnerSig}
			if err := account.SignClaimAsNode(&c, key); err != nil {
				t.Error(err)
			}
			cs := account.OpenClaims(filepath.Join(dir, "claims.json"))
			cs.SetSelf(self.String())
			if !cs.Add(c) {
				t.Error("fake node: not stored")
			}
		}
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := runMain(ctx, t.TempDir(), "accept", zeroCode, "--data", dir, "--gateway", strings.TrimPrefix(srv.URL, "http://"), "--wait", "0s").CombinedOutput()
	c, ok := account.OpenClaims(filepath.Join(dir, "claims.json")).Get(self.String())
	if err != nil {
		t.Errorf("claims.json has the claim (%v, owner %s), but the command says %v: %s", ok, c.Owner, err, out)
	}
}

// claims.json cannot be written: the command must not say Linked.
func TestLinkNotSavedIsSaid(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "claims.json.tmp"), 0o700); err != nil { // stands for a full disk or a read-only directory
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	out, err := runMain(ctx, t.TempDir(), "accept", zeroCode, "--data", dir, "--gateway", deadAddr(t), "--wait", "0s").CombinedOutput()
	if _, e := os.Stat(filepath.Join(dir, "claims.json")); e != nil && err == nil {
		t.Errorf("nothing was saved, exit 0: %s", out)
	}
}
