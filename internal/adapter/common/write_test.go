package common

import "testing"

func TestHoldsLogin(t *testing.T) {
	for content, want := range map[string]bool{
		"": false, "{": false, "{}": false, "null": false, "[1]": false,
		`{"tokens":null,"last_refresh":"2026"}`:       false,
		`{"tokens":{"access":""}}`:                    false,
		`{"tokens":{"access":"x"}}`:                   true,
		`{"OPENAI_API_KEY":"x","tokens":null}`:        true,
		`{"anthropic":{"type":"oauth","expires":12}}`: true,
	} {
		if got := HoldsLogin([]byte(content), "last_refresh"); got != want {
			t.Errorf("%q: %v", content, got)
		}
	}
}
