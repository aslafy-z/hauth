package kiosk

import (
	"compress/gzip"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/aslafy-z/hauth/internal/version"
)

func TestAssets(t *testing.T) {
	s := newTestServer(t, newStubController())
	get := func(path, encoding, have string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", path, nil)
		req.Host = "localhost"
		req.Header.Set("Accept-Encoding", encoding)
		if have != "" {
			req.Header.Set("If-None-Match", have)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		return rec
	}
	for path, kind := range map[string]string{"/": "text/html", "/index.html": "text/html", "/app.js": "javascript", "/style.css": "text/css", "/vendor/xterm.js": "javascript"} {
		plain, small := get(path, "", ""), get(path, "br, gzip;q=0.8", "")
		if plain.Code != 200 || plain.Header().Get("Content-Encoding") != "" || !strings.Contains(plain.Header().Get("Content-Type"), kind) {
			t.Errorf("%s: %d %v", path, plain.Code, plain.Header())
		}
		if small.Header().Get("Content-Encoding") != "gzip" || !strings.Contains(small.Header().Get("Content-Type"), kind) {
			t.Fatalf("%s compressed: %v", path, small.Header())
		}
		z, err := gzip.NewReader(small.Body)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(z); err != nil || string(got) != plain.Body.String() {
			t.Errorf("%s: compressed and plain differ, %v", path, err)
		}
		if again := get(path, "gzip", small.Header().Get("ETag")); again.Code != 304 || again.Body.Len() != 0 {
			t.Errorf("%s again: %d", path, again.Code)
		}
	}
	for _, path := range []string{"/vendor/", "/nope.js", "/../server.go"} {
		if c := get(path, "", "").Code; c == 200 {
			t.Errorf("%s: %d", path, c)
		}
	}
	if page := get("/", "", "").Body.String(); !strings.Contains(page, ">hauth "+version.Version+"<") {
		t.Error("the page does not say its version")
	} else if !strings.Contains(page, `data-build="`+s.build+`"`) || len(s.build) != 16 {
		t.Errorf("the page does not carry its build, %q", s.build)
	}
	if !strings.Contains(get("/style.css", "", "").Body.String(), "[hidden] { display: none !important; }") {
		t.Error("what is hidden may show")
	}
	if get("/app.js", "gzip;q=0", "").Header().Get("Content-Encoding") != "" {
		t.Error("compressed for a client that refuses it")
	}
}

func TestBuildFollowsThePage(t *testing.T) {
	build := func(js string) string {
		_, b := assets(fstest.MapFS{"index.html": {Data: []byte("{{build}}")}, "app.js": {Data: []byte(js)}})
		return b
	}
	one, again, other := build("a"), build("a"), build("b")
	if one != again || one == other {
		t.Errorf("builds %q, %q and %q", one, again, other)
	}
}
