package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewer(t *testing.T) {
	for _, tc := range []struct {
		latest, current string
		want            bool
	}{
		{"v0.3.1", "v0.3.0", true},
		{"v0.10.0", "v0.9.9", true},
		{"v1.0.0", "v0.99.99", true},
		{"v0.3.0", "v0.3.0", false},
		{"v0.2.9", "v0.3.0", false},
		{"v0.3.0", "v0.10.0", false},
		{"v0.3.0", "dev", false},
		{"v0.3.0", "v0.3", false},
		{"0.3.0", "v0.2.0", false},
		{"v0.3.0-rc1", "v0.2.0", false},
	} {
		if got := Newer(tc.latest, tc.current); got != tc.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", tc.latest, tc.current, got, tc.want)
		}
	}
}

func TestAssetName(t *testing.T) {
	// The four targets scripts/release.sh builds. Renaming one of these
	// without updating assetName breaks self-update for that platform.
	for _, tc := range []struct{ goos, arch, want string }{
		{"linux", "amd64", "bitllm-linux-amd64"},
		{"linux", "arm64", "bitllm-linux-arm64"},
		{"darwin", "arm64", "bitllm-darwin-arm64"},
		{"windows", "amd64", "bitllm-windows-amd64.exe"},
	} {
		if got := assetName(tc.goos, tc.arch); got != tc.want {
			t.Errorf("assetName(%q, %q) = %q, want %q", tc.goos, tc.arch, got, tc.want)
		}
	}
	for _, tc := range []struct{ goos, arch string }{
		{"darwin", "amd64"}, {"windows", "arm64"}, {"linux", "386"},
	} {
		if got := assetName(tc.goos, tc.arch); got != "" {
			t.Errorf("assetName(%q, %q) = %q, want no asset", tc.goos, tc.arch, got)
		}
	}
	if got, want := AssetName(), assetName(runtime.GOOS, runtime.GOARCH); got != want {
		t.Errorf("AssetName() = %q, want %q", got, want)
	}
}

func TestIsRelease(t *testing.T) {
	for _, s := range []string{"v0.3.0", "v10.20.30"} {
		if !IsRelease(s) {
			t.Errorf("IsRelease(%q) = false", s)
		}
	}
	for _, s := range []string{"dev", "ci-abc1234", "v0.3", "v0.3.0-rc1", "v0.3.0.1", "0.3.0", ""} {
		if IsRelease(s) {
			t.Errorf("IsRelease(%q) = true", s)
		}
	}
}

func TestTagFromPath(t *testing.T) {
	for _, tc := range []struct{ path, want string }{
		{"/bitllm-org/bitllm/releases/download/v0.3.0/SHA256SUMS", "v0.3.0"},
		{"/bitllm-org/bitllm/releases/download/v1.2.3/bitllm-linux-amd64", "v1.2.3"},
		{"/bitllm-org/bitllm/releases/latest/download/SHA256SUMS", ""},
		{"/bitllm-org/bitllm/releases/download/main/SHA256SUMS", ""},
		{"/nothing/here", ""},
	} {
		if got := tagFromPath(tc.path); got != tc.want {
			t.Errorf("tagFromPath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestParseSums(t *testing.T) {
	body := "aa" + strings.Repeat("0", 62) + "  bitllm-linux-amd64\n" +
		strings.Repeat("b", 64) + " *bitllm-windows-amd64.exe\n" +
		"not a line\n" +
		strings.Repeat("c", 64) + "\n"
	sums := parseSums(body)
	if got := sums["bitllm-linux-amd64"]; got != "aa"+strings.Repeat("0", 62) {
		t.Errorf("linux sum = %q", got)
	}
	if got := sums["bitllm-windows-amd64.exe"]; got != strings.Repeat("b", 64) {
		t.Errorf("windows sum = %q", got)
	}
	if len(sums) != 2 {
		t.Errorf("parsed %d sums, want 2: %v", len(sums), sums)
	}
}

// release serves a fake release: a redirect for the checksum file, the file
// itself, its signature file if there is one, and one binary.
type release struct {
	tag       string
	asset     string
	bin       []byte
	sums      []byte
	server    *httptest.Server
	sumsHits  atomic.Int32
	assetHits atomic.Int32
}

// releaseOpts changes what the fake release serves.
type releaseOpts struct {
	// sig makes SHA256SUMS.sig from the checksum file. Nil, or nil returned,
	// is a 404.
	sig func(sums []byte) []byte
	// dropSig cuts the connection on SHA256SUMS.sig.
	dropSig bool
	// extraSums is more text in the checksum file.
	extraSums string
}

// newRelease serves a release signed by a key trusted for this test, as a real
// one is.
func newRelease(t *testing.T, tag string, bin []byte) *release {
	t.Helper()
	a := newSigner(t)
	trust(t, a.pub)
	return serveRelease(t, tag, bin, signed(a, tag))
}

func serveRelease(t *testing.T, tag string, bin []byte, o releaseOpts) *release {
	t.Helper()
	r := &release{tag: tag, asset: AssetName(), bin: bin}
	if r.asset == "" {
		t.Skip("no release asset for this platform")
	}
	sum := sha256.Sum256(bin)
	r.sums = []byte(hex.EncodeToString(sum[:]) + "  " + r.asset + "\n" + o.extraSums)
	var sig []byte
	if o.sig != nil {
		sig = o.sig(r.sums)
	}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == "/latest/download/SHA256SUMS":
			http.Redirect(w, req, "/releases/download/"+r.tag+"/SHA256SUMS", http.StatusFound)
		case req.URL.Path == "/releases/download/"+r.tag+"/SHA256SUMS":
			r.sumsHits.Add(1)
			w.Write(r.sums)
		case req.URL.Path == "/releases/download/"+r.tag+"/SHA256SUMS.sig":
			if o.dropSig {
				panic(http.ErrAbortHandler)
			}
			if sig == nil {
				http.NotFound(w, req)
				return
			}
			w.Write(sig)
		case req.URL.Path == "/releases/download/"+r.tag+"/"+r.asset:
			r.assetHits.Add(1)
			w.Write(r.bin)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(r.server.Close)
	return r
}

// client enforces signatures the way New does.
func (r *release) client() *Client {
	return &Client{
		Sums:             r.server.URL + "/latest/download/SHA256SUMS",
		Asset:            r.server.URL + "/releases/download/%s/%s",
		HTTP:             r.server.Client(),
		RequireSignature: requireSignature,
	}
}

// script is a stand-in for a release binary: it answers --version with tag.
// Padded past minSize so the size check is exercised as it is in production.
func script(tag string) []byte {
	b := []byte("#!/bin/sh\necho bitllm " + tag + "\n#")
	return append(b, bytes.Repeat([]byte("x"), minSize)...)
}

func TestLatest(t *testing.T) {
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	rel, err := r.client().Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rel.Tag != "v9.9.9" || rel.Asset != AssetName() || len(rel.Sha256) != 64 {
		t.Fatalf("Latest = %+v", rel)
	}
}

func TestLatestNoChecksumForAsset(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.Contains(req.URL.Path, "/latest/") {
			http.Redirect(w, req, "/releases/download/v1.0.0/SHA256SUMS", http.StatusFound)
			return
		}
		fmt.Fprint(w, strings.Repeat("a", 64)+"  bitllm-other-arch\n")
	}))
	defer srv.Close()
	c := &Client{Sums: srv.URL + "/latest/download/SHA256SUMS", Asset: srv.URL + "/releases/download/%s/%s", HTTP: srv.Client()}
	if _, err := c.Latest(context.Background()); err == nil {
		t.Fatal("Latest accepted a checksum file without our asset")
	}
}

