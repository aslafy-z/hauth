package installer

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter/common"
)

func TestKnownAndBinaryFor(t *testing.T) {
	for harness, binary := range map[string]string{
		"gh": "gh", "claude": "claude", "codex": "codex", "opencode": "opencode", "agy": "agy", "copilot": "copilot",
	} {
		if !Known(harness) {
			t.Errorf("Known(%q) = false", harness)
		}
		got, ok := BinaryFor(harness)
		if !ok || got != binary {
			t.Errorf("BinaryFor(%q) = %q, %v", harness, got, ok)
		}
	}
	if Known("nope") {
		t.Error("Known(nope) = true")
	}
	if !Available() {
		t.Error("Available() = false")
	}
}

// Real asset names recorded from each project's latest release listing at
// the time the patterns were written. The test pins pattern-to-asset
// matching for every supported platform.
func TestAssetPatterns(t *testing.T) {
	releases := map[string][]string{
		"cli/cli": {
			"gh_2.98.0_linux_amd64.tar.gz",
			"gh_2.98.0_linux_arm64.tar.gz",
			"gh_2.98.0_macOS_amd64.zip",
			"gh_2.98.0_macOS_arm64.zip",
			"gh_2.98.0_windows_amd64.zip",
			"gh_2.98.0_checksums.txt",
		},
		"gitlab-org/cli": {
			"glab_1.141.0_linux_amd64.tar.gz",
			"glab_1.141.0_linux_arm64.tar.gz",
			"glab_1.141.0_linux_amd64.deb",
			"glab_1.141.0_darwin_amd64.tar.gz",
			"glab_1.141.0_darwin_arm64.tar.gz",
			"checksums.txt",
		},
		"openai/codex": {
			"codex-x86_64-unknown-linux-musl.tar.gz",
			"codex-aarch64-unknown-linux-musl.tar.gz",
			"codex-x86_64-apple-darwin.tar.gz",
			"codex-aarch64-apple-darwin.tar.gz",
			"codex-app-server-x86_64-unknown-linux-musl.tar.gz",
		},
		"anomalyco/opencode": {
			"opencode-linux-x64.tar.gz",
			"opencode-linux-x64-musl.tar.gz",
			"opencode-linux-arm64.tar.gz",
			"opencode-darwin-x64.zip",
			"opencode-darwin-arm64.zip",
		},
	}
	for harness, s := range specs {
		for _, st := range s.Strategies {
			r, ok := st.(*releaseInstall)
			if !ok {
				continue
			}
			assets := releases[r.Repo]
			if assets == nil {
				t.Fatalf("no recorded assets for %s", r.Repo)
			}
			for platform, pattern := range r.Assets {
				var matched []string
				for _, a := range assets {
					if ok, err := filepathMatch(pattern, a); err != nil {
						t.Fatalf("bad pattern %q: %v", pattern, err)
					} else if ok {
						matched = append(matched, a)
					}
				}
				if len(matched) != 1 {
					t.Errorf("%s %s: pattern %q matched %v, want exactly one", harness, platform, pattern, matched)
				}
			}
		}
	}
}

func filepathMatch(pattern, name string) (bool, error) {
	return filepath.Match(pattern, name)
}

func makeTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func withBinDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	orig := binDir
	binDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { binDir = orig })
	return dir
}

func TestInstallFromTarGz(t *testing.T) {
	dir := withBinDir(t)
	data := makeTarGz(t, map[string]string{
		"gh_2.98.0_linux_amd64/LICENSE":    "license",
		"gh_2.98.0_linux_amd64/bin/gh":     "#!/bin/sh\necho gh\n",
		"gh_2.98.0_linux_amd64/share/data": "data",
	})
	tmp := filepath.Join(t.TempDir(), "asset")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installFromArchive(tmp, "gh_2.98.0_linux_amd64.tar.gz", "gh", t.Logf); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "gh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "echo gh") {
		t.Errorf("wrong file installed: %q", got)
	}
	info, _ := os.Stat(filepath.Join(dir, "gh"))
	if info.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v, want 0755", info.Mode().Perm())
	}
}

