// bitllm: a peer-to-peer network of local LLMs. Every node is the same
// program: it can share an OpenAI-compatible server with the network and it
// runs a local gateway that answers from any peer. No coordinator.
//
//	bitllm --upstream http://localhost:8080/v1 --bootstrap /ip4/.../p2p/12D3...
//	curl localhost:7778/v1/models
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bitllm-org/bitllm/internal/aci"
	"github.com/bitllm-org/bitllm/internal/models"
	"github.com/bitllm-org/bitllm/internal/netmap"
	"github.com/bitllm-org/bitllm/internal/node"
	"github.com/bitllm-org/bitllm/internal/protocol"
	"github.com/bitllm-org/bitllm/internal/tui"
	"github.com/bitllm-org/bitllm/internal/update"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

// DefaultBootstrap is used when no --bootstrap is given. The /dnsaddr/ name
// is the seed list: every TXT record at _dnsaddr.bootstrap.bitllm.org names
// an independent seed, so hosts can be added or retired without a release.
// The literals are two of those seeds by address, for a network where the name
// does not resolve. An address that is out of date fails to dial and nothing
// more, since the peer id is checked. See docs/bootstrap.md.
var DefaultBootstrap = []string{
	"/dnsaddr/bootstrap.bitllm.org",
	"/ip4/141.148.22.236/tcp/4001/p2p/12D3KooWGU5ZQ8aBeqFsSFXJDPYjuDNdBnf9Cw92kuUwxkLG4RCM",
	"/ip4/141.148.22.236/udp/4001/quic-v1/p2p/12D3KooWGU5ZQ8aBeqFsSFXJDPYjuDNdBnf9Cw92kuUwxkLG4RCM",
	"/ip4/129.159.175.196/tcp/4001/p2p/12D3KooWMkyxB4JrvQx2tubVKNit7UTuc8uJysTR8cXtvg5krX1d",
	"/ip4/129.159.175.196/udp/4001/quic-v1/p2p/12D3KooWMkyxB4JrvQx2tubVKNit7UTuc8uJysTR8cXtvg5krX1d",
}

// DefaultRoots are the accounts at the top of the invite tree (zengjiajun.eth).
// With none, membership is off and every node is treated as a member.
var DefaultRoots = []string{"0xf3f527b70af6012f328d3ede7fcd3f5f3ca6cba2"}

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(s string) error { *l = append(*l, s); return nil }