func TestFetch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	rel := Release{Tag: r.tag, Asset: r.asset, Sha256: fmt.Sprintf("%x", sha256.Sum256(r.bin)), Signature: SigOK}
	dir := t.TempDir()
	path, err := r.client().Fetch(context.Background(), rel, dir)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(path) != dir {
		t.Errorf("temp file %s is not in %s", path, dir)
	}
	b, _ := os.ReadFile(path)
	if string(b) != string(r.bin) {
		t.Errorf("downloaded %q, want %q", b, r.bin)
	}
	if fi, _ := os.Stat(path); fi.Mode()&0o100 == 0 {
		t.Errorf("mode %v is not executable", fi.Mode())
	}
}

func TestFetchRejectsBadChecksum(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	rel := Release{Tag: r.tag, Asset: r.asset, Sha256: strings.Repeat("0", 64), Signature: SigOK}
	dir := t.TempDir()
	if _, err := r.client().Fetch(context.Background(), rel, dir); err == nil {
		t.Fatal("Fetch accepted a bad checksum")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("temp file left behind: %v", entries)
	}
}

func TestFetchRejectsWrongVersion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	bin := script("v0.0.1")
	r := newRelease(t, "v9.9.9", bin)
	rel := Release{Tag: r.tag, Asset: r.asset, Sha256: fmt.Sprintf("%x", sha256.Sum256(bin)), Signature: SigOK}
	if _, err := r.client().Fetch(context.Background(), rel, t.TempDir()); err == nil {
		t.Fatal("Fetch accepted a binary that reports another version")
	}
}

func TestSwapKeepsPrevious(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "bitllm")
	src := filepath.Join(dir, "bitllm-new")
	os.WriteFile(dst, []byte("old"), 0o755)
	os.WriteFile(src, []byte("new"), 0o755)
	if err := Swap(src, dst); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "new" {
		t.Errorf("target = %q, want new", b)
	}
	if b, _ := os.ReadFile(PrevPath(dst)); string(b) != "old" {
		t.Errorf("previous = %q, want old", b)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Errorf("source still exists: %v", err)
	}
}

func TestPrevPath(t *testing.T) {
	if got := PrevPath("/home/u/.local/bin/bitllm"); got != "/home/u/.local/bin/bitllm.prev" {
		t.Errorf("PrevPath = %q", got)
	}
	if got := PrevPath(`C:\bitllm\bitllm.exe`); got != `C:\bitllm\bitllm.prev.exe` {
		t.Errorf("PrevPath(.exe) = %q", got)
	}
}

// runnerFor builds a Runner against a fake release, with target standing in
// for the running binary.
func runnerFor(t *testing.T, r *release, dir, target string) *Runner {
	t.Helper()
	return &Runner{
		Current:    "v0.3.0",
		Executable: target,
		DataDir:    dir,
		Client:     r.client(),
		Poll:       time.Millisecond,
		CacheFor:   time.Minute,
		Logf:       t.Logf,
	}
}

func TestRunnerLetsDevBuildAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)
	run.Current = "dev"
	var restarted atomic.Bool
	run.Restart = func(string) error { restarted.Store(true); return nil }

	run.once(context.Background())

	if restarted.Load() {
		t.Error("a dev build restarted itself")
	}
	if b, _ := os.ReadFile(target); string(b) != "old" {
		t.Errorf("dev build changed its binary: %q", b)
	}
}

func TestRunnerUpdatesWhenIdle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)

	var calls atomic.Int32
	run.Idle = func() bool { return calls.Add(1) >= 3 }
	var restarted atomic.Bool
	run.Restart = func(path string) error {
		if path != target {
			t.Errorf("restarted into %q, want %q", path, target)
		}
		restarted.Store(true)
		return nil
	}

	run.once(context.Background())

	if !restarted.Load() {
		t.Fatal("did not restart after the node went idle")
	}
	if b, _ := os.ReadFile(target); string(b) != string(script("v9.9.9")) {
		t.Errorf("target = %q, want the new release", b)
	}
	if st := run.Status(); st["applied"] != "v9.9.9" || st["latest"] != "v9.9.9" {
		t.Errorf("status = %v", st)
	}
}

// While the node stays busy, short of MaxIdleWait, the new binary is in place
// and nothing restarts: only the end of the node stops the wait.
func TestRunnerUpdatesButKeepsServing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	polls := 0
	run.Idle = func() bool {
		if polls++; polls == 100 {
			cancel() // the node shuts down, still busy
		}
		return false
	}
	run.Restart = func(string) error {
		t.Error("restarted while busy")
		return nil
	}

	run.once(ctx)

	if polls < 100 {
		t.Errorf("stopped waiting after %d polls, while still busy", polls)
	}

	if b, _ := os.ReadFile(target); string(b) != string(script("v9.9.9")) {
		t.Errorf("target = %q, want the new release in place for the next start", b)
	}
	if st := run.Status(); st["pending_restart"] != true {
		t.Errorf("status = %v, want pending_restart", st)
	}
}

// The deadline on a check and download does not apply to the wait after it.
func TestRunnerBusyPastTheDeadlineRestartsOnceIdle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)
	run.Timeout = 2 * time.Second
	var busySince time.Time
	sawPending := false
	run.Idle = func() bool {
		if busySince.IsZero() {
			busySince = time.Now()
		}
		if run.Status()["pending_restart"] == true {
			sawPending = true
		}
		return time.Since(busySince) > run.Timeout+200*time.Millisecond
	}
	restarts := 0
	run.Restart = func(string) error { restarts++; return nil }

	run.once(context.Background())

	if restarts != 1 {
		t.Errorf("restarted %d times, want once", restarts)
	}
	if !sawPending {
		t.Error("status did not show pending_restart during the wait")
	}
}

// One stuck client must not hold an update back forever: after MaxIdleWait of
// continuous waiting the node says so and restarts anyway.
func TestRunnerIdleCapRestartsAnyway(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)
	run.MaxIdleWait = 20 * time.Millisecond
	polls := 0
	run.Idle = func() bool { polls++; return false }
	restarts := 0
	run.Restart = func(path string) error {
		restarts++
		// It goes through the next start's check like any other restart.
		if got := run.loadState(); got.PendingTag != "v9.9.9" || got.From != "v0.3.0" || got.Attempts != 0 {
			t.Errorf("state at restart = %+v", got)
		}
		return nil
	}
	logs := captureLogs(run)

	run.once(context.Background())

	if restarts != 1 {
		t.Errorf("restarted %d times, want once", restarts)
	}
	if polls < 2 {
		t.Errorf("polled %d times, so it did not wait", polls)
	}
	if n := logs.count("restarting anyway"); n != 1 {
		t.Errorf("logged the cap %d times, want once: %v", n, logs.all())
	}
}

// A node that goes idle in time restarts without any mention of the cap.
func TestRunnerIdleBeforeTheCap(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)
	var calls atomic.Int32
	run.Idle = func() bool { return calls.Add(1) >= 3 }
	restarts := 0
	run.Restart = func(string) error { restarts++; return nil }
	logs := captureLogs(run)

	run.once(context.Background())

	if restarts != 1 {
		t.Errorf("restarted %d times, want once", restarts)
	}
	if n := logs.count("restarting anyway"); n != 0 {
		t.Errorf("logged the cap: %v", logs.all())
	}
}

// The end of the node beats the cap: nothing restarts on the way out.
func TestRunnerStoppedBeforeTheCapDoesNotRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	polls := 0
	run.Idle = func() bool {
		if polls++; polls == 3 {
			cancel()
		}
		return false
	}
	run.Restart = func(string) error { t.Error("restarted while stopping"); return nil }

	run.once(ctx)
}

func TestMaxIdleWaitDefaultsToADay(t *testing.T) {
	if got := (&Runner{}).maxIdleWait(); got != 24*time.Hour {
		t.Errorf("maxIdleWait = %v", got)
	}
}

// Where the platform cannot restart in place the binary is installed and the
// node carries on, without waiting and without repeating itself.
func TestRunnerWithoutRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)
	run.Idle = func() bool { return false }
	logs := captureLogs(run)

	run.once(context.Background())
	run.once(context.Background())

	if b, _ := os.ReadFile(target); string(b) != string(script("v9.9.9")) {
		t.Errorf("target = %q, want the new release", b)
	}
	if st := run.Status(); st["pending_restart"] != true {
		t.Errorf("status = %v, want pending_restart", st)
	}
	if n := logs.count("restart the node"); n != 1 {
		t.Errorf("logged the restart hint %d times, want once: %v", n, logs.all())
	}
	if r.assetHits.Load() != 1 {
		t.Errorf("downloaded %d times, want once", r.assetHits.Load())
	}
}

