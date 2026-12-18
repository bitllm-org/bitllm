package models

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// writeTree writes files (slash-separated paths relative to dir) under dir.
func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// expectedHash is the hash HashModel documents: the sha256 of the lines
// "<sha256 of file>  <path>\n" for the weight files, sorted by path.
func expectedHash(files map[string]string) string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	all := sha256.New()
	for _, name := range names {
		sum := sha256.Sum256([]byte(files[name]))
		fmt.Fprintf(all, "%x  %s\n", sum, name)
	}
	return hex.EncodeToString(all.Sum(nil))
}

// Manifest must be exactly the embedded models.json: the node and the README
// read the same table, and a decoding bug would change what names mean.
func TestManifestMatchesEmbeddedJSON(t *testing.T) {
	var fromFile map[string]Info
	if err := json.Unmarshal(modelsJSON, &fromFile); err != nil {
		t.Fatalf("models.json is not a table of Info: %v", err)
	}
	if len(Manifest) == 0 {
		t.Fatal("the manifest is empty")
	}
	if len(Manifest) != len(fromFile) || !reflect.DeepEqual(Manifest, fromFile) {
		t.Fatalf("Manifest = %+v, models.json = %+v", Manifest, fromFile)
	}
	for name := range Manifest {
		if name == "" || strings.TrimSpace(name) != name {
			t.Errorf("manifest has the malformed name %q", name)
		}
	}
}

// The canonical entries must say how a client asks for a checkable answer:
// thinking off for the DeepSeek and Qwen names, and the sampling the nvfp4
// server forces instead of the client's.
func TestManifestEntries(t *testing.T) {
	for name, key := range map[string]string{
		"deepseek-v4.1-flash-1017":            "thinking",
		"deepseek-v4.1-flash-1017-heretic":    "thinking",
		"deepseek-v4.1-flash-1214-uncensored": "thinking",
		"qwen3.8-flash-next-fp4-alesha":       "enable_thinking",
		"qwen3.8-flash-next-nvfp4-lil":        "enable_thinking",
	} {
		mi, ok := Manifest[name]
		if !ok {
			t.Fatalf("the manifest has no %q", name)
		}
		kw, ok := mi.Extra["chat_template_kwargs"].(map[string]any)
		if !ok {
			t.Fatalf("%s: no chat_template_kwargs in %v", name, mi.Extra)
		}
		if v, ok := kw[key].(bool); !ok || v {
			t.Errorf("%s: chat_template_kwargs.%s = %v, want false", name, key, kw[key])
		}
		if name != "qwen3.8-flash-next-nvfp4-lil" && mi.Sampling != nil {
			t.Errorf("%s: unexpected sampling %+v", name, mi.Sampling)
		}
	}

	lil := Manifest["qwen3.8-flash-next-nvfp4-lil"]
	if lil.Sampling == nil {
		t.Fatal("qwen3.8-flash-next-nvfp4-lil: no sampling")
	}
	if lil.Sampling.Temperature != 1.0 || lil.Sampling.TopP != 0.95 {
		t.Fatalf("qwen3.8-flash-next-nvfp4-lil: sampling %+v, want temperature 1 top_p 0.95", *lil.Sampling)
	}

	// Any weights a name records must be usable as a --weights claim, and any
	// sampling must be a valid sampling pair.
	for name, mi := range Manifest {
		if mi.Weights != "" && !ValidHash(mi.Weights) {
			t.Errorf("%s: weights %q is not a sha256", name, mi.Weights)
		}
		if s := mi.Sampling; s != nil {
			if math.IsNaN(s.Temperature) || s.Temperature < 0 {
				t.Errorf("%s: sampling temperature %v", name, s.Temperature)
			}
			if math.IsNaN(s.TopP) || s.TopP <= 0 || s.TopP > 1 {
				t.Errorf("%s: sampling top_p %v", name, s.TopP)
			}
		}
	}
}

func TestWeightFile(t *testing.T) {
	for _, name := range []string{
		"model.safetensors", "model-00001-of-00002.safetensors", "model.gguf",
		"pytorch_model.bin", "consolidated.00.pt", "model.pth", "weights.npz",
	} {
		if !weightFile(name) {
			t.Errorf("weightFile(%q) = false, want true", name)
		}
	}
	for _, name := range []string{
		"", "model", "config.json", "tokenizer.json", "README.md", "tokenizer.model",
		"model.safetensors.json", "model.safetensors.bak", "model.bin.tmp", "model.bin.gz",
		"model.SAFETENSORS", "model.GGUF", "model.Bin", "safetensors", "bin",
	} {
		if weightFile(name) {
			t.Errorf("weightFile(%q) = true, want false", name)
		}
	}
}

