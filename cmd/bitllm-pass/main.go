// Command bitllm-pass is the GitHub pass issuer: it checks a GitHub sign-in
// and signs short-lived passes that --verified-only servers accept.
//
//	bitllm-pass keygen KEYFILE          make an issuer key; prints the public key for ghpass.IssuerKeys
//	bitllm-pass serve [flags]           run the issuer (behind TLS: a tunnel or a proxy)
//
// Ban an account by adding its Sub (servers log it) to the --banned file: no
// new pass is signed for it, and its last one runs out within --ttl.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bitllm-org/bitllm/internal/ghpass"
	"github.com/bitllm-org/bitllm/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: bitllm-pass keygen KEYFILE | serve [flags]")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "keygen":
		if len(os.Args) != 3 {
			log.Fatal("usage: bitllm-pass keygen KEYFILE")
		}
		keygen(os.Args[2])
	case "serve":
		serve(os.Args[2:])
	default:
		log.Fatalf("unknown command %q", os.Args[1])
	}
}

// keygen writes a seed and a secret, hex, one per line.
func keygen(path string) {
	if _, err := os.Stat(path); err == nil {
		log.Fatalf("%s exists; not overwriting an issuer key", path)
	}
	seed, secret := make([]byte, ed25519.SeedSize), make([]byte, 32)
	rand.Read(seed)
	rand.Read(secret)
	if err := store.WriteFile(path, []byte(hex.EncodeToString(seed)+"\n"+hex.EncodeToString(secret)+"\n"), 0o600); err != nil {
		log.Fatal(err)
	}
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	fmt.Println(base64.StdEncoding.EncodeToString(pub))
}

func loadKey(path string) (ed25519.PrivateKey, []byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	lines := strings.Fields(string(b))
	if len(lines) != 2 {
		return nil, nil, errors.New("key file: want two hex lines (seed, secret)")
	}
	seed, err1 := hex.DecodeString(lines[0])
	secret, err2 := hex.DecodeString(lines[1])
	if err1 != nil || err2 != nil || len(seed) != ed25519.SeedSize {
		return nil, nil, errors.New("key file: bad hex")
	}
	return ed25519.NewKeyFromSeed(seed), secret, nil
}

func serve(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := fs.String("listen", "127.0.0.1:8790", "HTTP address (put TLS in front)")
	keyFile := fs.String("key", "issuer.key", "issuer key file from keygen")
	clientID := fs.String("github-client-id", os.Getenv("GITHUB_CLIENT_ID"), "GitHub OAuth app client id (default $GITHUB_CLIENT_ID)")
	publicURL := fs.String("public-url", "https://pass.bitllm.org", "where browsers reach this issuer; the OAuth app's callback URL is this plus /v1/callback")
	minAge := fs.Int("min-age-days", 90, "youngest GitHub account that gets a pass, in days")
	ttl := fs.Duration("ttl", 24*time.Hour, "how long a pass lasts; a ban takes effect within it (at most 48h)")
	nodes := fs.Int("nodes-per-day", 5, "most distinct node ids one GitHub account may hold passes for in 24 h")
	storePath := fs.String("store", "issuer-accounts.json", "account store")
	banned := fs.String("banned", "banned.txt", "file of banned Subs, one per line, # comments; read again when it changes")
	fs.Parse(args)

	if *clientID == "" || os.Getenv("GITHUB_CLIENT_SECRET") == "" {
		log.Fatal("need --github-client-id (or $GITHUB_CLIENT_ID) and $GITHUB_CLIENT_SECRET")
	}
	key, secret, err := loadKey(*keyFile)
	if err != nil {
		log.Fatal(err)
	}
	is, err := ghpass.NewIssuer(ghpass.IssuerConfig{Key: key, Secret: secret, ClientID: *clientID,
		ClientSecret: os.Getenv("GITHUB_CLIENT_SECRET"), PublicURL: strings.TrimRight(*publicURL, "/"),
		MinAge: time.Duration(*minAge) * 24 * time.Hour, TTL: *ttl, NodesPerDay: *nodes,
		StorePath: *storePath, BannedPath: *banned})
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: *listen, Handler: is.Handler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	log.Printf("issuer key %s on %s", base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)), *listen)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	if err := is.Close(); err != nil {
		log.Printf("save store: %v", err)
	}
}
