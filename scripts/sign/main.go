// Command sign makes and checks BitLLM release signatures. Each signer holds one
// private key, offline; the public halves are embedded in
// internal/update/keys.go. See update.Message for what a signature covers.
//
//	go run ./scripts/sign keygen OUTFILE
//	go run ./scripts/sign sign --key FILE --tag vX.Y.Z --sums PATH
//	go run ./scripts/sign verify --tag vX.Y.Z --sums PATH --sig PATH
//	go run ./scripts/sign check-keys
package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/bitllm-org/bitllm/internal/update"
)

const usage = `usage:
  sign keygen OUTFILE
  sign sign --key FILE --tag vX.Y.Z --sums PATH
  sign verify --tag vX.Y.Z --sums PATH --sig PATH
  sign check-keys`

var errUsage = errors.New(usage)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is main without the process around it. Every failure exits 1.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 1
	}
	var err error
	switch args[0] {
	case "keygen":
		err = keygen(args[1:], stdout)
	case "sign":
		err = sign(args[1:], stdout)
	case "verify":
		err = verify(args[1:], stdout)
	case "check-keys":
		err = checkKeys(args[1:], stdout)
	default:
		err = errUsage
	}
	if err != nil {
		fmt.Fprintf(stderr, "sign %s: %v\n", args[0], err)
		return 1
	}
	return 0
}

// keygen writes a new private key to a file only the owner can read, and
// prints the public half. The file holds the base64 of the 32-byte seed.
func keygen(args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return errUsage
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(args[0], os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(encode(priv.Seed()) + "\n")
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		os.Remove(args[0])
		return err
	}
	fmt.Fprintln(stdout, encode(pub))
	return nil
}

// rebuild builds every release binary from one commit of this repository and
// returns the SHA256SUMS that gives. Release builds are reproducible, so it
// equals the published one unless a binary was built from something else.
// The commit's own scripts run for that, on the machine with the signing key, so
// they run in a sandbox that shows them the source, the Go toolchain and the
// system's programs, and neither a home directory nor a network.
// Tests replace it.
var rebuild = func(tag, commit string) ([]byte, error) {
	bwrap, err := exec.LookPath("bwrap")
	if err != nil {
		return nil, errors.New("this needs bubblewrap (bwrap, on Linux), which keeps the key away from the code it builds")
	}
	cache, err := os.UserCacheDir() // it takes a few GB, and /tmp is often in memory
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(cache, "bitllm-sign-")
	if err != nil {
		return nil, err
	}
	defer func() { // the module cache is read-only
		filepath.WalkDir(tmp, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				os.Chmod(p, 0o700)
			}
			return nil
		})
		os.RemoveAll(tmp)
	}()
	src, mod := filepath.Join(tmp, "src"), filepath.Join(tmp, "mod")
	work := filepath.Join(tmp, "work")
	for _, d := range []string{mod, work} {
		if err := os.Mkdir(d, 0o755); err != nil {
			return nil, err
		}
	}
	run := func(env []string, dir, name string, args ...string) (string, error) {
		cmd := exec.Command(name, args...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.CombinedOutput()
		if err != nil {
			return "", fmt.Errorf("%s %s: %w: %s", filepath.Base(name), args[0], err, out)
		}
		return strings.TrimSpace(string(out)), nil
	}
	env := os.Environ()
	top, err := run(env, "", "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	if _, err := run(env, "", "git", "clone", "--quiet", "--no-local", "--no-checkout", top, src); err != nil {
		return nil, err
	}
	if err := noLinks(src, commit); err != nil {
		return nil, err
	}
	for _, args := range [][]string{
		{"-C", src, "tag", "--force", tag, commit},
		{"-C", src, "-c", "core.hooksPath=/dev/null", "checkout", "--quiet", "--detach", commit},
	} {
		if _, err := run(env, "", "git", args...); err != nil {
			return nil, err
		}
	}
	// Downloads, checked against go.sum and Go's checksum database. Nothing of
	// the commit runs here.
	version, err := goVersion(filepath.Join(src, "go.mod"))
	if err != nil {
		return nil, err
	}
	goEnv := append(env, "GOTOOLCHAIN=go"+version, "GOMODCACHE="+mod, "GOFLAGS=", "GOENV=off", "GOWORK=off", "GOPROXY=https://proxy.golang.org", "GOSUMDB=sum.golang.org", "GONOSUMDB=", "GONOSUMCHECK=", "GOPRIVATE=", "GOINSECURE=")
	if _, err := run(goEnv, src, "go", "mod", "download"); err != nil {
		return nil, err
	}
	goroot, err := run(goEnv, src, "go", "env", "GOROOT")
	if err != nil {
		return nil, err
	}
	args := []string{"--unshare-all", "--die-with-parent", "--new-session", "--clearenv",
		"--ro-bind", "/usr", "/usr", "--symlink", "usr/bin", "/bin", "--symlink", "usr/lib", "/lib", "--symlink", "usr/lib64", "/lib64",
		"--ro-bind", "/etc/passwd", "/etc/passwd", "--proc", "/proc", "--dev", "/dev", "--bind", work, "/tmp",
		"--bind", src, "/src", "--ro-bind", mod, "/mod", "--ro-bind", goroot, "/go", "--dir", "/home/build", "--chdir", "/src"}
	for _, kv := range [][2]string{{"PATH", "/go/bin:/usr/bin:/bin"}, {"HOME", "/home/build"}, {"GOROOT", "/go"}, {"GOMODCACHE", "/mod"},
		{"GOCACHE", "/tmp/cache"}, {"GOPATH", "/tmp/path"}, {"GOPROXY", "off"}, {"GOENV", "off"}, {"GOWORK", "off"}} {
		args = append(args, "--setenv", kv[0], kv[1])
	}
	if _, err := run(env, "", bwrap, append(args, "bash", "scripts/release.sh", tag)...); err != nil {
		return nil, fmt.Errorf("scripts/release.sh: %w", err)
	}
	return hashBinaries(filepath.Join(src, "dist"))
}

