package main

import (
	"bufio"
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bitllm-org/bitllm/internal/account"
	"github.com/bitllm-org/bitllm/internal/members"
	"github.com/bitllm-org/bitllm/internal/node"
	"github.com/bitllm-org/bitllm/internal/store"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/tyler-smith/go-bip39"
	"golang.org/x/term"
)

const accountUsage = `bitllm account: tie this node to an Ethereum address so its credits add up
with your other machines under one account. Only the signature is used; nothing
touches a chain.

  bitllm account               show which account owns this node
  bitllm account new  [--name N]   create a new account (12 words) and link this node
  bitllm account link [--name N]   link this node to an existing account (asks for the words)

In the dashboard (http://127.0.0.1:7778) you can link with a browser wallet instead.
`

func accountCmd(args []string, home string) {
	fs := flag.NewFlagSet("account", flag.ExitOnError)
	data := fs.String("data", filepath.Join(home, ".bitllm"), "identity and ledger directory")
	gateway := fs.String("gateway", "127.0.0.1:7778", "gateway of the running node, if any")
	gatewayKey := fs.String("gateway-key", os.Getenv("BITLLM_GATEWAY_KEY"), "the gateway's key, if it was started with one (default $BITLLM_GATEWAY_KEY)")
	name := fs.String("name", "", "display name shown in the credits table (max 32 bytes)")
	fs.Usage = func() { fmt.Fprint(os.Stderr, accountUsage) }
	sub := cmp.Or(parseAction(fs, args), "show")

	os.MkdirAll(*data, 0o700)
	nodeKey, err := node.LoadKey(filepath.Join(*data, "identity.key"))
	if err != nil {
		fail(err)
	}
	self, _ := peer.IDFromPrivateKey(nodeKey)

	var key *secp256k1.PrivateKey
	switch sub {
	case "show":
		if c, ok := account.OpenClaims(filepath.Join(*data, "claims.json")).Get(self.String()); ok {
			fmt.Printf("node %s\nowner %s\nname %q\nlinked %s\n", self, account.ChecksumAddress(c.Owner), c.Name, time.Unix(c.Time, 0).Format(time.RFC3339))
		} else {
			fmt.Printf("node %s is not linked to an account.\n\n%s", self, accountUsage)
		}
		return
	case "new":
		entropy, _ := bip39.NewEntropy(128)
		words, _ := bip39.NewMnemonic(entropy)
		key, _ = account.KeyFromMnemonic(words)
		fmt.Printf("Your account: %s\n\nRecovery words (write them down; they are shown once and are the only way\nto link other machines or prove this account later):\n\n    %s\n\n", account.ChecksumAddress(account.EthAddress(key.PubKey())), words)
		fmt.Println("They also work in any Ethereum wallet (MetaMask, Rabby...), first account.")
		fmt.Println("Once they are written down, clear this terminal's scrollback.")
	case "link":
		line, err := readWords("Recovery words (not shown): ", os.Stdin, os.Stdout)
		if err != nil {
			fail(err)
		}
		if key, err = account.KeyFromMnemonic(line); err != nil {
			fail(err)
		}
	default:
		fs.Usage()
		os.Exit(2)
	}

	msg, err := linkNode(self, nodeKey, *data, key, *name, *gateway, *gatewayKey)
	if err != nil {
		fail(err)
	}
	fmt.Println(msg)
}

