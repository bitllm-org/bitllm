package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/bitllm-org/bitllm/internal/update"
)

func trust(t *testing.T, keys ...string) {
	t.Helper()
	old := update.TrustedKeys
	update.TrustedKeys = keys
	t.Cleanup(func() { update.TrustedKeys = old })
}

// runOK runs a subcommand that has to succeed and returns its stdout.
func runOK(t *testing.T, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := run(args, &stdout, &stderr); code != 0 {
		t.Fatalf("%v: exit %d: %s", args, code, stderr.String())
	}
	return stdout.String()
}

// runFails runs a subcommand that has to exit 1 and returns its stderr.
func runFails(t *testing.T, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := run(args, &stdout, &stderr); code != 1 {
		t.Fatalf("%v: exit %d, want 1; stdout %q", args, code, stdout.String())
	}
	if stdout.Len() != 0 {
		t.Errorf("%v: printed %q on failure", args, stdout.String())
	}
	if stderr.Len() == 0 {
		t.Errorf("%v: failed without saying why", args)
	}
	return stderr.String()
}

// newKey runs keygen and returns the key file and the printed public key.
func newKey(t *testing.T) (file, pub string) {
	t.Helper()
	file = filepath.Join(t.TempDir(), "release.key")
	return file, strings.TrimSpace(runOK(t, "keygen", file))
}

func writeFile(t *testing.T, name string, body []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

var testSums = []byte(strings.Repeat("a", 64) + "  bitllm-linux-amd64\n")

func TestKeygenSignVerifyRoundTrip(t *testing.T) {
	key, pub := newKey(t)
	trust(t, pub)
	sums := writeFile(t, "SHA256SUMS", testSums)

	line := runOK(t, "sign", "--commit", testCommit, "--key", key, "--tag", "v1.2.3", "--sums", sums)
	if strings.Count(line, "\n") != 1 || !strings.HasSuffix(line, "\n") {
		t.Errorf("sign printed %q, want one line", line)
	}
	if err := update.Verify("v1.2.3", testSums, []byte(line)); err != nil {
		t.Errorf("update.Verify rejected what sign made: %v", err)
	}
	sig := writeFile(t, "SHA256SUMS.sig", []byte(line))
	runOK(t, "verify", "--tag", "v1.2.3", "--sums", sums, "--sig", sig)
}

func TestVerifyFails(t *testing.T) {
	key, pub := newKey(t)
	otherKey, otherPub := newKey(t)
	sums := writeFile(t, "SHA256SUMS", testSums)
	sig := writeFile(t, "SHA256SUMS.sig", []byte(runOK(t, "sign", "--commit", testCommit, "--key", key, "--tag", "v1.2.3", "--sums", sums)))
	otherSig := writeFile(t, "SHA256SUMS.sig", []byte(runOK(t, "sign", "--commit", testCommit, "--key", otherKey, "--tag", "v1.2.3", "--sums", sums)))
	empty := writeFile(t, "SHA256SUMS.sig", nil)
	tampered := writeFile(t, "SHA256SUMS", append(bytes.Clone(testSums), '\n'))

	for _, tc := range []struct {
		name, tag, sums, sig string
		keys                 []string
		want                 error
	}{
		{"another tag", "v1.2.4", sums, sig, []string{pub}, update.ErrSigBad},
		{"tampered sums", "v1.2.3", tampered, sig, []string{pub}, update.ErrSigBad},
		{"wrong key", "v1.2.3", sums, otherSig, []string{pub}, update.ErrSigBad},
		{"empty file", "v1.2.3", sums, empty, []string{pub}, update.ErrSigMissing},
		{"no keys", "v1.2.3", sums, sig, nil, update.ErrNoKeys},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trust(t, tc.keys...)
			got := runFails(t, "verify", "--tag", tc.tag, "--sums", tc.sums, "--sig", tc.sig)
			if !strings.Contains(got, tc.want.Error()) {
				t.Errorf("stderr = %q, want %q", got, tc.want)
			}
		})
	}

	trust(t, pub, otherPub)
	runOK(t, "verify", "--tag", "v1.2.3", "--sums", sums, "--sig", otherSig)
	runFails(t, "verify", "--tag", "v1.2.3", "--sums", sums, "--sig", filepath.Join(t.TempDir(), "absent"))
	runFails(t, "verify", "--tag", "main", "--sums", sums, "--sig", sig)
}