// noLinks refuses a commit with a symbolic link in it. The go command runs on its
// files outside the sandbox and writes go.sum, wherever that leads.
func noLinks(repo, commit string) error {
	out, err := exec.Command("git", "-C", repo, "ls-tree", "-r", "-z", "--full-tree", commit).Output()
	if err != nil {
		return fmt.Errorf("git ls-tree: %w", err)
	}
	for _, e := range strings.Split(string(out), "\x00") {
		if strings.HasPrefix(e, "120000 ") {
			_, name, _ := strings.Cut(e, "\t")
			return fmt.Errorf("commit %s has a symbolic link, %q", commit, name)
		}
	}
	return nil
}

// releaseBinaries is what scripts/release.sh builds.
var releaseBinaries = []string{"bitllm-darwin-arm64", "bitllm-linux-amd64", "bitllm-linux-arm64", "bitllm-windows-amd64.exe"}

// hashBinaries is the SHA256SUMS of the binaries in dir. The build wrote them,
// so nothing it says about them counts, and a link it left there, which would
// lead out of its sandbox, is not followed.
func hashBinaries(dir string) ([]byte, error) {
	if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
		return nil, errors.New("the build left no directory dist")
	}
	var out bytes.Buffer
	for _, name := range releaseBinaries {
		p := filepath.Join(dir, name)
		if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("the build left no file dist/%s", name)
		}
		f, err := os.Open(p)
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&out, "%x  %s\n", h.Sum(nil), name)
	}
	return out.Bytes(), nil
}

var goLine = regexp.MustCompile(`(?m)^go (\d+\.\d+\.\d+)$`)

func goVersion(file string) (string, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	m := goLine.FindSubmatch(b)
	if m == nil {
		return "", errors.New("go.mod names no full Go version")
	}
	return string(m[1]), nil
}

// commitOf is the commit to build: the one the caller names, which must be the
// tag's and in the history of what is checked out here. A tag alone can be moved
// by whoever can write to the repository it was fetched from, and could then
// name code nobody reviewed. Tests replace it.
var commitOf = func(tag, want string) (string, error) {
	out, err := exec.Command("git", "rev-parse", "-q", "--verify", "refs/tags/"+tag+"^{commit}").Output()
	if err != nil {
		return "", fmt.Errorf("no tag %s in this checkout", tag)
	}
	got := strings.TrimSpace(string(out))
	if want != got {
		return "", fmt.Errorf("tag %s is commit %s, not %s", tag, got, want)
	}
	if exec.Command("git", "merge-base", "--is-ancestor", got, "HEAD").Run() != nil {
		return "", fmt.Errorf("commit %s is not in the history of what is checked out here; sign from an up-to-date main", got)
	}
	return got, nil
}

// sameSums compares two SHA256SUMS files binary by binary and names each one
// that differs.
func sameSums(published, built []byte) error {
	want, err := parseSums(built)
	if err != nil {
		return fmt.Errorf("local build: %w", err)
	}
	got, err := parseSums(published)
	if err != nil {
		return err
	}
	var bad []string
	for name, sum := range want {
		switch got[name] {
		case sum:
		case "":
			bad = append(bad, name+" is missing")
		default:
			bad = append(bad, fmt.Sprintf("%s is %s, built here %s", name, got[name], sum))
		}
	}
	for name := range got {
		if want[name] == "" {
			bad = append(bad, name+" is not a release binary")
		}
	}
	slices.Sort(bad)
	if len(bad) > 0 {
		return errors.New(strings.Join(bad, "; "))
	}
	return nil
}

var sumLine = regexp.MustCompile(`^([0-9a-f]{64})  (\S+)$`)

