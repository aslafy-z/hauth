package kiosk

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"html"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"

	"github.com/aslafy-z/hauth/internal/version"
)

type asset struct {
	name, etag  string
	plain, gzip []byte
}

// assets serves the page's files, compressed for browsers that take it. A
// browser asks each time whether its copy is still good, which it is until
// hauth is updated. The returned build names these files: the page carries it,
// and learns from /events when hauth serves another.
func assets(static fs.FS) (http.Handler, string) {
	files := map[string]asset{}
	all := sha256.New()
	_, _ = all.Write([]byte(version.Version)) // the page shows it
	err := fs.WalkDir(static, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		plain, err := fs.ReadFile(static, name)
		if err != nil {
			return err
		}
		_, _ = all.Write(plain)
		files["/"+name] = newAsset(name, plain)
		return nil
	})
	if err != nil {
		panic(err) // the files are part of the binary
	}
	build := hex.EncodeToString(all.Sum(nil)[:8])
	index := strings.NewReplacer("{{version}}", html.EscapeString(version.Version), "{{build}}", build).
		Replace(string(files["/index.html"].plain))
	files["/index.html"] = newAsset("index.html", []byte(index))
	files["/"] = files["/index.html"]
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		h, body, tag := w.Header(), a.plain, a.etag
		h.Set("Cache-Control", "no-cache")
		h.Set("Vary", "Accept-Encoding")
		if a.gzip != nil && takesGzip(r) {
			h.Set("Content-Encoding", "gzip")
			body, tag = a.gzip, tag+"-gzip"
		}
		h.Set("ETag", `"`+tag+`"`)
		http.ServeContent(w, r, a.name, time.Time{}, bytes.NewReader(body))
	}), build
}

func newAsset(name string, plain []byte) asset {
	sum := sha256.Sum256(plain)
	a := asset{name: path.Base(name), etag: hex.EncodeToString(sum[:8]), plain: plain}
	var small bytes.Buffer
	z := gzip.NewWriter(&small)
	_, _ = z.Write(plain) // a buffer takes everything
	_ = z.Close()
	if small.Len() < len(plain) {
		a.gzip = small.Bytes()
	}
	return a
}

func takesGzip(r *http.Request) bool {
	for part := range strings.SplitSeq(r.Header.Get("Accept-Encoding"), ",") {
		name, quality, _ := strings.Cut(strings.ReplaceAll(part, " ", ""), ";")
		if name == "gzip" && quality != "q=0" {
			return true
		}
	}
	return false
}