// joinAddrs picks the addresses another machine can try: public addresses
// first, then the best LAN one, one per IP and at most two. A join code is
// for a person to copy, not a dump of every interface the node listens on.
func joinAddrs(addrs []string) []string {
	var public4, public6 []string
	bestLAN, bestRank := "", 4
	seen := map[string]bool{}
	for _, a := range addrs {
		m, err := ma.NewMultiaddr(a)
		if err != nil {
			continue
		}
		s, ipErr := ipOf(m)
		key := s
		if ipErr != nil {
			key = a // a hostname has no IP to dedupe on
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if ipErr != nil {
			// A DNS address was announced on purpose (a hostname, or a tunnel
			// in front of this node), so it is public by definition.
			switch {
			case hasProto(m, ma.P_DNS4):
				if len(public4) < 2 {
					public4 = append(public4, a)
				}
			case hasProto(m, ma.P_DNS6):
				if len(public6) < 2 {
					public6 = append(public6, a)
				}
			}
			continue
		}
		ip := net.ParseIP(s)
		if ip == nil {
			continue
		}
		switch {
		case dialable(ip) && ip.To4() != nil:
			if len(public4) < 2 {
				public4 = append(public4, a)
			}
		case dialable(ip):
			if len(public6) < 2 {
				public6 = append(public6, a)
			}
		case lanUsable(ip):
			// Prefer a home LAN over a container bridge: 192.168, then 10,
			// then the 172.16/12 range Docker picks from.
			if r := lanRank(ip); r < bestRank {
				bestRank, bestLAN = r, a
			}
		}
	}
	// IPv4 first: a public IPv6 is often blocked by the home router, while a
	// public IPv4 almost always works.
	if out := append(public4, public6...); len(out) > 0 {
		if len(out) > 2 {
			out = out[:2]
		}
		return out
	}
	if bestLAN != "" {
		return []string{bestLAN}
	}
	return nil
}

// ipOf is the IP component of a /ip4/ or /ip6/ multiaddr.
func ipOf(m ma.Multiaddr) (string, error) {
	if v, err := m.ValueForProtocol(ma.P_IP4); err == nil {
		return v, nil
	}
	return m.ValueForProtocol(ma.P_IP6)
}

func hasProto(m ma.Multiaddr, p int) bool {
	_, err := m.ValueForProtocol(p)
	return err == nil
}

// dialable: a stranger could try this address. CGNAT (100.64.0.0/10) looks
// public but cannot be reached from outside.
func dialable(ip net.IP) bool {
	return !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsLinkLocalUnicast() &&
		!ip.IsPrivate() && !cgnat(ip)
}

func lanUsable(ip net.IP) bool {
	return !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsLinkLocalUnicast() && !cgnat(ip)
}

func cgnat(ip net.IP) bool {
	v4 := ip.To4()
	return v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127
}

func lanRank(ip net.IP) int {
	v4 := ip.To4()
	switch {
	case v4 == nil:
		return 2 // IPv6 ULA: works on the LAN, but less often shared
	case v4[0] == 192 && v4[1] == 168:
		return 0
	case v4[0] == 10:
		return 1
	default:
		return 3
	}
}

// gatewayExposed reports whether a --gateway address listens beyond this
// machine. An empty host means every interface, and a name other than
// localhost may resolve to anything.
func gatewayExposed(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = strings.Trim(addr, "[]")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return !ip.IsLoopback()
	}
	return !strings.EqualFold(host, "localhost")
}

// concurrencyWarning is for values announces cannot carry: peers drop this
// node's announces, so the flag is worth a warning, and never a failed start: a
// self-updated node that exits at startup comes back and exits again.
func concurrencyWarning(c int) string {
	if c >= 1 && c <= 256 {
		return ""
	}
	return fmt.Sprintf("WARNING: --concurrency %d is outside 1 to 256; peers will ignore this node's announces", c)
}

// logJoinCode says how another machine can join this node.
func logJoinCode(logf func(string, ...any), addrs []string) {
	codes := joinAddrs(addrs)
	if len(codes) == 0 {
		return
	}
	logf("another machine joins it with: bitllm --bootstrap %s", codes[0])
	for _, a := range codes[1:] {
		logf("or with another address: bitllm --bootstrap %s", a)
	}
}

// joinCodeAfter logs the join code once, if no seed has connected after wait.
// Seeds resolve to something by default, so an empty list says little: a node
// cut off from all of them is the one that needs another way in.
func joinCodeAfter(ctx context.Context, wait time.Duration, connected func() bool, addrs func() []string, logf func(string, ...any)) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(wait):
	}
	if connected() {
		return
	}
	logf("no seed connected after %v; still trying, and this node is on its own until one answers", wait)
	logJoinCode(logf, addrs())
}

// signals turns the process's signals into a shutdown. Before the node serves,
// the first signal cancels the start. After that it runs stop, and a second
// signal exits at once, whatever stop is waiting for.
type signals struct {
	cancel context.CancelFunc
	exit   func(int)

	mu    sync.Mutex
	stop  func()
	fired bool
}

func (s *signals) watch(c <-chan os.Signal) {
	<-c
	go func() {
		<-c
		log.Printf("second signal: exiting now")
		s.exit(130)
	}()
	s.mu.Lock()
	s.fired = true
	stop := s.stop
	s.mu.Unlock()
	if stop == nil {
		s.cancel()
		return
	}
	stop()
}

