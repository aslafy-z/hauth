// Package installer installs harness CLIs natively: GitHub release
// binaries downloaded into ~/.local/bin, or the harness's official install
// script. No package manager is required; strategies that need external
// tools (bash for scripts, npm as a last resort) are skipped when those
// tools are missing.
package installer

import (
	"context"
	"debug/elf"
	"debug/macho"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter/common"
)

// strategy is one way to install a harness CLI. Strategies are tried in
// order; the first whose prerequisites are met runs.
type strategy interface {
	// describe is a short human-readable label for logs.
	describe() string
	// lacks names what this machine misses for it, or is empty.
	lacks() string
	// run performs the installation, streaming progress through logf.
	run(ctx context.Context, logf func(string, ...any)) error
}

type spec struct {
	// Binary is the executable the install is expected to provide.
	Binary     string
	Strategies []strategy
	// ExtraDirs lists home-relative directories where an official install
	// script may have placed the binary outside ~/.local/bin.
	ExtraDirs []string
	// Since is the first version with the sign-in commands hauth runs. An
	// older one counts as missing, so that installing replaces it.
	Since string
}

// specs holds the install sources verified against each project's official
// documentation or release listing; see docs/ops.md for the references.
var specs = map[string]spec{
	"gh": {
		Binary: "gh",
		Strategies: []strategy{
			&releaseInstall{
				Repo:        "cli/cli",
				InstallName: "gh",
				Assets: map[string]string{
					"linux/amd64":  "gh_*_linux_amd64.tar.gz",
					"linux/arm64":  "gh_*_linux_arm64.tar.gz",
					"darwin/amd64": "gh_*_macOS_amd64.zip",
					"darwin/arm64": "gh_*_macOS_arm64.zip",
				},
			},
		},
	},
	"glab": {
		Binary: "glab",
		Since:  "1.124.0", // `glab auth login` sets git up without asking
		Strategies: []strategy{
			&releaseInstall{
				Repo:        "gitlab-org/cli",
				GitLab:      true,
				InstallName: "glab",
				Assets: map[string]string{
					"linux/amd64":  "glab_*_linux_amd64.tar.gz",
					"linux/arm64":  "glab_*_linux_arm64.tar.gz",
					"darwin/amd64": "glab_*_darwin_amd64.tar.gz",
					"darwin/arm64": "glab_*_darwin_arm64.tar.gz",
				},
			},
		},
	},
	"claude": {
		Binary: "claude",
		Since:  "2.1.126", // `claude auth login` takes a pasted code
		Strategies: []strategy{
			&scriptInstall{URL: "https://claude.ai/install.sh"},
			&npmInstall{Package: "@anthropic-ai/claude-code"},
		},
	},
	"codex": {
		Binary: "codex",
		// Remote control needs the complete package the official script
		// installs; the bare release binary only covers local use.
		Strategies: []strategy{
			&scriptInstall{
				URL: "https://github.com/openai/codex/releases/latest/download/install.sh",
				Env: []string{"CODEX_NON_INTERACTIVE=1"},
			},
			&releaseInstall{
				Repo:        "openai/codex",
				InstallName: "codex",
				Assets: map[string]string{
					"linux/amd64":  "codex-x86_64-unknown-linux-musl.tar.gz",
					"linux/arm64":  "codex-aarch64-unknown-linux-musl.tar.gz",
					"darwin/amd64": "codex-x86_64-apple-darwin.tar.gz",
					"darwin/arm64": "codex-aarch64-apple-darwin.tar.gz",
				},
			},
		},
	},
	"opencode": {
		Binary: "opencode",
		// The release binary lands in ~/.local/bin like everything else;
		// the official script is the fallback but installs into
		// ~/.opencode/bin, hence the extra lookup dir.
		Strategies: []strategy{
			&releaseInstall{
				Repo:        "anomalyco/opencode",
				InstallName: "opencode",
				Assets: map[string]string{
					"linux/amd64":  "opencode-linux-x64.tar.gz",
					"linux/arm64":  "opencode-linux-arm64.tar.gz",
					"darwin/amd64": "opencode-darwin-x64.zip",
					"darwin/arm64": "opencode-darwin-arm64.zip",
				},
			},
			&scriptInstall{URL: "https://opencode.ai/install"},
		},
		ExtraDirs: []string{".opencode/bin"},
	},
	"agy": {
		Binary: "agy",
		Since:  "1.6", // `agy login`
		Strategies: []strategy{
			&scriptInstall{URL: "https://antigravity.google/cli/install.sh"},
		},
	},
	// copilot has no adapter (hauth does not broker its auth); the installer
	// mapping exists so workspaces can provision the CLI for HAPI's Copilot
	// agent. npm is its only documented install channel.
	"copilot": {
		Binary: "copilot",
		Strategies: []strategy{
			&npmInstall{Package: "@github/copilot"},
		},
	},
}