// Both admins' lines in one file verify, whichever key a node trusts.
func TestTwoSignaturesInOneFile(t *testing.T) {
	keyA, pubA := newKey(t)
	keyB, pubB := newKey(t)
	sums := writeFile(t, "SHA256SUMS", testSums)
	lines := runOK(t, "sign", "--commit", testCommit, "--key", keyA, "--tag", "v1.2.3", "--sums", sums) +
		runOK(t, "sign", "--commit", testCommit, "--key", keyB, "--tag", "v1.2.3", "--sums", sums)
	sig := writeFile(t, "SHA256SUMS.sig", []byte(lines))
	for _, pub := range []string{pubA, pubB} {
		trust(t, pub)
		runOK(t, "verify", "--tag", "v1.2.3", "--sums", sums, "--sig", sig)
	}
}

func TestKeygenFile(t *testing.T) {
	key, pub := newKey(t)
	if _, err := update.ParseKey(pub); err != nil {
		t.Errorf("keygen printed %q: %v", pub, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(key)
		if err != nil {
			t.Fatal(err)
		}
		if mode := fi.Mode().Perm(); mode != 0o600 {
			t.Errorf("key file mode = %o, want 600", mode)
		}
	}
	before, _ := os.ReadFile(key)
	if strings.Contains(string(before), pub) {
		t.Error("key file holds the public key instead of the private one")
	}
	runFails(t, "keygen", key)
	after, _ := os.ReadFile(key)
	if !bytes.Equal(before, after) {
		t.Error("keygen overwrote an existing key")
	}
}

func TestSignRefuses(t *testing.T) {
	key, _ := newKey(t)
	sums := writeFile(t, "SHA256SUMS", testSums)
	for _, tag := range []string{"main", "dev", "v1.2", "v1.2.3-rc1", "1.2.3"} {
		if got := runFails(t, "sign", "--commit", testCommit, "--key", key, "--tag", tag, "--sums", sums); !strings.Contains(got, "not a release tag") {
			t.Errorf("sign --tag %s: %q", tag, got)
		}
	}
	notKey := writeFile(t, "release.key", []byte("not a key\n"))
	runFails(t, "sign", "--commit", testCommit, "--key", notKey, "--tag", "v1.2.3", "--sums", sums)
	runFails(t, "sign", "--commit", testCommit, "--key", key, "--tag", "v1.2.3", "--sums", filepath.Join(t.TempDir(), "absent"))
}

func TestCheckKeys(t *testing.T) {
	_, pub := newKey(t)
	short := base64.StdEncoding.EncodeToString([]byte("too short"))

	trust(t)
	if got := runFails(t, "check-keys"); !strings.Contains(got, "empty") {
		t.Errorf("no keys: %q", got)
	}
	trust(t, pub, short)
	if got := runFails(t, "check-keys"); !strings.Contains(got, short) {
		t.Errorf("short key: %q", got)
	}
	trust(t, "not base64!")
	runFails(t, "check-keys")
	trust(t, pub)
	runOK(t, "check-keys")
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"nope"},
		{"keygen"},
		{"keygen", "a", "b"},
		{"sign"},
		{"sign", "--tag", "v1.2.3"},
		{"sign", "--bogus"},
		{"verify", "--tag", "v1.2.3"},
		{"check-keys", "extra"},
	} {
		got := runFails(t, args...)
		if !strings.Contains(got, "usage:") {
			t.Errorf("%v: stderr = %q, want usage", args, got)
		}
	}
}

var testCommit = strings.Repeat("c", 40)

// The real ones, before TestMain puts its own in their place.
var realCommitOf, realRebuild = commitOf, rebuild

// TestMain stands in for the build: tests sign testSums, and a real one takes
// minutes.
func TestMain(m *testing.M) {
	rebuild = func(string, string) ([]byte, error) { return testSums, nil }
	commitOf = func(string, string) (string, error) { return testCommit, nil }
	os.Exit(m.Run())
}