// Regression: the gh tarball ships man pages (gh-agent-task-create.1, ...)
// whose names share the binary prefix; bin/gh must still win.
func TestInstallFromTarGzPrefersExactMatchOverManPages(t *testing.T) {
	dir := withBinDir(t)
	data := makeTarGz(t, map[string]string{
		"gh_2.98.0_linux_amd64/share/man/man1/gh-agent-task-create.1": ".TH man page",
		"gh_2.98.0_linux_amd64/share/man/man1/gh-auth.1":              ".TH man page",
		"gh_2.98.0_linux_amd64/bin/gh":                                "real-binary",
	})
	tmp := filepath.Join(t.TempDir(), "asset")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installFromArchive(tmp, "gh.tar.gz", "gh", t.Logf); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "gh"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "real-binary" {
		t.Errorf("installed %q, want the bin/gh entry", got)
	}
}

// Among prefix-only matches the largest entry wins (real binaries dwarf
// stray text files).
func TestInstallPrefixMatchPrefersLargest(t *testing.T) {
	dir := withBinDir(t)
	data := makeTarGz(t, map[string]string{
		"codex-notes":                     "tiny",
		"codex-x86_64-unknown-linux-musl": "the-much-larger-real-binary-content",
	})
	tmp := filepath.Join(t.TempDir(), "asset")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installFromArchive(tmp, "codex.tar.gz", "codex", t.Logf); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "codex"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "larger-real-binary") {
		t.Errorf("installed %q, want the larger entry", got)
	}
}

func TestInstallFromTarGzPrefixedBinary(t *testing.T) {
	dir := withBinDir(t)
	data := makeTarGz(t, map[string]string{
		"codex-x86_64-unknown-linux-musl": "binary",
	})
	tmp := filepath.Join(t.TempDir(), "asset")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installFromArchive(tmp, "codex-x86_64-unknown-linux-musl.tar.gz", "codex", t.Logf); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "codex")); err != nil {
		t.Fatal(err)
	}
}

func TestInstallFromZip(t *testing.T) {
	dir := withBinDir(t)
	data := makeZip(t, map[string]string{
		"opencode": "binary",
		"README":   "readme",
	})
	tmp := filepath.Join(t.TempDir(), "asset")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installFromArchive(tmp, "opencode-darwin-arm64.zip", "opencode", t.Logf); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "opencode")); err != nil {
		t.Fatal(err)
	}
}

func TestInstallMissingBinaryInArchive(t *testing.T) {
	withBinDir(t)
	data := makeTarGz(t, map[string]string{"README": "no binary here"})
	tmp := filepath.Join(t.TempDir(), "asset")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := installFromArchive(tmp, "x.tar.gz", "gh", t.Logf); err == nil {
		t.Fatal("want error for archive without the binary")
	}
}

func TestReleaseInstallEndToEnd(t *testing.T) {
	dir := withBinDir(t)
	asset := makeTarGz(t, map[string]string{"gh_9.9.9_linux_amd64/bin/gh": "gh-binary"})

	mux := http.NewServeMux()
	var assetURL string
	mux.HandleFunc("/repos/cli/cli/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization = %q", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"tag_name": "v9.9.9",
			"assets": []map[string]string{
				{"name": "gh_9.9.9_checksums.txt", "browser_download_url": assetURL + "/sums"},
				{"name": "gh_9.9.9_linux_amd64.tar.gz", "browser_download_url": assetURL + "/gh.tar.gz"},
			},
		})
	})
	mux.HandleFunc("/dl/gh.tar.gz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(asset)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	assetURL = srv.URL + "/dl"

	origAPI, origArch := apiBase, osArch
	apiBase = srv.URL
	osArch = "linux/amd64"
	t.Setenv("GITHUB_TOKEN", "test-token")
	t.Cleanup(func() { apiBase, osArch = origAPI, origArch })

	r := &releaseInstall{
		Repo:        "cli/cli",
		InstallName: "gh",
		Assets:      map[string]string{"linux/amd64": "gh_*_linux_amd64.tar.gz"},
	}
	if !r.ready() {
		t.Fatal("ready() = false")
	}
	if err := r.run(context.Background(), t.Logf); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "gh"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "gh-binary" {
		t.Errorf("installed content = %q", got)
	}
}