// serving hands over the shutdown to run from now on. It returns false if a
// signal came first, and then the caller should just return.
func (s *signals) serving(stop func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stop = stop
	return !s.fired
}

// lockWait is longer than a node takes to stop.
var lockWait = node.Drain + 10*time.Second

func main() {
	home, _ := os.UserHomeDir()
	for len(os.Args) > 1 && os.Args[1] == "" { // empty variables in a script
		os.Args = append(os.Args[:1:1], os.Args[2:]...)
	}
	if len(os.Args) > 1 && os.Args[1] == "account" {
		accountCmd(os.Args[2:], home)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "accept" {
		acceptCmd(os.Args[2:], home)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "invite" {
		inviteCmd(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "hash-model" {
		hashModelCmd(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "top" {
		tui.Run(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "share" {
		shareCmd(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "models" {
		modelsCmd(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "update" {
		updateCmd(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println("bitllm", node.Version)
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "-" || !strings.HasPrefix(os.Args[1], "-")) { // not a node with every flag after it ignored
		fmt.Fprintf(os.Stderr, "bitllm: unknown command %q. Commands: account, accept, invite, hash-model, top, share, models, update, version. Without a command it runs a node: bitllm --help lists the flags\n", os.Args[1])
		os.Exit(2)
	}
	var (
		cfg              node.Config
		modelFlags, boot listFlag
		announce         listFlag
		roots            listFlag
		allow            listFlag
		deny             listFlag
		relayPriority    listFlag
		paidPeers        listFlag
		weights          listFlag
		auditors         listFlag
		peerFields       listFlag
		wsPort           int
		gateway          string
		port             int
		ipv6             bool
	)
	flag.StringVar(&cfg.Upstream, "upstream", "", "OpenAI-compatible base URL to share, e.g. http://localhost:8080/v1 (empty: use the network only)")
	flag.StringVar(&cfg.UpstreamKey, "upstream-key", os.Getenv("BITLLM_UPSTREAM_KEY"), "API key for the upstream (default $BITLLM_UPSTREAM_KEY, which keeps it out of the process list)")
	flag.Var(&modelFlags, "model", "local-name or local-name=public-name to share (repeatable; default: every upstream model, refreshed while the node runs)")
	flag.IntVar(&cfg.Concurrency, "concurrency", 1, "requests served in parallel")
	flag.BoolVar(&cfg.PeerFallback, "peer-fallback", false, "if your own model server is down, send requests for that model to peers (they can read them)")
	flag.Var(&boot, "bootstrap", "multiaddr of a known peer, /ip4/.../tcp/4001/p2p/12D3..., or a /dnsaddr/ seed name (repeatable; default: the DNS seed list, and two seeds by address)")
	flag.StringVar(&gateway, "gateway", "127.0.0.1:7778", "local OpenAI-compatible gateway address")
	flag.StringVar(&cfg.GatewayKey, "gateway-key", os.Getenv("BITLLM_GATEWAY_KEY"), "key every gateway request except the dashboard page must carry, as Authorization: Bearer or x-api-key; open the dashboard once with ?key=KEY (default $BITLLM_GATEWAY_KEY, which keeps it out of the process list)")
	flag.IntVar(&port, "port", 4001, "p2p port, TCP and UDP (QUIC)")
	flag.IntVar(&wsPort, "ws-port", 0, "also accept libp2p over WebSocket on 127.0.0.1:PORT, for an HTTPS tunnel (Cloudflare Tunnel etc.) in front of a bootstrap node")
	flag.Var(&roots, "roots", "root account of the invite tree (repeatable; default: the BitLLM root). For private networks and tests")
	flag.Var(&announce, "announce", "public multiaddr to advertise, e.g. /dns4/boot.example.com/tcp/443/wss (repeatable)")
	flag.StringVar(&cfg.DataDir, "data", filepath.Join(home, ".bitllm"), "identity and ledger directory")
	flag.BoolVar(&cfg.DHTServer, "dht-server", false, "act as a seed: public DHT server and relay, and do not fall back to the default seeds (for the first bootstrap node)")
	flag.BoolVar(&cfg.Public, "public", false, "act as a public DHT server and relay, but still join the default seeds (for a host with inbound TCP and UDP)")
	flag.BoolVar(&cfg.MDNS, "mdns", true, "find peers on the local network")
	flag.BoolVar(&ipv6, "ipv6", true, "accept p2p connections over IPv6 too; --ipv6=false listens on IPv4 only, so a public IPv6 address does not expose the p2p port")
	flag.BoolVar(&cfg.UPnP, "upnp", true, "ask the router (UPnP/NAT-PMP) to forward the p2p port so peers can reach us directly")
	flag.DurationVar(&cfg.UpstreamTimeout, "upstream-timeout", 10*time.Minute, "longest your server may take to send response headers; a non-streaming answer sends them only after generating")
	flag.Var(&peerFields, "peer-field", "request field peers may send to your server beyond the standard ones (repeatable)")
	cacheSalt := flag.Bool("cache-salt", false, "give each peer its own vLLM prefix cache (cache_salt), so no peer can time another's prompts against it; vLLM upstreams only")
	flag.IntVar(&cfg.MaxTokens, "max-tokens", 32768, "most new tokens a peer may ask for in one request (0: no limit)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Var(&allow, "allow", "peer id to serve (repeatable). With any --allow, this server serves only the listed peers, on any free slot like members, and refuses every other peer with a clear error")
	flag.Var(&paidPeers, "paid-peer", "peer id that pays you for its jobs, e.g. a pool's node (repeatable). Its requests skip every free limit (--free-daily, --new-daily, --open-daily, --probation) and go first in the queue; with --allow it is allowed too. The node does not check that you are paid")
	flag.Var(&relayPriority, "relay-priority", "with --public or --dht-server: peer id of a server that always gets a relay reservation here, even when the shared slots are full (repeatable)")
	flag.BoolVar(&cfg.RelaySeedsOnly, "relay-seeds-only", false, "reserve relay slots on the seeds only, never on relays other peers announce (for a server behind NAT that must stay reachable)")
	flag.Var(&deny, "deny", "peer id to refuse (repeatable), checked before any slot or quota. Use the node id, not the pseudonym in a receipt: --attribution-log records which node is behind a pseudonym")
	flag.BoolVar(&cfg.AttributionLog, "attribution-log", false, "record which node is behind each receipt you countersign: one line per countersigned receipt in attribution.jsonl in the data directory, with the node id, its address, the receipt pseudonym and the token counts, never the prompt. Off by default; turn it on to find the node id to --deny")
	flag.BoolVar(&cfg.Open, "open", false, "serve uninvited nodes like members (any free slot, --free-daily per node), not only when idle")
	flag.IntVar(&cfg.OpenSlots, "open-slots", 0, "with --open: most slots uninvited nodes may hold at once (default: half of --concurrency, at least 1)")
	flag.Int64Var(&cfg.OpenDaily, "open-daily", 0, "with --open: credits all uninvited nodes together may use per UTC day, after which they are served only when idle (default 0: no limit)")
	flag.DurationVar(&cfg.Probation, "probation", 0, "serve an uninvited node id like a throttled one (spare slots only) for at least this long after this server first sees it, e.g. 2h (default 0: off)")
	flag.Int64Var(&cfg.ProbationCredits, "probation-credits", 0, "with --probation: credits an id must also use on probation before it graduates (default 0: time only)")
	flag.IntVar(&cfg.GraduationsDaily, "graduations-daily", 0, "with --probation: most ids that may graduate per UTC day (default 0: no limit)")
	flag.IntVar(&cfg.ThrottleSlots, "throttle-slots", 0, "slots throttled and probation peers may hold together (default 0: concurrency/6, at least 1)")
	flag.Int64Var(&cfg.FreeDaily, "free-daily", 0, "credits each member may use per UTC day on this server; contributors are exempt (default 0: no limit)")
	flag.Int64Var(&cfg.NewDaily, "new-daily", 0, "credits an uninvited node first seen here less than a day ago may use per UTC day, in place of --free-daily (0: off)")
	flag.BoolVar(&cfg.OpenDailyHard, "open-daily-hard", false, "with --open: once --open-daily is spent, refuse uninvited nodes until 00:00 UTC rather than serve them when idle")
	flag.BoolVar(&cfg.SpareOverQuota, "spare-over-quota", false, "serve a node past its daily quota on spare slots instead of refusing it: it yields to anyone waiting, so the quota only bites when others want the server (not for throttled or probation nodes)")
	flag.StringVar(&cfg.QuotaNote, "quota-note", "", "a sentence added to quota refusals, e.g. where to get more")
	teePolicy := flag.String("tee-policy", "", "JSON file of TEE builds to accept beside the ones this release trusts, for sealed (tee/) models served from a TEE no release lists: {\"accept\":[{\"name\",\"mrtd\",\"rtmr1\",\"rtmr2\",\"compose_hash\",\"app_id\",\"key_provider\"}]}. Without app_id and key_provider anyone can run the same build under keys of their own. Your prompts are sealed to any build in it, so add one only after reading what it runs")
	flag.BoolVar(&cfg.TEEPolicy.ReviewedOnly, "tee-reviewed-only", false, "seal tee/ requests only to TEE builds a bitllm release has reviewed (or --tee-policy lists), not to a newer build its operator has published on chain since: safer, but a tee/ model stops working whenever its operator rolls out a build until you update")
	flag.BoolVar(&cfg.E2EEOnly, "e2ee-only", false, "the upstream is an Attested Confidential Inference gateway (a TEE): announce its models as sealed (clients list them as tee/<model>), serve only chat requests sealed to it end to end, and relay its attestation reports")
	flag.Var(&weights, "weights", "model=HASH: state which weights your server loads for a shared model, as printed by `bitllm hash-model DIR` (repeatable). Announced as your claim; clients skip a server whose claim differs from the network's record")
	flag.BoolVar(&cfg.Audit, "audit", false, "spot-check the peers that answer you: now and then send one a canary request and have another node score the answer; a peer that keeps failing is not used for that model for 24 h (GET /audits shows the results)")
	flag.IntVar(&cfg.AuditEvery, "audit-every", 50, "with --audit: real requests to a peer between its spot checks (each peer is also checked on first use)")
	flag.Var(&auditors, "auditor", "with --audit: peer id of an auditor to try first (repeatable; default: the BitLLM maintainers' node; none: no preferred auditor)")
	flag.BoolVar(&cfg.AuditServe, "audit-serve", false, "offer to be an auditor: if your server returns prompt logprobs (vLLM), announce that this node can score answers for other nodes' --audit (they pay for it like any request)")
	location := flag.String("location", "", "where to show this node on the bitllm.org map: LAT,LON of any point in your city, e.g. 52.52,13.40. Only a ~156 km cell is announced, never the point. Default: not shown")
	flag.StringVar(&cfg.Name, "name", "", "a public name for this node, shown on the leaderboard at bitllm.org: 2 to 32 letters, digits, spaces and ._-, e.g. ana-gpu. Every node can read it, and nothing proves it. Default: none")
	autoUpdate := flag.Bool("auto-update", true, "check for a newer release after startup, install it, and restart into it when the node is idle; --auto-update=false stays on this version")
	flag.Parse()
	if *showVersion {
		fmt.Println("bitllm", node.Version)
		return
	}

	// Keep the last log lines in memory as well, so `bitllm top` and GET /logs
	// can show what the node has been doing without reading a terminal.
	log.SetOutput(io.MultiWriter(os.Stderr, node.LogOutput))

	if w := concurrencyWarning(cfg.Concurrency); w != "" {
		log.Print(w)
	}
	if n := flag.NArg(); n > 0 { // e.g. --mdns false, which needs a =
		log.Printf("WARNING: %q and what follows it (%d in all) is ignored: a flag with a value of true or false is written --flag=false", flag.Arg(0), n)
	}
	// Before the start is counted: a second node must not send the first one's
	// release back.
	waiting, waited := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := node.OneNode(waiting, cfg.DataDir, lockWait)
	gone := waiting.Err() != nil
	waited()
	if gone {
		log.Print("stopped before the start")
		return
	}
	if err != nil {
		log.Fatal(err)
	}
	// Only the node command gets here, past the subcommands above and --version.
	// A self-updated release that keeps failing to start goes back from here,
	// and this call does not return if it restarts into the previous binary.
	rolledBackFrom := startCheck(cfg.DataDir, *autoUpdate)

	if *teePolicy != "" {
		var b []byte
		f, err := os.Open(*teePolicy)
		if err == nil {
			b, err = io.ReadAll(io.LimitReader(f, aci.MaxPolicyBytes+1))
			f.Close()
		}
		if err == nil {
			var p aci.Policy
			if p, err = aci.ParsePolicy(b); err == nil {
				cfg.TEEPolicy.Accept = p.Accept
			}
		}
		if err != nil {
			log.Fatalf("--tee-policy %s: %v", *teePolicy, err)
		}
		for _, m := range cfg.TEEPolicy.Accept {
			log.Printf("--tee-policy: also sealing to TEE build %q (compose %s)", m.Name, m.ComposeHash)
			if m.AppID == "" || m.KeyProvider == "" {
				log.Printf("--tee-policy: WARNING: build %q names no app_id or no key_provider, so these are not checked; add both", m.Name)
			}
		}
	}
	cfg.Upstream = strings.TrimRight(cfg.Upstream, "/")
	cfg.GatewayKey = strings.TrimSpace(cfg.GatewayKey)
	cfg.PeerFields = peerFields
	cfg.CacheSalt = *cacheSalt
	cfg.Bootstrap = boot
	cfg.Roots = DefaultRoots
	if len(roots) > 0 {
		cfg.Roots = roots
	}
	if len(boot) == 0 && !cfg.DHTServer {
		cfg.Bootstrap = DefaultBootstrap
	}
	cfg.Private = !(cfg.DHTServer || cfg.Public)
	cfg.AnnounceEvery = 10 * time.Second
	cfg.Listen = node.ListenAddrs(port, ipv6)
	if len(allow) > 0 {
		cfg.Allow = map[peer.ID]bool{}
		for _, s := range allow {
			id, err := peer.Decode(s)
			if err != nil {
				log.Fatalf("--allow %s: not a peer id (bitllm prints its own at startup, and GET /status shows it)", s)
			}
			cfg.Allow[id] = true
		}
		log.Printf("serving only %d allowed peer(s)", len(cfg.Allow))
	}
	if len(paidPeers) > 0 {
		cfg.PaidPeers = map[peer.ID]bool{}
		for _, v := range paidPeers {
			id, err := peer.Decode(strings.TrimSpace(v))
			if err != nil {
				log.Fatalf("--paid-peer %s: not a peer id", v)
			}
			cfg.PaidPeers[id] = true
			if cfg.Allow != nil {
				cfg.Allow[id] = true
			}
		}
		log.Printf("%d paid peer(s) skip the free limits and go first", len(cfg.PaidPeers))
	}
	if len(relayPriority) > 0 {
		cfg.RelayPriority = map[peer.ID]bool{}
		for _, v := range relayPriority {
			id, err := peer.Decode(strings.TrimSpace(v))
			if err != nil {
				log.Fatalf("--relay-priority %s: not a peer id", v)
			}
			cfg.RelayPriority[id] = true
		}
		log.Printf("keeping relay slots for %d priority server(s)", len(cfg.RelayPriority))
	}
	if len(deny) > 0 {
		cfg.Deny = map[peer.ID]bool{}
		for _, s := range deny {
			id, err := peer.Decode(s)
			if err != nil {
				log.Fatalf("--deny %s: not a peer id. It takes a node id (12D3Koo...), which --attribution-log records per receipt", s)
			}
			cfg.Deny[id] = true
		}
		ids := make([]string, 0, len(cfg.Deny))
		for id := range cfg.Deny {
			ids = append(ids, id.String())
		}
		slices.Sort(ids)
		for _, id := range ids {
			log.Printf("denying peer %s", id)
		}
	}
	if wsPort > 0 {
		// Peers arriving through the tunnel all come from 127.0.0.1.
		cfg.RelayBehindProxy = true
		cfg.Listen = append(cfg.Listen, fmt.Sprintf("/ip4/127.0.0.1/tcp/%d/ws", wsPort))
	}
	cfg.Announce = announce
	loc, err := netmap.ParseLocation(*location)
	if err != nil {
		log.Fatalf("--location %s: %v", *location, err)
	}
	cfg.Location = loc
	if cfg.Name != "" && !protocol.ValidNodeName(cfg.Name) {
		log.Fatalf("--name %q: want 2 to %d letters, digits, spaces and ._- with a letter or digit at both ends", cfg.Name, protocol.MaxNodeName)
	}
	if len(weights) > 0 {
		cfg.Weights = map[string]string{}
		for _, w := range weights {
			m, h, _ := strings.Cut(w, "=")
			if !models.ValidHash(h) {
				log.Fatalf("--weights %s: want MODEL=HASH, the 64 hex digits that bitllm hash-model prints", w)
			}
			cfg.Weights[m] = h
		}
	}
	if len(auditors) == 0 {
		auditors = node.DefaultAuditors
	}
	for _, s := range auditors {
		if s == "none" {
			cfg.Auditors = nil
			break
		}
		id, err := peer.Decode(s)
		if err != nil {
			log.Fatalf("--auditor %s: not a peer id", s)
		}
		cfg.Auditors = append(cfg.Auditors, id)
	}
	if len(modelFlags) > 0 {
		cfg.Models = map[string]string{}
		for _, m := range modelFlags {
			local, public, _ := strings.Cut(m, "=")
			if public == "" {
				public = local
			}
			cfg.Models[public] = local
		}
		cfg.ModelsFixed = true
	}

	// The node's context ends last, once it has drained. The updater's ends at
	// the first signal: a restart must not undo a request to stop.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	updates, stopUpdates := context.WithCancel(ctx)
	defer stopUpdates()
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	lifecycle := &signals{cancel: cancel, exit: os.Exit}
	go lifecycle.watch(sigs)
	// The updater is wired before the node, so GET /status can report it.
	// Only a release build takes part; dev and CI builds never replace
	// themselves.
	exe, _ := executable()
	var upd *update.Runner
	if *autoUpdate && update.IsRelease(node.Version) && exe != "" {
		upd = &update.Runner{Current: node.Version, Executable: exe, DataDir: cfg.DataDir, Client: update.New(), RolledBackFrom: rolledBackFrom}
		cfg.UpdateStatus = upd.Status
	}
	// A stop by signal is no failed start, however far the start had come.
	signalStopped := func() {
		if upd != nil {
			upd.Stopped()
		}
	}
	n, err := node.New(ctx, cfg)
	if err != nil {
		if ctx.Err() != nil {
			signalStopped()
			return
		}
		log.Fatal(err)
	}
	log.Printf("bitllm %s, peer id %s", node.Version, n.ID())
	for _, a := range n.Addrs() {
		log.Printf("listening %s", a)
	}
	if cfg.DHTServer {
		log.Printf("--dht-server: advertising this node as a public seed; inbound TCP and UDP %d must work", port)
	} else if cfg.Public {
		log.Printf("--public: advertising this node as a public relay; inbound TCP and UDP %d must work", port)
	}
	if len(n.Seeds()) == 0 {
		log.Printf("no seed peers: this node is alone on its own network")
		logJoinCode(log.Printf, n.Addrs())
	} else {
		go joinCodeAfter(ctx, 30*time.Second, n.SeedConnected, n.Addrs, log.Printf)
	}
	if cfg.Upstream != "" {
		if len(cfg.Models) > 0 {
			log.Printf("sharing %v from %s", cfg.Models, cfg.Upstream)
		} else {
			log.Printf("sharing every model from %s (refreshed while the node runs)", cfg.Upstream)
		}
		// A relay slot takes a few seconds, so look once things have settled.
		time.AfterFunc(time.Minute, func() {
			if w := n.ReachWarning(); w != "" {
				log.Printf("WARNING: %s", w)
			}
		})
	}
	if cfg.Audit {
		if len(cfg.Auditors) > 0 && len(auditors) == len(node.DefaultAuditors) && auditors[0] == node.DefaultAuditors[0] {
			log.Printf("audit: on; preferred auditor %v is the seed run by the BitLLM maintainers (replace it with --auditor PEER_ID, drop it with --auditor none)", cfg.Auditors)
		} else {
			log.Printf("audit: on; preferred auditors %v", cfg.Auditors)
		}
	}
	log.Printf("gateway http://%s/v1", gateway)
	if cfg.GatewayKey != "" {
		log.Printf("gateway key on: clients send it as their API key; open the dashboard once at http://%s/?key=YOUR_KEY", gateway)
	} else if gatewayExposed(gateway) {
		log.Printf("WARNING: GATEWAY %s IS OPEN TO OTHER MACHINES WITH NO KEY. Set --gateway-key or BITLLM_GATEWAY_KEY, or listen on 127.0.0.1.", gateway)
	}
	srv := &http.Server{Addr: gateway, Handler: n.Gateway()}
	stopped := make(chan struct{})
	if !lifecycle.serving(func() {
		defer close(stopped)
		log.Printf("stopping: finishing live requests for up to %v (signal again to exit now)", node.Drain)
		stopUpdates()
		signalStopped()
		drain, done := context.WithTimeout(context.Background(), node.Drain)
		defer done()
		if err := n.Shutdown(drain, srv); err != nil {
			log.Printf("shutdown: %v", err)
		}
		cancel()
	}) {
		signalStopped()
		return
	}
	ln, err := net.Listen("tcp", gateway)
	if err != nil {
		// 10048 is WSAEADDRINUSE, which Windows returns instead.
		if errors.Is(err, syscall.EADDRINUSE) || errors.Is(err, syscall.Errno(10048)) {
			log.Fatalf("%s is taken, so this node stops. If BitLLM runs there already, use that one: `bitllm models` shows what it can reach. For a second node, give it its own --gateway, --port and --data", gateway)
		}
		log.Fatal(err)
	}
	if upd != nil {
		upd.Idle = n.Idle
		if update.InPlace {
			// The listening sockets close on exec, so nothing has to be shut
			// down first, and a failed exec leaves the node serving.
			upd.Restart = func(path string) error {
				log.Printf("update: restarting into %s", path)
				return restartInto(path)
			}
		}
		go upd.Run(updates)
		go upd.MarkHealthy(updates) // the gateway is bound, so this start counts from here
	}
	if err := srv.Serve(ln); err != http.ErrServerClosed {
		log.Fatal(err)
	}
	// Shutdown makes Serve return at once, so wait for the drain.
	<-stopped
}