// appliedState is the state left behind after v9.9.9 was installed.
func appliedState(r *release) state {
	return state{
		Checked:   time.Now(),
		Latest:    r.tag,
		Asset:     r.asset,
		Sha256:    fmt.Sprintf("%x", sha256.Sum256(r.bin)),
		Signature: SigOK,
		Applied:   r.tag,
	}
}

// A node that was installed but never restarted picks the wait up again,
// without downloading anything.
func TestRunnerResumesWhenAlreadyApplied(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, r.bin, 0o755)
	run := runnerFor(t, r, dir, target)
	run.saveState(appliedState(r))
	var calls atomic.Int32
	run.Idle = func() bool { return calls.Add(1) >= 3 }
	restarts := 0
	run.Restart = func(path string) error {
		if path != target {
			t.Errorf("restarted into %q, want %q", path, target)
		}
		restarts++
		return nil
	}

	run.once(context.Background())

	if restarts != 1 {
		t.Errorf("restarted %d times, want once", restarts)
	}
	if calls.Load() < 3 {
		t.Errorf("restarted after %d idle checks, without waiting for idle", calls.Load())
	}
	if r.assetHits.Load() != 0 {
		t.Errorf("downloaded %d times, want none", r.assetHits.Load())
	}
}

// A release already on disk does not need the release page to be up.
func TestRunnerResumesWithoutTheNetwork(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, r.bin, 0o755)
	run := runnerFor(t, r, dir, target)
	st := appliedState(r)
	st.Checked = time.Now().Add(-time.Hour)
	run.saveState(st)
	restarts := 0
	run.Restart = func(string) error { restarts++; return nil }
	r.server.Close()

	run.once(context.Background())

	if restarts != 1 {
		t.Errorf("restarted %d times, want once", restarts)
	}
}

// Nothing resumes once the node already runs that release, or a later one.
func TestRunnerDoesNotResumeWhenCurrent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, r.bin, 0o755)
	run := runnerFor(t, r, dir, target)
	run.Current = "v9.9.9"
	run.saveState(appliedState(r))
	run.Restart = func(string) error {
		t.Error("restarted a node that is already current")
		return nil
	}

	run.once(context.Background())

	if st := run.Status(); st["pending_restart"] != nil {
		t.Errorf("status = %v, want no pending_restart", st)
	}
}

// A binary replaced by hand is not the release the state names. Restarting
// into it would start the same check over, so it is fetched again instead.
func TestRunnerHandReplacedBinaryIsFetchedAgain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, script("v0.3.0"), 0o755)
	run := runnerFor(t, r, dir, target)
	run.saveState(appliedState(r))
	restarts := 0
	run.Restart = func(path string) error {
		restarts++
		if err := runsAs(context.Background(), path, "v9.9.9"); err != nil {
			t.Errorf("restarted into the wrong binary: %v", err)
		}
		return nil
	}

	run.once(context.Background())

	if restarts != 1 {
		t.Errorf("restarted %d times, want once", restarts)
	}
	if r.assetHits.Load() != 1 {
		t.Errorf("downloaded %d times, want once", r.assetHits.Load())
	}
	if got := run.loadState().Applied; got != "v9.9.9" {
		t.Errorf("state applied = %q, want v9.9.9", got)
	}
}

// When it cannot be fetched again, the node stays where it is, with no restart
// now or at the next check.
func TestRunnerHandReplacedBinaryDoesNotLoop(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	own := script("v0.3.0")
	os.WriteFile(target, own, 0o755)
	run := runnerFor(t, r, dir, target)
	run.saveState(appliedState(r))
	run.Restart = func(string) error {
		t.Error("restarted into a binary that is not the release")
		return nil
	}
	r.server.Close()

	run.once(context.Background())
	run.once(context.Background())

	if got := run.loadState().Applied; got != "" {
		t.Errorf("state applied = %q, want it cleared", got)
	}
	if st := run.Status(); st["applied"] != nil || st["pending_restart"] != nil {
		t.Errorf("status = %v, want no applied and no pending_restart", st)
	}
	if b, _ := os.ReadFile(target); string(b) != string(own) {
		t.Error("the binary changed")
	}
}

// A restart that fails is tried again at the next regular check, once per
// check, and not in a loop.
func TestRunnerFailedRestartWaitsForTheNextCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)
	run.Idle = func() bool { return true }
	restarts := 0
	run.Restart = func(string) error { restarts++; return fmt.Errorf("exec failed") }
	logs := captureLogs(run)

	run.once(context.Background())
	if restarts != 1 {
		t.Fatalf("restarted %d times in one check, want once", restarts)
	}
	if n := logs.count("exec failed"); n != 1 {
		t.Errorf("logged the failure %d times, want once: %v", n, logs.all())
	}
	if st := run.Status(); st["pending_restart"] != true {
		t.Errorf("status = %v, want pending_restart", st)
	}

	run.once(context.Background())
	if restarts != 2 {
		t.Errorf("restarted %d times after a second check, want 2", restarts)
	}
	if r.assetHits.Load() != 1 {
		t.Errorf("downloaded %d times, want once", r.assetHits.Load())
	}
}