func TestReleaseInstallFromGitLab(t *testing.T) {
	dir := withBinDir(t)
	asset := makeTarGz(t, map[string]string{"bin/glab": "glab-binary"})
	mux := http.NewServeMux()
	var base string
	mux.HandleFunc("/projects/{id}/releases/permalink/latest", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != "gitlab-org/cli" || r.Header.Get("Authorization") != "" {
			t.Errorf("asked for %s with %q", r.URL, r.Header.Get("Authorization"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v9.9.9", "assets": map[string]any{"links": []map[string]string{
			{"name": "checksums.txt", "direct_asset_url": base + "/sums"},
			{"name": "glab_9.9.9_linux_amd64.tar.gz", "direct_asset_url": base + "/glab.tar.gz"},
		}}})
	})
	mux.HandleFunc("/glab.tar.gz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(asset) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	base = srv.URL
	orig, origArch := gitlabBase, osArch
	gitlabBase, osArch = srv.URL, "linux/amd64"
	t.Setenv("GITHUB_TOKEN", "test-token")
	t.Cleanup(func() { gitlabBase, osArch = orig, origArch })
	if err := specs["glab"].Strategies[0].run(context.Background(), t.Logf); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "glab")); string(got) != "glab-binary" {
		t.Errorf("installed content = %q", got)
	}
}

func TestInstalledWithStubOnPath(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "codex")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if !Installed("codex") {
		t.Error("Installed(codex) = false with stub on PATH")
	}
	if Installed("gh") {
		t.Error("Installed(gh) = true without stub")
	}
	if Installed("nope") {
		t.Error("Installed(nope) = true")
	}
}

func TestInstalledWantsRecentEnough(t *testing.T) {
	for output, want := range map[string]bool{
		"1.5.21": false, "agy 1.6.0 (linux)": true, "1.6": true, "1.10.2": true, "2.0.0": true, "": true, "dev build": true,
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "agy"), []byte("#!/bin/sh\necho '"+output+"'\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		withBinDir(t)
		t.Setenv("PATH", dir+":/usr/bin:/bin")
		if got := Installed("agy"); got != want {
			t.Errorf("version %q: installed %v", output, got)
		}
	}
}

func TestInstalledSeesFreshBinDir(t *testing.T) {
	dir := withBinDir(t)
	t.Setenv("PATH", t.TempDir())
	if Installed("gh") {
		t.Error("Installed(gh) = true before install")
	}
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !Installed("gh") {
		t.Error("Installed(gh) = false with binary in install dir")
	}
}

func TestStrategySelectionSkipsUnready(t *testing.T) {
	withBinDir(t)
	// No bash, no npm on PATH: script and npm strategies must be skipped
	// and Install must fail with a clear error instead of hanging.
	t.Setenv("PATH", t.TempDir())
	err := Install(context.Background(), "agy", t.Logf)
	if err == nil {
		t.Fatal("want error when no strategy is usable")
	}
	if !strings.Contains(err.Error(), "no usable install method") {
		t.Errorf("error = %v", err)
	}
}

func TestInstallUnknownHarness(t *testing.T) {
	if err := Install(context.Background(), "nope", nil); err == nil {
		t.Fatal("want error for unknown harness")
	}
}

func TestInstallAllJoinsErrors(t *testing.T) {
	withBinDir(t)
	t.Setenv("PATH", t.TempDir())
	var lines []string
	logf := func(format string, args ...any) {
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	err := InstallAll(context.Background(), t.TempDir(), []string{"nope", "agy"}, false, logf)
	if err == nil {
		t.Fatal("want joined error")
	}
	for _, want := range []string{"nope", "agy"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %v does not mention %s", err, want)
		}
	}
}

func TestInstallAllWaitsForAnotherInstall(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	t.Setenv("PATH", dir)
	unlock, err := common.LockFile(t.Context(), home, Lock)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- InstallAll(t.Context(), home, []string{"agy"}, false, t.Logf) }()
	select {
	case err := <-done:
		t.Fatalf("it did not wait: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte("#!/bin/sh\necho 9.9.9\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := <-done; err != nil {
		t.Errorf("it installed what the other one just did: %v", err)
	}
}

// The page asks for every CLI's state: one that hangs must not hold it up.
func TestInstalledDoesNotWaitForHungCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the time limit")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte("#!/bin/sh\nsleep 20\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	withBinDir(t)
	t.Setenv("PATH", dir+":/usr/bin:/bin")
	start := time.Now()
	for range 2 {
		if !Installed("agy") {
			t.Error("a CLI that does not tell its version counts as missing")
		}
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("took %s", took)
	}
}