// Names lists the CLIs that hauth can install.
func Names() []string { return slices.Sorted(maps.Keys(specs)) }

// Known reports whether the harness has an installer mapping.
func Known(harness string) bool {
	_, ok := specs[harness]
	return ok
}

// BinaryFor returns the executable name a harness's CLI installs as.
func BinaryFor(harness string) (string, bool) {
	s, ok := specs[harness]
	if !ok {
		return "", false
	}
	return s.Binary, true
}

// shellLacksPath is set when UsePath had to add the directory that CLIs are
// installed in.
var shellLacksPath bool

// UsePath puts the directories that CLIs are installed in on the PATH of this
// process and its children: containers and services often leave them out.
func UsePath(home string) error {
	bin := filepath.Join(home, ".local", "bin")
	path := filepath.SplitList(os.Getenv("PATH"))
	if !slices.Contains(path, bin) {
		path = append([]string{bin}, path...)
		shellLacksPath = true
	}
	for _, name := range slices.Sorted(maps.Keys(specs)) {
		for _, rel := range specs[name].ExtraDirs {
			if dir := filepath.Join(home, rel); !slices.Contains(path, dir) {
				path = append(path, dir)
			}
		}
	}
	return os.Setenv("PATH", strings.Join(path, string(os.PathListSeparator)))
}

// Installed reports whether the harness's CLI is on PATH, recent enough for
// hauth. Unmapped harnesses report false.
func Installed(harness string) bool {
	s, ok := specs[harness]
	if !ok {
		return false
	}
	// The copy in ~/.local/bin is the one that hauth runs.
	if dir, err := binDir(); err == nil && CutShort(filepath.Join(dir, s.Binary)) {
		return false
	}
	if path, err := exec.LookPath(s.Binary); err == nil && s.recent(path) {
		return true
	}
	// A fresh install lands in ~/.local/bin (or a script's own directory),
	// which may not be on PATH yet in this process; count it as installed
	// so the UI does not offer an endless Install button.
	if dir, err := binDir(); err == nil {
		if info, err := os.Stat(filepath.Join(dir, s.Binary)); err == nil && !info.IsDir() && s.recent(filepath.Join(dir, s.Binary)) {
			return true
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, rel := range s.ExtraDirs {
			if info, err := os.Stat(filepath.Join(home, rel, s.Binary)); err == nil && !info.IsDir() && s.recent(filepath.Join(home, rel, s.Binary)) {
				return true
			}
		}
	}
	return false
}

var (
	versionNumber = regexp.MustCompile(`\d+(\.\d+)+`)
	recentCache   sync.Map // path and file times -> verdict
)

// verdict is kept for long only when the CLI is known to be recent: the file
// may be a wrapper that stays the same when the CLI behind it is updated.
type verdict struct {
	recent bool
	until  time.Time
}

// recent reports whether the CLI at path is at least s.Since. One that does
// not tell its version gets the benefit of the doubt.
func (s spec) recent(path string) bool {
	if CutShort(path) {
		return false
	}
	if s.Since == "" {
		return true
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	key := fmt.Sprint(path, info.Size(), info.ModTime().UnixNano())
	if known, ok := recentCache.Load(key); ok && time.Now().Before(known.(verdict).until) {
		return known.(verdict).recent
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "--version")
	cmd.WaitDelay = time.Second // a child of a script may keep the output open
	out, err := cmd.Output()
	version := ""
	if err == nil {
		version = versionNumber.FindString(string(out))
	}
	if damaged(err) {
		return false
	}
	ok := version == "" || !older(version, s.Since)
	keep := time.Minute
	if ok && version != "" {
		keep = 24 * time.Hour
	}
	recentCache.Store(key, verdict{ok, time.Now().Add(keep)})
	return ok
}

// CutShort reports whether the file of a CLI is only the beginning of one,
// after a power cut or on a full disk: installing it again is then the only
// way out. It does not run the file.
func CutShort(path string) bool {
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false // one that only runs is fine
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return err == nil
	}
	magic := make([]byte, 4)
	if _, err := io.ReadFull(f, magic); err != nil {
		return false
	}
	size := uint64(info.Size())
	switch {
	case string(magic) == elf.ELFMAG:
		program, err := elf.NewFile(f)
		return err != nil || slices.ContainsFunc(program.Progs, func(p *elf.Prog) bool { return p.Off+p.Filesz > size })
	case binary.LittleEndian.Uint32(magic) == macho.Magic64:
		program, err := macho.NewFile(f)
		return err != nil || slices.ContainsFunc(program.Loads, func(l macho.Load) bool {
			segment, ok := l.(*macho.Segment)
			return ok && segment.Offset+segment.Filesz > size
		})
	}
	return false // a script
}

// removeCutShort makes room for a whole CLI: an official script keeps the
// version that it finds in place, without a look at its file.
func (s spec) removeCutShort(logf func(string, ...any)) {
	var dirs []string
	if dir, err := binDir(); err == nil {
		dirs = append(dirs, dir)
	}
	if home, err := os.UserHomeDir(); err == nil {
		for _, rel := range s.ExtraDirs {
			dirs = append(dirs, filepath.Join(home, rel))
		}
	}
	for _, dir := range dirs {
		file, err := filepath.EvalSymlinks(filepath.Join(dir, s.Binary))
		if err != nil || !CutShort(file) {
			continue
		}
		if err := os.Remove(file); err != nil {
			logf("remove the damaged %s: %v", file, err)
		}
	}
}

// damaged reports whether a CLI failed in the way of one that is cut short.
func damaged(err error) bool {
	if errors.Is(err, syscall.ENOEXEC) {
		return true
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	return ok && status.Signaled() && slices.Contains([]syscall.Signal{syscall.SIGSEGV, syscall.SIGBUS, syscall.SIGILL}, status.Signal())
}

// older compares dotted version numbers.
func older(version, than string) bool {
	numbers := func(v string) []int {
		var n []int
		for part := range strings.SplitSeq(v, ".") {
			i, _ := strconv.Atoi(part)
			n = append(n, i)
		}
		return n
	}
	return slices.Compare(numbers(version), numbers(than)) < 0
}

// binDir returns the directory binaries are installed into. Overridable in
// tests.
var binDir = func() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "bin"), nil
}