// TestSignComparesWithLocalBuild: no signature unless the published sums are
// exactly what the tag builds here.
func TestSignComparesWithLocalBuild(t *testing.T) {
	key, _ := newKey(t)
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	old := rebuild
	t.Cleanup(func() { rebuild = old })
	rebuild = func(string, string) ([]byte, error) { return []byte(a + "  linux\n" + b + "  darwin\n"), nil }
	try := func(body string, run func(*testing.T, ...string) string, extra ...string) string {
		return run(t, append([]string{"sign", "--commit", testCommit, "--key", key, "--tag", "v1.2.3", "--sums", writeFile(t, "SHA256SUMS", []byte(body))}, extra...)...)
	}
	try(b+"  darwin\n"+a+"  linux\n", runOK) // the order of lines means nothing
	for body, want := range map[string]string{
		a + "  linux\n" + a + "  darwin\n":                    "darwin is " + a,
		a + "  linux\n":                                       "darwin is missing",
		a + "  linux\n" + b + "  darwin\n" + b + "  extra\n":  "extra is not a release binary",
		a + "  linux\n" + b + "  darwin\n" + b + "  darwin\n": "comes twice",
		a + "  linux\n" + b + "  darwin\nhello\n":             "bad line",
		"": "bad line",
	} {
		for _, extra := range [][]string{nil, {"--pre"}} {
			if got := try(body, runFails, extra...); !strings.Contains(got, "not signing") || !strings.Contains(got, want) {
				t.Errorf("%q: %q, want %q", body, got, want)
			}
		}
	}
	rebuild = func(string, string) ([]byte, error) { return nil, errors.New("no such tag") }
	if got := try(string(testSums), runFails); !strings.Contains(got, "no such tag") {
		t.Errorf("a build that failed: %q", got)
	}
}

// repo is a git repository with the given files, tagged v1.2.3, and the process
// in it.
func repo(t *testing.T, files map[string]string) (git func(...string) string) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	git = func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet")
	for name, body := range files {
		os.MkdirAll(filepath.Dir(name), 0o755)
		if err := os.WriteFile(name, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-A")
	git("commit", "--quiet", "-m", "one")
	git("tag", "v1.2.3")
	return git
}

// TestOnlyTheNamedCommit: a tag is built only when the caller names its commit
// and that commit is in the history checked out here.
func TestOnlyTheNamedCommit(t *testing.T) {
	git := repo(t, map[string]string{"a": "1"})
	first := git("rev-parse", "HEAD")
	git("commit", "--quiet", "--allow-empty", "-m", "two")
	second := git("rev-parse", "HEAD")
	if got, err := realCommitOf("v1.2.3", first); err != nil || got != first {
		t.Fatalf("its commit named: %s, %v", got, err)
	}
	for _, want := range []string{"", second, first[:12], "v1.2.3"} {
		if _, err := realCommitOf("v1.2.3", want); err == nil {
			t.Errorf("--commit %q was taken for %s", want, first)
		}
	}
	if _, err := realCommitOf("v9.9.9", first); err == nil {
		t.Error("a tag that does not exist")
	}
	// A tag on a commit that never came to main.
	git("checkout", "--quiet", "--detach", first)
	git("commit", "--quiet", "--allow-empty", "-m", "aside")
	aside := git("rev-parse", "HEAD")
	git("tag", "v1.2.4")
	git("checkout", "--quiet", "--detach", second)
	if _, err := realCommitOf("v1.2.4", aside); err == nil || !strings.Contains(err.Error(), "history") {
		t.Errorf("a commit from elsewhere: %v", err)
	}
}

// TestBuildCannotReachTheKey runs release scripts that look for the key, a home
// directory and the network, or lead out of the sandbox, as a hostile tag could.
func TestBuildCannotReachTheKey(t *testing.T) {
	if exec.Command("bwrap", "--unshare-all", "--ro-bind", "/", "/", "true").Run() != nil {
		t.Skip("no bubblewrap here")
	}
	key, _ := newKey(t)
	goVer := strings.TrimPrefix(runtime.Version(), "go")
	build := func(t *testing.T, script string) ([]byte, error) {
		git := repo(t, map[string]string{
			"go.mod":             "module example.com/x\n\ngo " + goVer + "\n",
			"scripts/release.sh": "mkdir dist\nfor f in " + strings.Join(releaseBinaries, " ") + "; do echo $f > dist/$f; done\n" + script + "\ntrue\n",
		})
		return realRebuild("v1.2.3", git("rev-parse", "HEAD"))
	}
	t.Run("looks around", func(t *testing.T) {
		t.Setenv("SIGN_TEST_SECRET", "x")
		got, err := build(t, `{ cat "`+key+`" 2>/dev/null && echo KEY
  ls /home; ls /root 2>/dev/null; ls "/proc/`+strconv.Itoa(os.Getpid())+`/root" 2>/dev/null
  env | grep SIGN_TEST
  (exec 3<>/dev/tcp/1.1.1.1/53) 2>/dev/null && echo NETWORK
  go version | grep -c "go`+goVer+`"
} > dist/bitllm-linux-amd64`)
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("%x  bitllm-linux-amd64\n", sha256.Sum256([]byte("build\n1\n"))); !strings.Contains(string(got), want) {
			t.Fatalf("the build saw more than its source and Go:\n%s", got)
		}
	})
	t.Run("its own sums count for nothing", func(t *testing.T) {
		got, err := build(t, `echo "`+strings.Repeat("a", 64)+`  bitllm-linux-amd64" > dist/SHA256SUMS`)
		if err != nil || strings.Contains(string(got), "aaaa") || strings.Count(string(got), "\n") != len(releaseBinaries) {
			t.Fatalf("%v:\n%s", err, got)
		}
	})
	secret, _ := os.ReadFile(key)
	for name, script := range map[string]string{
		"a link to the key":    `ln -sf "` + key + `" dist/bitllm-linux-amd64`,
		"dist is a link":       `rm -r dist; ln -s "` + filepath.Dir(key) + `" dist`,
		"a binary is missing":  `rm dist/bitllm-linux-arm64`,
		"a binary is a device": `rm dist/bitllm-linux-arm64; mkfifo dist/bitllm-linux-arm64`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := build(t, script)
			if err == nil || !strings.Contains(err.Error(), "the build left no") || strings.Contains(err.Error()+string(got), strings.TrimSpace(string(secret))) {
				t.Fatalf("%v:\n%s", err, got)
			}
		})
	}
}