// linkNode ties this node to the account key: through the running node, which
// also gossips the claim right away, or else in claims.json for the next start.
// While a node runs, that file is only the node's to write.
func linkNode(self peer.ID, nodeKey crypto.PrivKey, data string, key *secp256k1.PrivateKey, name, gateway, gatewayKey string) (string, error) {
	c, err := account.NewClaim(self, account.EthAddress(key.PubKey()), name)
	if err != nil {
		return "", err
	}
	c.OwnerSig = hex.EncodeToString(account.EthSign(key, c.Message()))
	body, _ := json.Marshal(map[string]any{"owner": c.Owner, "name": c.Name, "time": c.Time, "owner_sig": c.OwnerSig})
	resp, postErr := postGateway(gateway, gatewayKey, "/account/link", body)
	if postErr == nil {
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			var e struct{ Error struct{ Message string } }
			json.NewDecoder(resp.Body).Decode(&e)
			return "", fmt.Errorf("node refused: %s", e.Error.Message)
		}
		return fmt.Sprintf("Linked node %s to %s.", self, account.ChecksumAddress(c.Owner)), nil
	}
	if err := account.SignClaimAsNode(c, nodeKey); err != nil {
		return "", err
	}
	err = node.WithoutNode(data, func() error {
		claims := account.OpenClaims(filepath.Join(data, "claims.json"))
		claims.SetSelf(self.String()) // written at once: this process may exit right after linking
		if !claims.Add(*c) {
			// The node may have stored it and ended before it answered.
			if has, ok := claims.Get(c.Node); ok && has.Owner == c.Owner && has.Name == c.Name && has.Time >= c.Time {
				return nil
			}
			return fmt.Errorf("claim rejected")
		}
		if err := claims.Flush(); err != nil { // Add only logs a failed write
			return fmt.Errorf("the link is not saved: %w", err)
		}
		return nil
	})
	if errors.Is(err, node.ErrNodeRunning) {
		return "", fmt.Errorf("a node is running on %s but does not answer at %s (%v), so it may not be linked. If it is just starting or stopping, try again in a minute. Otherwise give this command the node's --gateway, or stop the node, and link again (bitllm account link, or bitllm accept with the same code)", data, gateway, postErr)
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Linked node %s to %s. It is announced when the node starts.", self, account.ChecksumAddress(c.Owner)), nil
}