// Install installs one harness CLI using the first ready strategy.
func Install(ctx context.Context, harness string, logf func(string, ...any)) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	s, ok := specs[harness]
	if !ok {
		return fmt.Errorf("hauth cannot install %q", harness)
	}
	s.removeCutShort(logf)
	var lastErr error
	var missing []string
	for _, st := range s.Strategies {
		if lacks := st.lacks(); lacks != "" {
			missing = append(missing, lacks)
			continue
		}
		logf("install %s: %s", harness, st.describe())
		if err := st.run(ctx, func(format string, args ...any) {
			logf("install %s: "+format, append([]any{harness}, args...)...)
		}); err != nil {
			lastErr = err
			logf("install %s: %s failed: %v", harness, st.describe(), err)
			continue
		}
		verify(ctx, s.Binary, logf)
		warnPath(logf)
		return nil
	}
	if lastErr == nil {
		return fmt.Errorf("install %s: it needs %s", harness, strings.Join(missing, " or "))
	}
	return fmt.Errorf("install %s: %w", harness, lastErr)
}

// Lock is the file that an install holds, see common.LockFile: the vendors'
// scripts do not expect company.
const Lock = "install.lock"

// InstallAll installs the given harnesses sequentially, streaming progress
// through logf. Unless force is set, it skips one that somebody else installed
// while it waited. A failing harness does not stop the others; the joined
// error is returned at the end.
func InstallAll(ctx context.Context, home string, harnesses []string, force bool, logf func(format string, args ...any)) error {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	var errs []error
	for _, h := range harnesses {
		if err := installAlone(ctx, home, h, force, logf); err != nil {
			errs = append(errs, err)
			continue
		}
		logf("install %s: done", h)
	}
	return errors.Join(errs...)
}

func installAlone(ctx context.Context, home, harness string, force bool, logf func(format string, args ...any)) error {
	unlock, err := common.LockFile(ctx, home, Lock)
	if err != nil {
		return err
	}
	defer unlock()
	if !force && Installed(harness) {
		return nil
	}
	return Install(ctx, harness, logf)
}

func verify(ctx context.Context, binary string, logf func(string, ...any)) {
	// Prefer the freshly installed copy: PATH may still resolve to an
	// older system binary.
	var path string
	if dir, err := binDir(); err == nil {
		if _, serr := os.Stat(filepath.Join(dir, binary)); serr == nil {
			path = filepath.Join(dir, binary)
		}
	}
	if path == "" {
		var err error
		if path, err = exec.LookPath(binary); err != nil {
			return
		}
	}
	vctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(vctx, path, "--version").CombinedOutput()
	if err != nil {
		logf("verify %s --version: %v", binary, err)
		return
	}
	if len(out) > 0 {
		logf("%s", firstLine(out))
	}
}

func firstLine(b []byte) string {
	if i := slices.Index(b, byte('\n')); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

func warnPath(logf func(string, ...any)) {
	dir, err := binDir()
	if err != nil {
		return
	}
	if shellLacksPath || !slices.Contains(filepath.SplitList(os.Getenv("PATH")), dir) {
		logf("note: %s is not in PATH; add it to your shell profile", dir)
	}
}
