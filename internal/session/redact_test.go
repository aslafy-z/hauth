package session

import (
	"math/rand"
	"strings"
	"testing"
)

func TestRedactPatterns(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"gh token", "token: ghp_" + strings.Repeat("A", 36) + " ok", "token: [REDACTED] ok"},
		{"gh fine-grained token", "github_pat_" + strings.Repeat("A", 40), "[REDACTED]"},
		{"gitlab token", "glpat-" + strings.Repeat("a", 20) + ".01.x", "[REDACTED]"},
		{"gh oauth", "gho_" + strings.Repeat("x", 20), "[REDACTED]"},
		{"anthropic", "key sk-ant-api03-abcdefghijkl", "key [REDACTED]"},
		{"openai", "sk-" + strings.Repeat("b", 24), "[REDACTED]"},
		{"jwt", "id eyJ" + strings.Repeat("a", 20) + "." + strings.Repeat("b", 12) + "." + strings.Repeat("c", 12), "id [REDACTED]"},
		{"bearer", "Authorization: Bearer abc123def456", "Authorization: [REDACTED]"},
		{"clean", "Open https://example.com and enter ABCD-1234", "Open https://example.com and enter ABCD-1234"},
	}
	for _, tc := range cases {
		if got := string(Redact([]byte(tc.in))); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestStreamRedactorBoundary(t *testing.T) {
	chunks := []string{"your token is gh", "p_", strings.Repeat("Z", 30), " done\n"}
	r := NewStreamRedactor()
	var out strings.Builder
	for _, c := range chunks {
		out.Write(r.Write([]byte(c)))
	}
	out.Write(r.Flush())
	got := out.String()
	if strings.Contains(got, "ghp_") {
		t.Fatalf("secret leaked across chunk boundary: %q", got)
	}
	if !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("secret not redacted: %q", got)
	}
	if !strings.HasSuffix(got, " done\n") {
		t.Fatalf("trailing text lost: %q", got)
	}
}

// Typing is echoed one key at a time, and "s" may begin "sk-...".
func TestStreamRedactorRelease(t *testing.T) {
	secret := "sk-ant-" + strings.Repeat("q", 40)
	for in, want := range map[string]string{
		"ls\n":                     "ls\n",
		"cd task-list; big\n":      "cd task-list; big\n",
		"key " + secret + " end\n": " end\n",
	} {
		r := NewStreamRedactor()
		var out strings.Builder
		for i := range len(in) {
			out.Write(r.Write([]byte(in[i : i+1])))
			out.Write(r.Release())
			if !strings.Contains(in, secret) && out.String() != in[:i+1] {
				t.Errorf("after %q the screen shows %q", in[:i+1], out.String())
			}
		}
		out.Write(r.Flush())
		got := out.String()
		if !strings.HasSuffix(got, want) || strings.Contains(got, strings.Repeat("q", 20)) {
			t.Errorf("%q shows as %q", in, got)
		}
		if strings.Contains(in, secret) && strings.Count(got, redactedMark) != 1 {
			t.Errorf("secret not cut once: %q", got)
		}
	}
}

func TestStreamRedactorPassthrough(t *testing.T) {
	r := NewStreamRedactor()
	var out strings.Builder
	out.Write(r.Write([]byte("Paste code: ")))
	out.Write(r.Flush())
	if out.String() != "Paste code: " {
		t.Fatalf("plain prompt mangled: %q", out.String())
	}
}

// A real token holds letters that could begin another one.
func TestStreamRedactorHidesRandomTokens(t *testing.T) {
	const letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-"
	r := rand.New(rand.NewSource(1))
	for range 2000 {
		secret := []byte("sk-ant-oat01-")
		for range 90 {
			secret = append(secret, letters[r.Intn(len(letters))])
		}
		in := "token: " + string(secret) + "\r\ndone\r\n"
		cut := 7 + r.Intn(len(secret))
		var split, typed []byte
		a, b := NewStreamRedactor(), NewStreamRedactor()
		split = append(append(a.Write([]byte(in[:cut])), a.Write([]byte(in[cut:]))...), a.Flush()...)
		for i := range in {
			typed = append(typed, b.Write([]byte(in[i:i+1]))...)
		}
		typed = append(typed, b.Flush()...)
		for _, out := range [][]byte{split, typed} {
			if want := "token: " + redactedMark + "\r\ndone\r\n"; string(out) != want {
				t.Fatalf("%q came out as %q", in, out)
			}
		}
	}
}
