// Package bundle packs a harness's credential files into a versioned
// tarball plus a manifest of per-file and per-login hashes.
package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
)

// FileEntry describes one file inside a bundle. Path is slash-separated and
// relative to $HOME.
type FileEntry struct {
	Path     string `json:"path"`
	SHA256   string `json:"sha256"`
	Mode     uint32 `json:"mode"`
	Size     int64  `json:"size"`
	Identity bool   `json:"identity"`
}

// Manifest describes a bundle.
type Manifest struct {
	Harness   string      `json:"harness"`
	Instance  string      `json:"instance"` // instance that created the bundle
	CreatedAt time.Time   `json:"created_at"`
	Files     []FileEntry `json:"files"`
	// Logins has the hash of each login, by server or provider, or under "" for
	// a CLI that has only one. hauth 0.2.0 writes none.
	Logins map[string]string `json:"logins"`
	// Past has the hashes of the last logins that these replaced, by name as in
	// Logins, so that an old one is known for what it is.
	Past map[string][]string `json:"past,omitempty"`
	// Ended has those of Past that a sign-in or a sign-out put an end to: what
	// renews one of them does not count any more.
	Ended map[string][]string `json:"ended,omitempty"`
}

// Bundle is a manifest plus the tar.gz of the files it describes.
type Bundle struct {
	Manifest Manifest
	Data     []byte
}

// ExpandGlobs resolves credential path globs (relative to home) to existing
// files, returned as sorted slash-separated relative paths. A link to a file
// counts as one: dotfiles and mounted secrets are often links.
// Supported forms: literal paths, standard filepath.Glob patterns, and a
// trailing "/**" for a recursive directory match.
func ExpandGlobs(home string, patterns []string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	add := func(abs string) {
		if strings.HasPrefix(filepath.Base(abs), tmpPrefix) {
			return // left by a hauth that was killed
		}
		info, err := os.Stat(abs)
		if err != nil || !info.Mode().IsRegular() {
			return
		}
		rel, err := filepath.Rel(home, abs)
		if err != nil {
			return
		}
		rel = filepath.ToSlash(rel)
		if !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	for _, p := range patterns {
		p = filepath.ToSlash(p)
		if prefix, ok := strings.CutSuffix(p, "/**"); ok {
			root := filepath.Join(home, filepath.FromSlash(prefix))
			_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
				if err != nil {
					return nil // unreadable subtree: skip, not fatal
				}
				if !d.IsDir() {
					add(path)
				}
				return nil
			})
			continue
		}
		matches, err := filepath.Glob(filepath.Join(home, filepath.FromSlash(p)))
		if err != nil {
			return nil, fmt.Errorf("bad pattern %q: %w", p, err)
		}
		for _, m := range matches {
			add(m)
		}
	}
	sort.Strings(out)
	return out, nil
}

// MatchesPattern reports whether rel (slash-separated) matches one of the
// patterns, using the same semantics as ExpandGlobs.
func MatchesPattern(rel string, patterns []string) bool {
	for _, p := range patterns {
		p = filepath.ToSlash(p)
		if prefix, ok := strings.CutSuffix(p, "/**"); ok {
			if rel == prefix || strings.HasPrefix(rel, prefix+"/") {
				return true
			}
			continue
		}
		if ok, _ := path.Match(p, rel); ok {
			return true
		}
		if p == rel {
			return true
		}
	}
	return false
}

// Read returns the files matching paths under home, by relative path.
func Read(home string, paths []string) (map[string][]byte, error) {
	rels, err := ExpandGlobs(home, paths)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{}
	for _, rel := range rels {
		content, err := os.ReadFile(filepath.Join(home, filepath.FromSlash(rel)))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", rel, err)
		}
		files[rel] = content
	}
	return files, nil
}

// Build makes a bundle of files. identity patterns mark those that say who is
// signed in.
func Build(harness, instance string, files map[string][]byte, identity []string) (Bundle, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	man := Manifest{Harness: harness, Instance: instance, CreatedAt: time.Now().UTC()}
	for _, rel := range slices.Sorted(maps.Keys(files)) {
		content := files[rel]
		man.Files = append(man.Files, FileEntry{
			Path:     rel,
			SHA256:   Hash(content),
			Mode:     0o600, // credential material: owner-only, always
			Size:     int64(len(content)),
			Identity: MatchesPattern(rel, identity),
		})
		hdr := &tar.Header{
			Name:    rel,
			Mode:    0o600,
			Size:    int64(len(content)),
			ModTime: man.CreatedAt,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return Bundle{}, err
		}
		if _, err := tw.Write(content); err != nil {
			return Bundle{}, err
		}
	}
	if err := tw.Close(); err != nil {
		return Bundle{}, err
	}
	if err := gz.Close(); err != nil {
		return Bundle{}, err
	}
	return Bundle{Manifest: man, Data: buf.Bytes()}, nil
}

// Open returns the files of a bundle. Every tar entry must be listed in the
// manifest; paths must be clean, relative, and free of "..".
func Open(b Bundle) (map[string][]byte, error) {
	allowed := map[string]FileEntry{}
	for _, f := range b.Manifest.Files {
		allowed[f.Path] = f
	}
	files := map[string][]byte{}
	gz, err := gzip.NewReader(bytes.NewReader(b.Data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		name := path.Clean(hdr.Name)
		if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return nil, fmt.Errorf("bundle entry escapes home: %q", hdr.Name)
		}
		entry, ok := allowed[name]
		if !ok {
			return nil, fmt.Errorf("bundle entry not in manifest: %q", name)
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("bundle entry %q is not a regular file", name)
		}
		content, err := io.ReadAll(io.LimitReader(tr, entry.Size+1))
		if err != nil {
			return nil, err
		}
		if int64(len(content)) != entry.Size {
			return nil, fmt.Errorf("bundle entry %q size mismatch", name)
		}
		if Hash(content) != entry.SHA256 {
			return nil, fmt.Errorf("bundle entry %q hash mismatch", name)
		}
		files[name] = content
	}
}

// Place gives a file under home a content, 0600 with 0700 parent directories.
// The file behind a link is replaced, not the link.
func Place(home, rel string, content []byte) error {
	abs := filepath.Join(home, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return err
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	if local, err := os.ReadFile(abs); err == nil && bytes.Equal(content, local) {
		return nil
	}
	return WriteFile(abs, content, 0o600)
}

// Remove deletes a file under home, and the one it links to.
func Remove(home, rel string) error {
	abs := filepath.Join(home, filepath.FromSlash(rel))
	paths := []string{abs}
	if real, err := filepath.EvalSymlinks(abs); err == nil && real != abs {
		paths = append(paths, real)
	}
	var errs []error
	for _, path := range paths {
		if err := os.Remove(path); !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

const tmpPrefix = ".hauth-"

// WriteFile replaces a file in one step: whoever reads it, even after a power
// cut, finds the old content or the new one.
func WriteFile(abs string, content []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(abs), tmpPrefix+"*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, abs)
}

// Hash returns the hex sha256 of content.
func Hash(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
