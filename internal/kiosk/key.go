package kiosk

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// KeyFile is where the access key of the page is kept.
func KeyFile(home string) string {
	return filepath.Join(home, ".local", "share", "hauth", "page.key")
}

// EnsureKey returns the access key kept in file, and whether it had to be made.
func EnsureKey(file string) (key string, created bool, err error) {
	key, err = ReadKey(file)
	if !errors.Is(err, fs.ErrNotExist) {
		return key, false, err
	}
	key, err = writeKey(file, func(tmp, file string) error {
		err := os.Link(tmp, file) // the first of two hauths that start wins
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return os.Rename(tmp, file) // a file system without links
		}
		return err
	})
	if errors.Is(err, fs.ErrExist) {
		key, err = ReadKey(file)
		return key, false, err
	}
	return key, err == nil, err
}

// NewKey replaces the access key kept in file. Browsers that were let in with
// the one before have to open the new link.
func NewKey(file string) (string, error) { return writeKey(file, os.Rename) }

func writeKey(file string, place func(tmp, file string) error) (string, error) {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".page.key-*") // 0600
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	key := rand.Text()
	_, err = tmp.WriteString(key + "\n")
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return "", err
	}
	return key, place(tmp.Name(), file)
}

// ReadKey returns the access key kept in file.
func ReadKey(file string) (string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	key := strings.ToUpper(strings.TrimSpace(string(data)))
	if len(key) < 20 {
		return "", fmt.Errorf("%s holds no usable key: `hauth link --new` makes one", file)
	}
	return key, nil
}

// cookieFor is what a browser gets for the access key. It is not the key, which
// stays out of what a browser shows of its cookies. Browsers send a cookie to
// every port of a host: the name keeps two hauths there apart.
func cookieFor(key string) (name, value string) {
	sum := func(of string) string {
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte(of))
		return hex.EncodeToString(mac.Sum(nil))
	}
	return "hauth_page_" + sum("hauth page name")[:8], sum("hauth page")
}

// overHTTPS starts the name of the cookie that a page gives over https. Browsers
// keep it from plain http, where the same page may be open under the same host
// and could not replace a cookie of the same name.
const overHTTPS = "__Host-"

func hasCookie(r *http.Request, key string) bool {
	name, value := cookieFor(key)
	// A page on another port of this host can add one of the same name.
	return slices.ContainsFunc(slices.Concat(r.CookiesNamed(name), r.CookiesNamed(overHTTPS+name)), func(c *http.Cookie) bool {
		return hmac.Equal([]byte(c.Value), []byte(value))
	})
}

// AddKey makes a request one of a browser that opened the link.
func AddKey(r *http.Request, key string) {
	name, value := cookieFor(key)
	r.AddCookie(&http.Cookie{Name: name, Value: value})
}

// key returns the access key that the page asks for. It is read each time, so
// that a new one counts at once. On loopback the page asks for one as soon as
// it exists, and for none before that.
func (s *Server) key() (string, error) {
	if s.keyFile == "" {
		return "", nil
	}
	key, err := ReadKey(s.keyFile)
	if s.loopback && errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	return key, err
}

// stillIn tells whether the browser behind a connection that stays open would
// be let in again.
func (s *Server) stillIn(r *http.Request) bool {
	key, err := s.key()
	if err != nil || key != "" {
		return err == nil && hasCookie(r, key)
	}
	r = r.WithContext(context.WithValue(r.Context(), letIn{}, nil)) // the key may be gone
	return s.refusal(r, s.reachesAgents(r)) == ""
}

// checkKey lets in browsers that opened the link with the access key.
func (s *Server) checkKey(w http.ResponseWriter, r *http.Request, key string, next http.Handler) {
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/open":
		s.open(w, r, key)
	case hasCookie(r, key):
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), letIn{}, true)))
	case r.Method == http.MethodGet && (r.URL.Path == "/" || r.URL.Path == "/index.html"):
		page, err := staticFS.ReadFile("static/open.html")
		if err != nil {
			panic(err) // it is part of the binary
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write(page)
	default:
		writeErr(w, http.StatusUnauthorized, errors.New("open the page with its link: `hauth link` prints it"))
	}
}

// letIn marks the context of a request that came with the access key.
type letIn struct{}

// open trades the access key for a cookie. The link carries the key after a #,
// which browsers do not send, so it is in no proxy's log.
func (s *Server) open(w http.ResponseWriter, r *http.Request, key string) {
	var body struct{ Key string }
	if err := decodeBody(r, &body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if !hmac.Equal([]byte(strings.ToUpper(strings.TrimSpace(body.Key))), []byte(key)) {
		writeErr(w, http.StatusForbidden, errors.New("this key is not valid"))
		return
	}
	name, value := cookieFor(key)
	// Few proxies say that they were reached over https; the browser does.
	secure := r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" || strings.HasPrefix(r.Header.Get("Origin"), "https://")
	if secure {
		name = overHTTPS + name
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int((365 * 24 * time.Hour).Seconds()),
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: secure,
	})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// Link opens a page that listens at an address. One that listens everywhere
// is found at here. It takes the whole address of a proxy too.
func Link(listen, here, key string) string {
	if strings.Contains(listen, "://") {
		return strings.TrimRight(listen, "/") + "/#" + key
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		host, port = strings.Trim(listen, "[]"), "43117"
	}
	if ip := net.ParseIP(host); host == "" || ip != nil && ip.IsUnspecified() {
		host = here
	}
	return "http://" + net.JoinHostPort(host, port) + "/#" + key
}