func parseSums(b []byte) (map[string]string, error) {
	out := map[string]string{}
	for i, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		m := sumLine.FindStringSubmatch(l)
		if m == nil {
			return nil, fmt.Errorf("bad line %d", i+1)
		}
		if out[m[2]] != "" {
			return nil, fmt.Errorf("%s comes twice", m[2])
		}
		out[m[2]] = m[1]
	}
	return out, nil
}

// sign prints one signature line, ready to append to SHA256SUMS.sig. It first
// builds the tag and refuses unless every binary matches: the sums it is given
// come from a draft on GitHub, which anyone with write access there can change.
func sign(args []string, stdout io.Writer) error {
	fs := flagSet("sign")
	key := fs.String("key", "", "private key file")
	tag := fs.String("tag", "", "release tag, vX.Y.Z")
	sums := fs.String("sums", "", "path of SHA256SUMS")
	commit := fs.String("commit", "", "the full commit to release, from the main you reviewed, not from the tag")
	pre := fs.Bool("pre", false, "sign for testing only (prerelease): bitllm update --tag installs it, auto-update never does; sign again without --pre to promote")
	if err := parse(fs, args, key, tag, sums, commit); err != nil {
		return err
	}
	if err := checkTag(*tag); err != nil {
		return err
	}
	if err := keepFiles(); err != nil {
		return fmt.Errorf("not signing: %w", err)
	}
	priv, err := readKey(*key)
	if err != nil {
		return err
	}
	body, err := os.ReadFile(*sums)
	if err != nil {
		return err
	}
	at, err := commitOf(*tag, *commit)
	if err != nil {
		return fmt.Errorf("not signing: %w", err)
	}
	built, err := rebuild(*tag, at)
	if err != nil {
		return fmt.Errorf("not signing: cannot build %s here to compare: %w", *tag, err)
	}
	if err := sameSums(body, built); err != nil {
		return fmt.Errorf("not signing: %s is not what %s builds here: %w", *sums, *tag, err)
	}
	msg := update.Message(*tag, body)
	if *pre {
		msg = update.PreMessage(*tag, body)
	}
	fmt.Fprintln(stdout, encode(ed25519.Sign(priv, msg)))
	return nil
}

// verify checks a signature file against the keys built into this tree, the
// same check a node makes.
func verify(args []string, stdout io.Writer) error {
	fs := flagSet("verify")
	tag := fs.String("tag", "", "release tag, vX.Y.Z")
	sums := fs.String("sums", "", "path of SHA256SUMS")
	sig := fs.String("sig", "", "path of SHA256SUMS.sig")
	pre := fs.Bool("pre", false, "check a prerelease (testing) signature instead of a release one")
	if err := parse(fs, args, tag, sums, sig); err != nil {
		return err
	}
	if err := checkTag(*tag); err != nil {
		return err
	}
	body, err := os.ReadFile(*sums)
	if err != nil {
		return err
	}
	lines, err := os.ReadFile(*sig)
	if err != nil {
		return err
	}
	check, kind := update.Verify, "release"
	if *pre {
		check, kind = update.VerifyPre, "prerelease (testing only)"
	}
	if err := check(*tag, body, lines); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "ok: %s is signed by a trusted key as a %s\n", *tag, kind)
	return nil
}

// checkKeys fails unless the tree holds at least one key and every entry is a
// valid key, so a tag cannot be cut from a tree no node could check against.
func checkKeys(args []string, stdout io.Writer) error {
	if len(args) != 0 {
		return errUsage
	}
	if len(update.TrustedKeys) == 0 {
		return errors.New("update.TrustedKeys is empty: add a public key to internal/update/keys.go before a tag")
	}
	for i, s := range update.TrustedKeys {
		if _, err := update.ParseKey(s); err != nil {
			return fmt.Errorf("update.TrustedKeys[%d] %q is not a valid ed25519 public key: %w", i, s, err)
		}
	}
	fmt.Fprintf(stdout, "ok: %d trusted release key(s)\n", len(update.TrustedKeys))
	return nil
}

func flagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard) // run reports the error once, with the usage
	return fs
}

// parse reads the flags and requires every one of them to be set.
func parse(fs *flag.FlagSet, args []string, required ...*string) error {
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w\n%s", err, usage)
	}
	if fs.NArg() != 0 {
		return errUsage
	}
	for _, v := range required {
		if *v == "" {
			return errUsage
		}
	}
	return nil
}

func checkTag(tag string) error {
	if !update.IsRelease(tag) {
		return fmt.Errorf("%q is not a release tag, want vX.Y.Z", tag)
	}
	return nil
}

func readKey(path string) (ed25519.PrivateKey, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	seed, err := base64.StdEncoding.Strict().DecodeString(strings.TrimSpace(string(b)))
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("%s is not a key file from keygen", path)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func encode(b []byte) string {
	return base64.StdEncoding.EncodeToString(b)
}