// The hash must be exactly sha256 over the sorted "<file sha256>  <path>"
// lines, with slash-separated paths relative to dir: two machines storing the
// same files in different directories must agree.
func TestHashModelFormat(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		// "a.bin" sorts before "a/..." as whole paths, though WalkDir visits
		// the directory "a" first: the final sort must be by path.
		"a.bin":           "root weights",
		"a/z.safetensors": "nested weights",
		"sub/model.gguf":  "gguf weights",
		"sub/deep/w.pth":  "deep weights",
	}
	dir := t.TempDir()
	writeTree(t, dir, files)
	got, n, err := HashModel(dir)
	if err != nil {
		t.Fatalf("HashModel: %v", err)
	}
	if n != len(files) {
		t.Fatalf("HashModel counted %d files, want %d", n, len(files))
	}
	if !ValidHash(got) {
		t.Fatalf("HashModel returned %q, not a sha256", got)
	}
	if want := expectedHash(files); got != want {
		t.Fatalf("HashModel = %s, want %s", got, want)
	}

	// The same files under a different directory hash the same: no absolute
	// path goes into the hash.
	other := t.TempDir()
	writeTree(t, other, files)
	if h2, n2, err := HashModel(other); err != nil || h2 != got || n2 != n {
		t.Fatalf("HashModel in another directory = %s (%d files, %v), want %s (%d files)", h2, n2, err, got, n)
	}
}

// Only weight files are hashed: configs and tokenizers are left out, and so
// are directories that merely end in a weight extension.
func TestHashModelIgnoresNonWeightFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"model.bin":              "weights",
		"config.json":            "{}",
		"tokenizer.json":         "{}",
		"README.md":              "hello",
		"MODEL.SAFETENSORS":      "uppercase extension",
		"model.safetensors.bak":  "backup",
		"weights.bin/README.txt": "a directory named like a weight file",
	})
	got, n, err := HashModel(dir)
	if err != nil {
		t.Fatalf("HashModel: %v", err)
	}
	if n != 1 {
		t.Fatalf("HashModel counted %d files, want 1", n)
	}
	if want := expectedHash(map[string]string{"model.bin": "weights"}); got != want {
		t.Fatalf("HashModel = %s, want the hash of model.bin alone (%s)", got, want)
	}

	// Editing and adding non-weight files changes nothing.
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"x":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tokenizer.model"), []byte("vocab"), 0o644); err != nil {
		t.Fatal(err)
	}
	if h2, n2, err := HashModel(dir); err != nil || h2 != got || n2 != n {
		t.Fatalf("a non-weight change moved the hash: %s (%d, %v), want %s", h2, n2, err, got)
	}
}

// The hash must change when the weights change, wherever they are stored.
func TestHashModelSensitivity(t *testing.T) {
	t.Parallel()
	hashOf := func(t *testing.T, files map[string]string) (string, int) {
		t.Helper()
		dir := t.TempDir()
		writeTree(t, dir, files)
		h, n, err := HashModel(dir)
		if err != nil {
			t.Fatalf("HashModel: %v", err)
		}
		return h, n
	}

	base, _ := hashOf(t, map[string]string{"m.safetensors": "abc"})
	if h, _ := hashOf(t, map[string]string{"m.safetensors": "abc"}); h != base {
		t.Errorf("identical weights hashed to %s, then %s", base, h)
	}
	if h, _ := hashOf(t, map[string]string{"m.safetensors": "abd"}); h == base {
		t.Error("a changed weight file kept the hash")
	}
	if h, _ := hashOf(t, map[string]string{"n.safetensors": "abc"}); h == base {
		t.Error("a renamed weight file kept the hash")
	}
	// A second copy of the weights has the same content but is another file:
	// it must count and change the hash.
	h, n := hashOf(t, map[string]string{"m.safetensors": "abc", "copy.safetensors": "abc"})
	if n != 2 || h == base {
		t.Errorf("a copied weight file: %s (%d files), want a different hash from %s", h, n, base)
	}
	// An empty weight file is still a weight file.
	h, n = hashOf(t, map[string]string{"m.safetensors": ""})
	if n != 1 || !ValidHash(h) || h == base {
		t.Errorf("an empty weight file: %s (%d files), want a valid hash different from %s", h, n, base)
	}
}