// TestSignKeepsItsOpenFiles: a build cannot read what the signer was started
// with open, be it the key or the directory it is in.
func TestSignKeepsItsOpenFiles(t *testing.T) {
	if exec.Command("bwrap", "--unshare-all", "--ro-bind", "/", "/", "true").Run() != nil {
		t.Skip("no bubblewrap here")
	}
	key, _ := newKey(t)
	git := repo(t, map[string]string{
		"go.mod": "module example.com/x\n\ngo " + strings.TrimPrefix(runtime.Version(), "go") + "\n",
		"scripts/release.sh": "mkdir dist\nfor f in " + strings.Join(releaseBinaries, " ") + `; do echo $f > dist/$f; done
for fd in /proc/$$/fd/*; do
  case ${fd##*/} in 0|1|2|255) continue ;; esac
  [ -p $fd ] && continue # bash's own copy of its output
  cat $fd $fd/` + filepath.Base(key) + ` 2>/dev/null
done >> dist/bitllm-linux-amd64
true
`,
	})
	var want strings.Builder
	for _, name := range releaseBinaries {
		fmt.Fprintf(&want, "%x  %s\n", sha256.Sum256([]byte(name+"\n")), name)
	}
	sums := writeFile(t, "SHA256SUMS", []byte(want.String()))
	// The shell opens the files the way a caller would leave them open, and no
	// Go code marks them close-on-exec.
	cmd := exec.Command("bash", "-c", `exec 7<"$1" 8<"$(dirname "$1")"; exec "$2" -test.run='^TestSignHelper$'`, "bash", key, os.Args[0])
	cmd.Env = append(os.Environ(), "SIGN_HELPER="+strings.Join([]string{"sign", "--commit", git("rev-parse", "HEAD"), "--key", key, "--tag", "v1.2.3", "--sums", sums}, "\n"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

// TestSignHelper is the signer as a process of its own.
func TestSignHelper(t *testing.T) {
	args := os.Getenv("SIGN_HELPER")
	if args == "" {
		t.Skip("run by TestSignKeepsItsOpenFiles")
	}
	rebuild, commitOf = realRebuild, realCommitOf
	runOK(t, strings.Split(args, "\n")...)
}

// TestNoLinksInTheCommit: go.sum as a link would have the go command write
// outside the checkout.
func TestNoLinksInTheCommit(t *testing.T) {
	outside := writeFile(t, "outside", []byte("mine\n"))
	git := repo(t, map[string]string{"go.mod": "module example.com/x\n\ngo " + strings.TrimPrefix(runtime.Version(), "go") + "\n", "sub/a": "1"})
	if err := noLinks(".", git("rev-parse", "HEAD")); err != nil {
		t.Fatalf("a commit without links: %v", err)
	}
	for _, name := range []string{"go.sum", "sub/a link"} {
		if err := os.Symlink(outside, name); err != nil {
			t.Skip(err)
		}
		git("add", "-A")
		git("commit", "--quiet", "-m", "link")
		git("tag", "--force", "v1.2.3")
		if err := noLinks(".", git("rev-parse", "HEAD")); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
		if runtime.GOOS == "linux" && exec.Command("bwrap", "--version").Run() == nil {
			if _, err := realRebuild("v1.2.3", git("rev-parse", "HEAD")); err == nil || !strings.Contains(err.Error(), "symbolic link") {
				t.Errorf("%s: built anyway: %v", name, err)
			}
		}
		git("rm", "--quiet", name)
	}
}