func TestRunnerFailedRestartDoesNotSpin(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)
	run.After = time.Millisecond
	run.Every = time.Hour
	run.Idle = func() bool { return true }
	var restarts atomic.Int32
	run.Restart = func(string) error { restarts.Add(1); return fmt.Errorf("exec failed") }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { run.Run(ctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for restarts.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // Poll is 1 ms, so a spin would show here
	cancel()
	<-done

	if got := restarts.Load(); got != 1 {
		t.Errorf("restarted %d times, want once until the next check", got)
	}
}

func TestRunnerCachesTheCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)
	run.Restart = func(string) error { return nil }
	run.Idle = func() bool { return true }

	run.once(context.Background())
	before := run.Status()["checked"]
	r.server.Close() // any second request would now fail

	run.once(context.Background())

	if after := run.Status()["checked"]; after != before {
		t.Errorf("checked time changed from %v to %v despite the cache", before, after)
	}
}

// logs collects a Runner's log lines.
type logs struct {
	mu    sync.Mutex
	lines []string
}

func captureLogs(run *Runner) *logs {
	l := &logs{}
	run.Logf = func(format string, args ...any) {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.lines = append(l.lines, fmt.Sprintf(format, args...))
	}
	return l
}

func (l *logs) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

func (l *logs) count(sub string) int {
	n := 0
	for _, line := range l.all() {
		if strings.Contains(line, sub) {
			n++
		}
	}
	return n
}

// A redirect loop ends in an error instead of following it forever.
func TestLatestTooManyRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, "/again", http.StatusFound)
	}))
	defer srv.Close()
	c := &Client{Sums: srv.URL + "/latest/download/SHA256SUMS", Asset: srv.URL + "/releases/download/%s/%s", HTTP: srv.Client()}
	_, err := c.Latest(context.Background())
	if err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Errorf("Latest = %v, want a redirect error", err)
	}
}

// The checksum file served without a redirect still names its tag in its URL.
func TestLatestTagFromFinalURL(t *testing.T) {
	const tag = "v9.9.9"
	r := newRelease(t, tag, script(tag))
	c := r.client()
	c.Sums = r.server.URL + "/releases/download/" + tag + "/SHA256SUMS"

	rel, err := c.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rel.Tag != tag {
		t.Errorf("Tag = %q, want %q", rel.Tag, tag)
	}
}

// A checksum file whose URL names no release tag cannot say which release it is.
func TestLatestNoTagInURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, strings.Repeat("a", 64)+"  "+AssetName()+"\n")
	}))
	defer srv.Close()
	c := &Client{Sums: srv.URL + "/SHA256SUMS", Asset: srv.URL + "/releases/download/%s/%s", HTTP: srv.Client()}
	_, err := c.Latest(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no version") {
		t.Errorf("Latest = %v, want no version in the URL", err)
	}
}

// A checksum URL that is not a URL is reported, not silently skipped.
func TestLatestInvalidSumsURL(t *testing.T) {
	c := &Client{Sums: "http://example.com/\x7f", Asset: DefaultAsset, HTTP: http.DefaultClient}
	_, err := c.Latest(context.Background())
	if err == nil || !strings.Contains(err.Error(), "latest release") {
		t.Errorf("Latest = %v, want the request error", err)
	}
}

// The same for Tag, whose URL comes from the Asset pattern.
func TestTagInvalidAssetURL(t *testing.T) {
	c := &Client{Sums: DefaultSums, Asset: "http://example.com/\x7f/%s/%s", HTTP: http.DefaultClient}
	_, err := c.Tag(context.Background(), "v9.9.9")
	if err == nil || !strings.Contains(err.Error(), "v9.9.9") {
		t.Errorf("Tag = %v, want the request error", err)
	}
}

// A checksum file cut off mid-body is an error, not a short file to parse.
func TestGetSumsTruncatedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("short"))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()
	body, _, err := getSums(context.Background(), srv.Client(), srv.URL)
	if err == nil {
		t.Fatal("getSums accepted a truncated body")
	}
	if len(body) != 0 {
		t.Errorf("body = %q, want none", body)
	}
}

// A signature file cut off mid-body counts as no signature.
func TestGetSigTruncatedBody(t *testing.T) {
	if AssetName() == "" {
		t.Skip("no release asset for this platform")
	}
	const tag = "v9.9.9"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/SHA256SUMS"):
			fmt.Fprint(w, strings.Repeat("a", 64)+"  "+AssetName()+"\n")
		case strings.HasSuffix(req.URL.Path, "/SHA256SUMS.sig"):
			w.Header().Set("Content-Length", "100")
			w.Write([]byte("sig"))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		default:
			http.NotFound(w, req)
		}
	}))
	defer srv.Close()
	c := &Client{
		Sums:  srv.URL + "/releases/download/" + tag + "/SHA256SUMS",
		Asset: srv.URL + "/releases/download/%s/%s",
		HTTP:  srv.Client(),
	}

	rel, err := c.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rel.Signature != SigMissing {
		t.Errorf("Signature = %q, want %q", rel.Signature, SigMissing)
	}
}

