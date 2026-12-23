package agy

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aslafy-z/hauth/internal/adapter"
	"github.com/aslafy-z/hauth/internal/adapter/common"
)

func TestLoginDetector(t *testing.T) {
	raw, err := os.ReadFile("../../../testdata/agy-login-no-browser.txt")
	if err != nil {
		t.Fatal(err)
	}
	m := New(common.Config{Home: t.TempDir(), StateDir: t.TempDir()}).Methods()[0]
	var url, prompt bool
	for _, e := range common.ReplayTranscript(m.Detect(), raw) {
		switch e.Kind {
		case adapter.EventURL:
			url = strings.HasPrefix(e.URL, "https://accounts.google.com/")
		case adapter.EventPrompt:
			prompt = true
		}
	}
	if !url || !prompt {
		t.Fatalf("url=%v prompt=%v", url, prompt)
	}
}

func TestGlobPathsProbe(t *testing.T) {
	cfg := common.Config{Home: t.TempDir(), StateDir: t.TempDir()}
	a := New(cfg)
	st, err := a.Probe(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Source != adapter.SourceNone {
		t.Fatalf("source = %v", st.Source)
	}

	dir := filepath.Join(cfg.Home, ".gemini/antigravity-cli/tokens")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err = a.Probe(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Source != adapter.SourceFileExternal {
		t.Fatalf("recursive glob missed nested file, source = %v", st.Source)
	}
}

func TestExpensiveProbe(t *testing.T) {
	for _, tc := range []struct {
		name  string
		code  int
		valid adapter.Validity
		src   adapter.Source
	}{
		{"signed in through a keyring", 0, adapter.ValidityValid, adapter.SourceFileExternal},
		{"signed out", 1, adapter.ValidityInvalid, adapter.SourceNone},
		{"command not understood", 2, adapter.ValidityUnknown, adapter.SourceNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := common.Config{Home: t.TempDir(), StateDir: t.TempDir()}
			cfg.Runner = func(_ context.Context, name string, args ...string) (string, string, int, error) {
				if got := name + " " + strings.Join(args, " "); got != "agy login --status" {
					t.Errorf("unexpected command %q", got)
				}
				return "", "", tc.code, nil
			}
			st, err := New(cfg).Probe(context.Background(), false)
			if err != nil {
				t.Fatal(err)
			}
			if st.Valid != tc.valid || st.Source != tc.src {
				t.Fatalf("valid=%v source=%v", st.Valid, st.Source)
			}
		})
	}
}
