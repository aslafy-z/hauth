// Package alert sends short messages to the owner's phone, through an address
// that takes a POST, such as a topic of an ntfy server.
package alert

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter/common"
)

// Sender knows where alerts go. The address is read again each time, so a
// change counts at once for every hauth process.
type Sender struct{ path string }

// New returns the sender of the user whose home this is.
func New(home string) *Sender {
	return &Sender{path: filepath.Join(home, ".local", "share", "hauth", "alerts")}
}

// Address is where alerts go, empty when they are off.
func (s *Sender) Address() string {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// Set tries an address, then keeps it. An empty one turns alerts off.
func (s *Sender) Set(ctx context.Context, address string) error {
	address = strings.TrimSpace(address)
	if address == "" {
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") || strings.Trim(u.Path, "/") == "" {
		return errors.New("give the whole address of a topic, like https://ntfy.sh/my-topic")
	}
	if err := post(ctx, address, "Alerts are on", "hauth will write here when an agent needs you."); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	// Whoever knows the address reads the alerts.
	return common.WriteFile(s.path, []byte(address+"\n"), 0o600)
}

// Send writes to the owner, when alerts are on.
func (s *Sender) Send(ctx context.Context, title, text string) error {
	if address := s.Address(); address != "" {
		return post(ctx, address, title, text)
	}
	return nil
}

var client = &http.Client{
	Timeout: 15 * time.Second,
	// A redirected POST arrives as a GET, without its message.
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// reason says in plain words what most often goes wrong.
func reason(err error) string {
	var (
		name *net.DNSError
		slow net.Error
		cert *tls.CertificateVerificationError
	)
	switch {
	case errors.As(err, &name) && name.IsNotFound:
		return "no server has this name"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "nothing answers there"
	case errors.As(err, &cert):
		return "its certificate is not valid"
	case errors.As(err, &slow) && slow.Timeout():
		return "no answer in time"
	}
	return err.Error()
}

func post(ctx context.Context, address, title, text string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(text))
	if err != nil {
		return errors.New("this address is not valid")
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("Title", mime.BEncoding.Encode("utf-8", title))
	res, err := client.Do(req)
	if err != nil {
		// The error of the client quotes the address, which is a secret.
		if inner := new(url.Error); errors.As(err, &inner) {
			err = inner.Err
		}
		return fmt.Errorf("could not reach %s: %s", req.URL.Hostname(), reason(err))
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("%s refused the alert: %s", req.URL.Hostname(), res.Status)
	}
	return nil
}