// A signature URL that cannot even be built counts as no signature too.
func TestGetSigInvalidURL(t *testing.T) {
	if AssetName() == "" {
		t.Skip("no release asset for this platform")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, strings.Repeat("a", 64)+"  "+AssetName()+"\n")
	}))
	defer srv.Close()
	c := &Client{
		Sums:  srv.URL + "/releases/download/v9.9.9/SHA256SUMS",
		Asset: "http://example.com/\x7f/%s/%s",
		HTTP:  srv.Client(),
	}

	rel, err := c.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rel.Signature != SigMissing {
		t.Errorf("Signature = %q, want %q", rel.Signature, SigMissing)
	}
}

func TestParseVersion(t *testing.T) {
	if v, ok := Parse("v1.2.3"); !ok || v != (Version{1, 2, 3}) {
		t.Errorf("Parse(v1.2.3) = %v, %v", v, ok)
	}
	if _, ok := Parse("v0.0.0"); !ok {
		t.Error("Parse(v0.0.0) rejected it")
	}
	// A component too large for an int is not a version.
	if _, ok := Parse("v99999999999999999999.0.0"); ok {
		t.Error("Parse accepted an overflowing component")
	}
}

func TestParseSumsRejectsNonHex(t *testing.T) {
	good := strings.Repeat("A", 64)
	body := strings.Repeat("z", 64) + "  bitllm-linux-amd64\n" +
		good + "  bitllm-darwin-arm64 extra\n" +
		good + "  bitllm-linux-arm64\n"
	sums := parseSums(body)
	if got := sums["bitllm-linux-arm64"]; got != strings.ToLower(good) {
		t.Errorf("linux-arm64 sum = %q, want %q", got, strings.ToLower(good))
	}
	if len(sums) != 1 {
		t.Errorf("parsed %d sums, want 1: %v", len(sums), sums)
	}
}

// An HTML error page is no release binary: too small, and nothing is left behind.
func TestFetchRejectsShortBinary(t *testing.T) {
	bin := []byte("#!/bin/sh\necho bitllm v9.9.9\n")
	r := newRelease(t, "v9.9.9", bin)
	rel := Release{Tag: r.tag, Asset: r.asset, Sha256: fmt.Sprintf("%x", sha256.Sum256(bin)), Signature: SigOK}
	dir := t.TempDir()
	if _, err := r.client().Fetch(context.Background(), rel, dir); err == nil || !strings.Contains(err.Error(), "not a release binary") {
		t.Errorf("Fetch = %v, want a size refusal", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("temp file left behind: %v", entries)
	}
}

// A stream longer than any release binary is cut off at the bound.
func TestFetchRejectsOversizedBinary(t *testing.T) {
	chunk := bytes.Repeat([]byte("x"), 1<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		for range maxSize/(1<<20) + 2 {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	c := &Client{Asset: srv.URL + "/%s/%s", HTTP: srv.Client(), RequireSignature: true}
	rel := Release{Tag: "v9.9.9", Asset: "bin", Sha256: strings.Repeat("0", 64), Signature: SigOK}
	dir := t.TempDir()

	if _, err := c.Fetch(context.Background(), rel, dir); err == nil || !strings.Contains(err.Error(), "not a release binary") {
		t.Errorf("Fetch = %v, want a size refusal", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("temp file left behind: %v", entries)
	}
}

// An asset URL that answers with an error status is reported with that status.
func TestFetchStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		http.NotFound(w, req)
	}))
	defer srv.Close()
	c := &Client{Asset: srv.URL + "/%s/%s", HTTP: srv.Client(), RequireSignature: true}
	rel := Release{Tag: "v9.9.9", Asset: "bitllm-linux-amd64", Sha256: strings.Repeat("0", 64), Signature: SigOK}

	if _, err := c.Fetch(context.Background(), rel, t.TempDir()); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("Fetch = %v, want the HTTP status", err)
	}
}

// A missing download directory is an error before anything is downloaded.
func TestFetchNeedsADirectory(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, "body")
	}))
	defer srv.Close()
	c := &Client{Asset: srv.URL + "/%s/%s", HTTP: srv.Client(), RequireSignature: true}
	rel := Release{Tag: "v9.9.9", Asset: "bin", Sha256: strings.Repeat("0", 64), Signature: SigOK}

	if _, err := c.Fetch(context.Background(), rel, filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("Fetch into a missing directory succeeded")
	}
}

// An asset URL that is not a URL is reported.
func TestFetchInvalidURL(t *testing.T) {
	c := &Client{Asset: "http://example.com/\x7f/%s/%s", HTTP: http.DefaultClient, RequireSignature: true}
	rel := Release{Tag: "v9.9.9", Asset: "bin", Signature: SigOK}

	if _, err := c.Fetch(context.Background(), rel, t.TempDir()); err == nil {
		t.Fatal("Fetch accepted an invalid URL")
	}
}

// A download cut off mid-body fails and leaves no partial temp file behind.
func TestFetchTruncatedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(minSize+100))
		w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()
	c := &Client{Asset: srv.URL + "/%s/%s", HTTP: srv.Client(), RequireSignature: true}
	rel := Release{Tag: "v9.9.9", Asset: "bin", Sha256: strings.Repeat("0", 64), Signature: SigOK}
	dir := t.TempDir()

	if _, err := c.Fetch(context.Background(), rel, dir); err == nil {
		t.Fatal("Fetch accepted a truncated body")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("temp file left behind: %v", entries)
	}
}