func TestHashModelNoWeightFiles(t *testing.T) {
	t.Parallel()
	for name, files := range map[string]map[string]string{
		"empty directory":               {},
		"only configs":                  {"config.json": "{}", "tokenizer.json": "{}", "README.md": "hi"},
		"only a weight-named directory": {"weights.bin/x.txt": "not weights"},
	} {
		dir := t.TempDir()
		writeTree(t, dir, files)
		h, n, err := HashModel(dir)
		if err == nil {
			t.Errorf("%s: HashModel succeeded with %s (%d files)", name, h, n)
			continue
		}
		if !strings.Contains(err.Error(), "no weight files") {
			t.Errorf("%s: error %q does not mention no weight files", name, err)
		}
		if h != "" || n != 0 {
			t.Errorf("%s: HashModel returned %q, %d on error", name, h, n)
		}
	}

	// A directory that does not exist is an error, not an empty model.
	missing := filepath.Join(t.TempDir(), "missing")
	if h, n, err := HashModel(missing); err == nil || !errors.Is(err, fs.ErrNotExist) || h != "" || n != 0 {
		t.Errorf("a missing directory: %q, %d, %v; want an fs.ErrNotExist error", h, n, err)
	}

	// A path to a non-weight file holds no weight files either.
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{"config.json": "{}"})
	if _, _, err := HashModel(filepath.Join(dir, "config.json")); err == nil || !strings.Contains(err.Error(), "no weight files") {
		t.Errorf("a config file path: %v; want a no weight files error", err)
	}
}

func TestHashModelReadErrors(t *testing.T) {
	t.Parallel()
	// A broken weight symlink cannot be read: the error must surface with no
	// partial hash or count.
	dir := t.TempDir()
	if err := os.Symlink(filepath.Join(dir, "gone.safetensors"), filepath.Join(dir, "x.bin")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if h, n, err := HashModel(dir); err == nil || !errors.Is(err, fs.ErrNotExist) || h != "" || n != 0 {
		t.Errorf("a broken weight symlink: %q, %d, %v; want an fs.ErrNotExist error", h, n, err)
	}

	// An unreadable weight file is an error too (root reads 0000 files, and
	// Windows ignores the mode).
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Log("mode 0000 does not stop reads here: skipping the unreadable file check")
		return
	}
	dir = t.TempDir()
	writeTree(t, dir, map[string]string{"m.bin": "weights"})
	if err := os.Chmod(filepath.Join(dir, "m.bin"), 0); err != nil {
		t.Fatal(err)
	}
	if h, n, err := HashModel(dir); err == nil || !errors.Is(err, fs.ErrPermission) || h != "" || n != 0 {
		t.Errorf("an unreadable weight file: %q, %d, %v; want an fs.ErrPermission error", h, n, err)
	}

	// A file that opens but fails while reading must fail the hash too, not
	// hash a truncated file. On Linux, reading /proc/self/mem faults at the
	// unmapped address 0.
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/proc/self/mem"); err == nil {
			dir = t.TempDir()
			if err := os.Symlink("/proc/self/mem", filepath.Join(dir, "mem.bin")); err != nil {
				t.Fatal(err)
			}
			h, n, err := HashModel(dir)
			switch {
			case err == nil:
				t.Log("reading /proc/self/mem succeeded: the read error path was not exercised")
			case h != "" || n != 0:
				t.Errorf("a read error: %q, %d, %v; want no hash and no count", h, n, err)
			}
		}
	}
}

// ValidHash must accept exactly a lowercase hex sha256, the form HashModel
// emits and --weights and announces demand.
func TestValidHash(t *testing.T) {
	sum := sha256.Sum256([]byte("weights"))
	for _, s := range []string{
		hex.EncodeToString(sum[:]),
		strings.Repeat("a", 64),
		strings.Repeat("0", 64),
		strings.Repeat("9", 64),
		strings.Repeat("f", 64),
		strings.Repeat("0123456789abcdef", 4),
	} {
		if !ValidHash(s) {
			t.Errorf("ValidHash(%q) = false, want true", s)
		}
	}
	for _, s := range []string{
		"",
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		strings.Repeat("A", 64),
		strings.Repeat("a", 63) + "F",
		strings.Repeat("g", 64),
		strings.Repeat("z", 64),
		"0x" + strings.Repeat("a", 62),
		strings.Repeat("a", 63) + " ",
		strings.Repeat("a", 63) + "\n",
		strings.Repeat("a", 64) + "\n",
		strings.Repeat("é", 32), // 64 bytes, not hex
		"sha256:" + strings.Repeat("a", 57),
	} {
		if ValidHash(s) {
			t.Errorf("ValidHash(%q) = true, want false", s)
		}
	}
}
