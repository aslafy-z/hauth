package alert

import (
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestSender(t *testing.T) {
	var got []string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		title, _ := new(mime.WordDecoder).DecodeHeader(r.Header.Get("Title"))
		got = append(got, r.Method+" "+r.URL.Path+" "+title+": "+string(body))
		w.WriteHeader(status)
	}))
	defer srv.Close()
	s := New(t.TempDir())
	ctx := t.Context()

	if err := s.Send(ctx, "x", "y"); err != nil || len(got) != 0 {
		t.Errorf("off: %v, %q", err, got)
	}
	for _, bad := range []string{"my-topic", "https://ntfy.sh", "https://ntfy.sh/", "file:///etc/passwd", "https:///x"} {
		if s.Set(ctx, bad) == nil || s.Address() != "" {
			t.Errorf("took %q", bad)
		}
	}
	status = http.StatusForbidden
	if err := s.Set(ctx, srv.URL+"/secret-topic"); err == nil || strings.Contains(err.Error(), "secret-topic") || s.Address() != "" {
		t.Errorf("refused address: %v, kept %q", err, s.Address())
	}
	status, got = http.StatusOK, nil
	if err := s.Set(ctx, " "+srv.URL+"/secret-topic\n"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(s.path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", info, err)
	}
	if err := s.Send(ctx, "café needs you", "Sign in."); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1] != "POST /secret-topic café needs you: Sign in." {
		t.Errorf("%q", got)
	}
	srv.Close()
	if err := s.Send(ctx, "x", "y"); err == nil || err.Error() != "could not reach 127.0.0.1: nothing answers there" {
		t.Errorf("server gone: %v", err)
	}
	if err := s.Set(ctx, ""); err != nil || s.Address() != "" {
		t.Errorf("turning off: %v", err)
	}
}

func TestReason(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	if err := post(t.Context(), srv.URL+"/topic", "x", "y"); err == nil || !strings.HasSuffix(err.Error(), ": its certificate is not valid") {
		t.Errorf("an unknown certificate: %v", err)
	}
	for want, err := range map[string]error{
		"no server has this name": &net.OpError{Op: "dial", Err: &net.DNSError{Name: "ntfy.example.com", IsNotFound: true}},
		"no answer in time":       &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded},
		"broken":                  errors.New("broken"),
	} {
		if got := reason(err); got != want {
			t.Errorf("%v reads %q", err, got)
		}
	}
}