// runsAs needs a file that runs here and names the release it was fetched for.
func TestRunsAsFailures(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	dir := t.TempDir()
	if err := runsAs(context.Background(), filepath.Join(dir, "missing"), "v1.0.0"); err == nil {
		t.Error("runsAs accepted a binary that does not exist")
	}
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte("#!/bin/sh\necho bitllm v0.1.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := runsAs(context.Background(), bad, "v1.0.0"); err == nil || !strings.Contains(err.Error(), `want "bitllm v1.0.0"`) {
		t.Errorf("runsAs = %v, want the version mismatch", err)
	}
	noexec := filepath.Join(dir, "noexec")
	if err := os.WriteFile(noexec, []byte("#!/bin/sh\necho bitllm v1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := runsAs(context.Background(), noexec, "v1.0.0"); err == nil {
		t.Error("runsAs accepted a file that is not executable")
	}
}

func TestRunnerTimingDefaults(t *testing.T) {
	zero := &Runner{}
	for _, tc := range []struct {
		name string
		got  time.Duration
		want time.Duration
	}{
		{"after", zero.after(), 30 * time.Second},
		{"every", zero.every(), 6 * time.Hour},
		{"poll", zero.poll(), 5 * time.Second},
		{"cacheFor", zero.cacheFor(), 10 * time.Minute},
	} {
		if tc.got != tc.want {
			t.Errorf("%s default = %v, want %v", tc.name, tc.got, tc.want)
		}
	}
	set := &Runner{After: time.Second, Every: 2 * time.Second, Poll: 3 * time.Second, CacheFor: 4 * time.Second}
	if set.after() != time.Second || set.every() != 2*time.Second || set.poll() != 3*time.Second || set.cacheFor() != 4*time.Second {
		t.Errorf("configured durations not used: %v %v %v %v", set.after(), set.every(), set.poll(), set.cacheFor())
	}
}

func TestJitter(t *testing.T) {
	if got := jitter(0); got != 0 {
		t.Errorf("jitter(0) = %v, want 0", got)
	}
	if got := jitter(-5 * time.Second); got != -5*time.Second {
		t.Errorf("jitter(-5s) = %v, want -5s", got)
	}
	const d = time.Hour
	spread := d / 10
	for range 100 {
		if got := jitter(d); got < d-spread || got > d+spread {
			t.Fatalf("jitter(%v) = %v, outside [%v, %v]", d, got, d-spread, d+spread)
		}
	}
}

// Run builds the release client when it is given none, and keeps one it was given.
func TestRunNeedsAClient(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	run := &Runner{Current: "dev", After: time.Hour}
	run.Run(ctx)
	if run.Client == nil {
		t.Fatal("Run left Client nil")
	}
	c := run.Client
	if c.Sums != DefaultSums || c.Asset != DefaultAsset || c.HTTP == nil || c.RequireSignature != requireSignature {
		t.Errorf("Run built Client %+v, want the release client", c)
	}

	custom := &Client{Sums: "custom"}
	given := &Runner{Current: "dev", After: time.Hour, Client: custom}
	given.Run(ctx)
	if given.Client != custom {
		t.Error("Run replaced a Client it was given")
	}
}

// With no Logf the standard logger is used.
func TestLogfDefaultsToTheStandardLogger(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })

	(&Runner{}).logf("update: test %s", "line")

	if !strings.Contains(buf.String(), "update: test line") {
		t.Errorf("log output = %q, want the message", buf.String())
	}
}

// A failed check does not download or restart anything when nothing is applied.
func TestRunnerCheckFailureWithNothingApplied(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)
	st := appliedState(r)
	st.Checked = time.Now().Add(-time.Hour)
	st.Applied = ""
	run.saveState(st)
	run.Restart = func(string) error {
		t.Error("restarted though the check failed and nothing was applied")
		return nil
	}
	logs := captureLogs(run)
	r.server.Close()

	run.once(context.Background())

	wantFile(t, target, "old")
	if got := run.Status(); got["pending_restart"] != nil || got["applied"] != nil || got["latest"] != "v9.9.9" {
		t.Errorf("status = %v", got)
	}
	if got := run.loadState(); got.Applied != "" || got.Latest != "v9.9.9" {
		t.Errorf("state = %+v", got)
	}
	if n := logs.count("latest release"); n == 0 {
		t.Errorf("the check failure was not logged: %v", logs.all())
	}
}

// A binary that is not the applied release is fetched again; if the check that
// would have said what the latest release is failed along the way, the node
// stops there with the applied mark cleared.
func TestRunnerAppliedBinaryWrongWithCheckFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	own := script("v0.3.0")
	os.WriteFile(target, own, 0o755)
	run := runnerFor(t, r, dir, target)
	st := appliedState(r)
	st.Checked = time.Now().Add(-time.Hour)
	run.saveState(st)
	run.Restart = func(string) error {
		t.Error("restarted into an old binary")
		return nil
	}
	logs := captureLogs(run)
	r.server.Close()

	run.once(context.Background())

	if got := run.loadState().Applied; got != "" {
		t.Errorf("state applied = %q, want it cleared", got)
	}
	if st := run.Status(); st["applied"] != nil || st["pending_restart"] != nil {
		t.Errorf("status = %v, want nothing applied", st)
	}
	if n := logs.count("installing it again"); n != 1 {
		t.Errorf("logged the reinstall %d times, want once: %v", n, logs.all())
	}
	wantFile(t, target, string(own))
}

