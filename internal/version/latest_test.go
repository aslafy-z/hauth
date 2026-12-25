package version

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"0.3.1", "0.3.0", true},
		{"0.10.0", "0.9.9", true},
		{"1.0.0", "0.99.99", true},
		{"v0.3.1", "0.3.0", true},
		{"0.3.0", "0.3.0", false},
		{"0.2.9", "0.3.0", false},
		{"0.3.1", "dev", false},
		{"0.3.1", "main-1234567", false},
		{"0.4.0-rc.1", "0.3.0", false},
		{"", "0.3.0", false},
	} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q, %q) = %v", c.a, c.b, got)
		}
	}
}

func TestLatest(t *testing.T) {
	to, status := "/aslafy-z/hauth/releases/tag/v0.3.1", http.StatusFound
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		if to != "" {
			w.Header().Set("Location", to)
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	defer func(was string) { latestPage = was }(latestPage)
	latestPage = srv.URL + "/latest"

	if got, err := Latest(context.Background()); err != nil || got != "0.3.1" || asked != 1 {
		t.Errorf("Latest() = %q, %v, in %d requests", got, err, asked)
	}
	to = "/login?return_to=releases"
	if got, err := Latest(context.Background()); err == nil {
		t.Errorf("a redirect to another page gives %q", got)
	}
	to, status = "", http.StatusTooManyRequests
	if got, err := Latest(context.Background()); err == nil {
		t.Errorf("a refusal gives %q", got)
	}
}