// A download cut short by a power cut or a full disk is installed again.
func TestInstalledSeesDamage(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("HOME", t.TempDir())
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "whole"), program, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "half"), program[:len(program)/2], 0o755); err != nil {
		t.Fatal(err)
	}
	if CutShort(filepath.Join(dir, "whole")) || !CutShort(filepath.Join(dir, "half")) {
		t.Error("a whole program and half of it look the same")
	}
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	if CutShort(os.DevNull) || CutShort(pipe) || CutShort(dir) {
		t.Error("what is not a file is cut short")
	}
	// hauth runs the copy of ~/.local/bin first, whatever PATH says.
	own, err := binDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.MkdirAll(own, 0o755), os.Rename(filepath.Join(dir, "whole"), filepath.Join(dir, "codex")),
		os.Rename(filepath.Join(dir, "half"), filepath.Join(own, "codex"))); err != nil {
		t.Fatal(err)
	}
	if Installed("codex") {
		t.Error("installed, but the copy that runs is damaged")
	}
	if err := os.Remove(filepath.Join(own, "codex")); err != nil || !Installed("codex") {
		t.Error("the whole copy left is not enough", err)
	}
	for name, c := range map[string]struct {
		content string
		want    bool
	}{
		"empty":      {"", false},
		"cut short":  {"\x7fELF\x02\x01\x01", false},
		"crashes":    {"#!/bin/sh\nulimit -c 0\nkill -SEGV $$\n", false},
		"no version": {"#!/bin/sh\nexit 1\n", true},
	} {
		if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(c.content), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := Installed("claude"); got != c.want {
			t.Errorf("%s: installed = %v", name, got)
		}
		// codex has no oldest version, so it is never run to be checked.
		if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(c.content), 0o755); err != nil {
			t.Fatal(err)
		}
		if got := Installed("codex"); got != c.want && name != "crashes" {
			t.Errorf("codex, %s: installed = %v", name, got)
		}
	}
}

// keeps stands for an official script: it leaves a version alone that it finds
// in place.
type keeps struct{ version, link string }

func (keeps) describe() string { return "official script" }
func (keeps) ready() bool      { return true }
func (k keeps) run(context.Context, func(string, ...any)) error {
	if _, err := os.Stat(k.version); err == nil {
		return nil
	}
	_ = os.Remove(k.link)
	return errors.Join(os.WriteFile(k.version, []byte("#!/bin/sh\necho 2.1.300\n"), 0o755), os.Symlink(k.version, k.link))
}

func TestInstallReplacesACutOne(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", "/usr/bin:/bin")
	k := keeps{filepath.Join(home, "2.1.300"), filepath.Join(home, ".local", "bin", "claude")}
	if err := os.MkdirAll(filepath.Dir(k.link), 0o755); err != nil {
		t.Fatal(err)
	}
	old := specs["claude"]
	t.Cleanup(func() { specs["claude"] = old })
	specs["claude"] = spec{Binary: "claude", Since: old.Since, Strategies: []strategy{k}}
	for name, content := range map[string]string{"empty": "", "half": "\x7fELF\x02\x01\x01"} {
		if err := errors.Join(k.run(t.Context(), nil), os.WriteFile(k.version, []byte(content), 0o755)); err != nil {
			t.Fatal(err)
		}
		if err := InstallAll(t.Context(), home, []string{"claude"}, false, t.Logf); err != nil {
			t.Fatal(err)
		}
		if !Installed("claude") {
			t.Errorf("%s: still there", name)
		}
	}
	if err := os.WriteFile(k.version, []byte("#!/bin/sh\necho 2.1.299\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := InstallAll(t.Context(), home, []string{"claude"}, true, t.Logf); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(k.version); !strings.Contains(string(got), "299") {
		t.Error("removed one that works")
	}
}

func TestUsePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", "") // as under cloud-init
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Cleanup(func() { shellLacksPath = false })
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := UsePath(home); err != nil {
		t.Fatal(err)
	}
	if got, err := exec.LookPath("claude"); err != nil || got != filepath.Join(bin, "claude") {
		t.Errorf("claude found at %q, %v", got, err)
	}
	once := os.Getenv("PATH")
	if err := UsePath(home); err != nil || os.Getenv("PATH") != once {
		t.Errorf("a second call changed PATH from %q to %q, %v", once, os.Getenv("PATH"), err)
	}
}