// postGateway sends JSON to the running node, with its key if it has one.
func postGateway(gateway, key, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequest("POST", "http://"+gateway+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if key = strings.TrimSpace(key); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return gatewayClient.Do(req)
}

// gatewayClient talks to the running node, which answers these at once. One
// that hangs must not hold up the command for good.
var gatewayClient = &http.Client{Timeout: 15 * time.Second}

// readWords asks for recovery words: with no echo on a terminal, and as one
// plain line from a pipe.
func readWords(prompt string, in *os.File, out io.Writer) (string, error) {
	fmt.Fprint(out, prompt)
	if fd := int(in.Fd()); term.IsTerminal(fd) {
		b, err := term.ReadPassword(fd)
		fmt.Fprintln(out) // the Enter key was not echoed either
		return string(b), err
	}
	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return line, nil
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

const inviteUsage = `bitllm invite: let another account into the network.

  bitllm invite 0xADDRESS            invite an account (asks for your recovery words)
  bitllm invite --code               make a new account, invite it, and print an
                                     invite code: the friend runs bitllm accept CODE
  bitllm invite --revoke 0xADDRESS   remove an account (roots only)

Your recovery words are read from the terminal, or as one line from a pipe.

Members invite up to 3 accounts, and up to 10 once their nodes have served.
Needs this machine's node running, which gossips the signed invite.
`

func inviteCmd(args []string) {
	fs := flag.NewFlagSet("invite", flag.ExitOnError)
	gateway := fs.String("gateway", "127.0.0.1:7778", "gateway of the running node")
	gatewayKey := fs.String("gateway-key", os.Getenv("BITLLM_GATEWAY_KEY"), "the gateway's key, if it was started with one (default $BITLLM_GATEWAY_KEY)")
	revoke := fs.Bool("revoke", false, "revoke the account instead (roots only)")
	code := fs.Bool("code", false, "make a new account, invite it, and print an invite code for it")
	fs.Usage = func() { fmt.Fprint(os.Stderr, inviteUsage) }
	var addr string
	var rest []string
	for _, a := range args {
		if strings.HasPrefix(a, "0x") || strings.HasPrefix(a, "0X") {
			addr = strings.ToLower(a)
		} else {
			rest = append(rest, a)
		}
	}
	fs.Parse(rest)
	var invitee []byte // entropy of the account made for an invite code
	if *code {
		if addr != "" || *revoke {
			fs.Usage()
			os.Exit(2)
		}
		invitee, _ = bip39.NewEntropy(128)
		addr = accountFromEntropy(invitee)
	}
	if !account.ValidAddress(addr) {
		fs.Usage()
		os.Exit(2)
	}
	line, err := readWords("Your recovery words (not shown): ", os.Stdin, os.Stdout)
	if err != nil {
		fail(err)
	}
	key, err := account.KeyFromMnemonic(line)
	if err != nil {
		fail(err)
	}
	me := account.EthAddress(key.PubKey())
	var it members.Item
	if *revoke {
		r := &members.Revoke{Account: addr, Root: me, Time: time.Now().Unix()}
		r.Sig = hex.EncodeToString(account.EthSign(key, r.Message()))
		it.Revoke = r
	} else {
		i := &members.Invite{Inviter: me, Invitee: addr, Time: time.Now().Unix()}
		i.Sig = hex.EncodeToString(account.EthSign(key, i.Message()))
		it.Invite = i
	}
	body, _ := json.Marshal(it)
	resp, err := postGateway(*gateway, *gatewayKey, "/members", body)
	if err != nil {
		fail(fmt.Errorf("no node running at %s; start bitllm first", *gateway))
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		var e struct{ Error struct{ Message string } }
		json.NewDecoder(resp.Body).Decode(&e)
		fail(fmt.Errorf("node refused: %s", e.Error.Message))
	}
	switch {
	case *revoke:
		fmt.Printf("Revoked %s.\n", account.ChecksumAddress(addr))
	case *code:
		fmt.Printf("Invited a new account %s from %s.\n\n", account.ChecksumAddress(addr), account.ChecksumAddress(me))
		fmt.Printf("Invite code (send it privately; whoever has it controls that account):\n\n    %s\n\n", inviteCodePrefix+hex.EncodeToString(invitee))
		fmt.Println("Your friend runs, with their node running:  bitllm accept <code>")
	default:
		fmt.Printf("Invited %s from %s. It counts once the network sees it (seconds).\n", account.ChecksumAddress(addr), account.ChecksumAddress(me))
	}
}

// An invite code carries the 16 bytes of entropy behind a fresh 12-word
// account that the inviter has already invited. Accepting it links the node
// to that account, so a friend joins with one command and never sees words.
const inviteCodePrefix = "bitllm-invite-"

func accountFromEntropy(entropy []byte) string {
	key, err := keyFromEntropy(entropy)
	if err != nil {
		return ""
	}
	return account.EthAddress(key.PubKey())
}

func keyFromEntropy(entropy []byte) (*secp256k1.PrivateKey, error) {
	words, err := bip39.NewMnemonic(entropy)
	if err != nil {
		return nil, err
	}
	return account.KeyFromMnemonic(words)
}

// parseInviteCode returns the entropy and recovery words in an invite code.
func parseInviteCode(code string) ([]byte, string, error) {
	code = strings.TrimSpace(code)
	if !strings.HasPrefix(code, inviteCodePrefix) {
		return nil, "", fmt.Errorf("not an invite code (it starts with %s)", inviteCodePrefix)
	}
	entropy, err := hex.DecodeString(strings.TrimPrefix(code, inviteCodePrefix))
	if err != nil || len(entropy) != 16 {
		return nil, "", fmt.Errorf("invite code is damaged; ask for it again")
	}
	words, err := bip39.NewMnemonic(entropy)
	return entropy, words, err
}

const acceptUsage = `bitllm accept: join with an invite code from a member.

  bitllm accept bitllm-invite-...   link this node to the invited account

The account's recovery words are saved to account.words in the data directory
(only readable by you), so you can link other machines later with
bitllm account link. The member who made the code has seen them too.
`

func acceptCmd(args []string, home string) {
	fs := flag.NewFlagSet("accept", flag.ExitOnError)
	data := fs.String("data", filepath.Join(home, ".bitllm"), "identity and ledger directory")
	gateway := fs.String("gateway", "127.0.0.1:7778", "gateway of the running node, if any")
	gatewayKey := fs.String("gateway-key", os.Getenv("BITLLM_GATEWAY_KEY"), "the gateway's key, if it was started with one (default $BITLLM_GATEWAY_KEY)")
	name := fs.String("name", "", "display name shown in the credits table (max 32 bytes)")
	wait := fs.Duration("wait", time.Minute, "how long to wait for the network to show the membership")
	fs.Usage = func() { fmt.Fprint(os.Stderr, acceptUsage) }
	var code string
	var rest []string
	for _, a := range args {
		if strings.HasPrefix(a, inviteCodePrefix) {
			code = a
		} else {
			rest = append(rest, a)
		}
	}
	fs.Parse(rest)
	if code == "" {
		fs.Usage()
		os.Exit(2)
	}
	entropy, words, err := parseInviteCode(code)
	if err != nil {
		fail(err)
	}
	key, err := keyFromEntropy(entropy)
	if err != nil {
		fail(err)
	}
	os.MkdirAll(*data, 0o700)
	nodeKey, err := node.LoadKey(filepath.Join(*data, "identity.key"))
	if err != nil {
		fail(err)
	}
	self, _ := peer.IDFromPrivateKey(nodeKey)
	if err := saveWords(filepath.Join(*data, "account.words"), words); err != nil {
		fail(err)
	}
	msg, err := linkNode(self, nodeKey, *data, key, *name, *gateway, *gatewayKey)
	if err != nil {
		fail(fmt.Errorf("%w\n%s already holds the recovery words of this invite's account; words of another account that were there are kept beside it as account.words.prev-*", err, filepath.Join(*data, "account.words")))
	}
	fmt.Println(msg)
	fmt.Printf("Recovery words saved to %s.\n", filepath.Join(*data, "account.words"))
	if m, ok := waitMember(*gateway, *gatewayKey, *wait); ok {
		fmt.Println("You are a member" + m + ".")
	} else {
		fmt.Println("Not a member yet: the invite may still be spreading. Check the dashboard in a minute.")
	}
}

// createWhole writes a file that must not be there yet. A command that finds it
// half written moves it aside, and the writing goes on in the same file.
func createWhole(path, text string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(text)
	return errors.Join(err, f.Sync(), f.Close())
}

// saveWords writes the words, keeping under another name whatever else is
// already there, also a file that cannot be read. It never writes over a file,
// so commands at the same time lose nothing either.
func saveWords(path, words string) error {
	same := func() bool {
		b, err := os.ReadFile(path)
		return err == nil && strings.TrimSpace(string(b)) == words
	}
	if same() {
		return nil
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp") // for this user only
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(words + "\n")
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	for range 100 {
		if err = os.Link(f.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
			err = createWhole(path, words+"\n") // no hard links on this disk
		}
		if err == nil {
			store.SyncDir(filepath.Dir(path))
			return nil
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		if same() {
			return nil
		}
		prev := fmt.Sprintf("%s.prev-%d-%s", path, time.Now().Unix(), rand.Text())
		if err = os.Rename(path, prev); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return fmt.Errorf("cannot save the recovery words in %s: %w", path, err)
}

// waitMember polls the running node until it counts this node's account as a
// member, and says who invited it.
func waitMember(gateway, key string, wait time.Duration) (string, bool) {
	deadline := time.Now().Add(wait)
	for {
		req, _ := http.NewRequest("GET", "http://"+gateway+"/members/me", nil)
		if key = strings.TrimSpace(key); key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if resp, err := gatewayClient.Do(req); err == nil {
			var me struct {
				Member    bool   `json:"member"`
				InvitedBy string `json:"invited_by"`
			}
			json.NewDecoder(resp.Body).Decode(&me)
			resp.Body.Close()
			if me.Member {
				if me.InvitedBy != "" {
					return ", invited by " + account.ChecksumAddress(me.InvitedBy), true
				}
				return "", true
			}
		}
		if time.Now().After(deadline) {
			return "", false
		}
		time.Sleep(2 * time.Second)
	}
}
