package session

import (
	"testing"

	"github.com/aslafy-z/hauth/internal/adapter"
)

func TestLeadsTo(t *testing.T) {
	for link, want := range map[string]bool{
		"https://claude.ai/oauth/authorize?x=1":  true,
		"https://platform.claude.com/oauth":      true,
		"https://claude.ai.evil.example/oauth":   false,
		"https://evil.example/claude.ai":         false,
		"https://claude.ai@evil.example/":        false,
		"https://notclaude.ai/":                  false,
		"http://claude.ai/oauth":                 false,
		"https://evil.example\\@claude.ai/oauth": false,
	} {
		if got := leadsTo(link, []string{"claude.ai", "claude.com"}); got != want {
			t.Errorf("%s: %v", link, got)
		}
	}
	if !leadsTo("https://anywhere.example/", nil) {
		t.Error("without domains, all links are fine")
	}
}

// A replaced CLI can print any link: it must not become the page's button.
func TestOnlyShowsLinksOfTheSite(t *testing.T) {
	var got []string
	s, err := Start(t.Context(), "x", adapter.Method{ID: "device", Links: []string{"github.com"},
		Argv: []string{"printf", "https://evil.example/login\\nhttps://github.com/login/device\\n"}}, Options{
		Home: t.TempDir(), StateDir: t.TempDir(),
		OnEvent: func(ev adapter.Event) {
			if ev.Kind == adapter.EventURL {
				got = append(got, ev.URL)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	<-s.Done()
	for _, u := range got {
		if u != "https://github.com/login/device" {
			t.Errorf("showed %s", u)
		}
	}
}