// While the node is stopping, a hand-replaced binary is not fetched again: the
// applied mark stays for the next start.
func TestRunnerAppliedBinaryWrongWhenStopping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, script("v0.3.0"), 0o755)
	run := runnerFor(t, r, dir, target)
	run.saveState(appliedState(r)) // recently checked, so no network
	run.Restart = func(string) error {
		t.Error("restarted while stopping")
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	run.once(ctx)

	if got := run.loadState().Applied; got != "v9.9.9" {
		t.Errorf("state applied = %q, want v9.9.9", got)
	}
	if got := run.Status()["applied"]; got != "v9.9.9" {
		t.Errorf("status applied = %v, want v9.9.9", got)
	}
	if r.assetHits.Load() != 0 {
		t.Errorf("downloaded %d times, want none", r.assetHits.Load())
	}
}

// A swap that fails leaves the running binary, the state and the directory as
// they were, with the downloaded file cleaned up.
func TestRunnerSwapFailureLeavesTheBinaryAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	run := runnerFor(t, r, dir, target)
	run.Restart = func(string) error {
		t.Error("restarted after a failed swap")
		return nil
	}
	logs := captureLogs(run)

	run.once(context.Background())

	if n := logs.count("cannot replace"); n != 1 {
		t.Errorf("logged the failed swap %d times, want once: %v", n, logs.all())
	}
	if fi, err := os.Stat(target); err != nil || !fi.IsDir() {
		t.Errorf("the target changed: %v", err)
	}
	if got := run.loadState().Applied; got != "" {
		t.Errorf("state applied = %q, want none", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".bitllm-update-") {
			t.Errorf("downloaded temp file left behind: %s", e.Name())
		}
	}
}

// A build from source never marks itself healthy in the state.
func TestMarkHealthyIgnoresBuildsFromSource(t *testing.T) {
	dir := t.TempDir()
	before := state{Healthy: "v0.5.0", Attempts: 2, PendingTag: "v0.5.1"}
	if err := writeState(dir, before); err != nil {
		t.Fatal(err)
	}
	run := &Runner{Current: "dev", DataDir: dir, Logf: t.Logf}

	run.markHealthy()

	got := run.loadState()
	if got.Healthy != before.Healthy || got.Attempts != before.Attempts || got.PendingTag != before.PendingTag {
		t.Errorf("state changed to %+v, want %+v", got, before)
	}
}

// With no data directory there is nothing to load or save, and no error to log.
func TestStateWithoutADataDir(t *testing.T) {
	run := &Runner{}
	logs := captureLogs(run)
	run.saveState(state{Latest: "v9.9.9"})
	got := run.loadState()
	if !got.Checked.IsZero() || got.Latest != "" || got.Applied != "" || len(got.Skip) != 0 || got.Attempts != 0 {
		t.Errorf("loadState = %+v, want empty", got)
	}
	if len(logs.all()) != 0 {
		t.Errorf("logged with no data dir: %v", logs.all())
	}
}

// A state that cannot be written is logged, not fatal.
func TestSaveStateLogsFailure(t *testing.T) {
	run := &Runner{DataDir: filepath.Join(t.TempDir(), "missing")}
	logs := captureLogs(run)

	run.saveState(state{Latest: "v9.9.9"})

	if n := logs.count("cannot save the update state"); n != 1 {
		t.Errorf("logged %d times, want once: %v", n, logs.all())
	}
}

// The state is saved even when the copy of the skip list cannot be removed.
func TestWriteStateSkipCopyRemovalFailure(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(skipPath(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skipPath(dir), "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := writeState(dir, state{Latest: "v9.9.9"}); err == nil {
		t.Fatal("writeState succeeded though the skip copy could not be removed")
	}
	b, err := os.ReadFile(statePath(dir))
	if err != nil || !strings.Contains(string(b), `"latest":"v9.9.9"`) {
		t.Errorf("state file = %q, %v; want it written", b, err)
	}
}

// A rename that cannot replace its target removes the temp file it wrote.
func TestWriteAtomicRenameFailure(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "target")
	if err := os.Mkdir(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := writeAtomic(dst, []byte("new")); err == nil {
		t.Fatal("writeAtomic replaced a non-empty directory")
	}
	if _, err := os.Stat(dst + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temp file left behind: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, "keep")); string(b) != "x" {
		t.Error("the directory was changed")
	}
}

// TestStatusShowsFailure: a node that cannot check or install says so in its
// status until a check works again.
func TestStatusShowsFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test binary is a shell script")
	}
	r := newRelease(t, "v9.9.9", script("v9.9.9"))
	dir := t.TempDir()
	target := filepath.Join(dir, "bitllm")
	os.WriteFile(target, []byte("old"), 0o755)
	run := runnerFor(t, r, dir, target)
	run.CacheFor = time.Nanosecond
	good := run.Client
	run.Client = &Client{Sums: "http://127.0.0.1:1/%s", Asset: "http://127.0.0.1:1/%s/%s", HTTP: &http.Client{}}

	run.once(context.Background())
	if st := run.Status(); st["error"] == nil {
		t.Fatalf("a failed check left no error: %v", st)
	}
	run.Client = good
	run.once(context.Background())
	if st := run.Status(); st["error"] != nil || st["applied"] != "v9.9.9" {
		t.Fatalf("after a good check: %v", st)
	}
}
