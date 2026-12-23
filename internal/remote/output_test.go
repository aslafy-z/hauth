package remote

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func frame(lines ...string) string {
	return "\x1b[8A\x1b[J" + strings.Join(lines, "\n") + "\n"
}

func TestFramesDropRepeats(t *testing.T) {
	intro := "Enable Remote Control? done\n"
	first := frame("Connected", "Capacity: 0/32", "help")
	more := frame("Connected", "Capacity: 1/32", "help")
	shorter := frame("Connected", "Capacity: 1/32")
	in := intro + first + first + first + more + more + shorter + shorter + first + "partial"
	want := intro + first + more + shorter + first
	for _, size := range []int{1, 7, len(in)} {
		var out bytes.Buffer
		f := &frames{out: &out}
		for rest := in; rest != ""; {
			n := min(size, len(rest))
			if w, err := f.Write([]byte(rest[:n])); err != nil || w != n {
				t.Fatalf("write: %d, %v", w, err)
			}
			rest = rest[n:]
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); got != want+"partial" {
			t.Errorf("chunks of %d:\n got %q\nwant %q", size, got, want+"partial")
		}
	}
}

func TestClaudeLink(t *testing.T) {
	session := func(id, name string) string {
		return "    \x1b]8;;https://claude.ai/code/session_" + id + "?from=cli\x07" + name + "\x1b]8;;\x07"
	}
	folder := "Continue coding in the Claude mobile app or https://claude.ai/code?environment=env_1"
	for name, tc := range map[string]struct{ out, want string }{
		"nothing yet":      {"Starting\n", ""},
		"folder only":      {folder + "\n", "https://claude.ai/code?environment=env_1"},
		"one conversation": {folder + "\n" + frame("Connected", session("a", "renamed"), folder), "https://claude.ai/code/session_a"},
		"its own of two":   {frame(session("a", "other"), session("b", "web"), folder), "https://claude.ai/code/session_b"},
		"none of two":      {frame(session("a", "x"), session("b", "y"), folder), "https://claude.ai/code?environment=env_1"},
		"closed since":     {frame(session("a", "web"), folder) + frame("Connected", folder), "https://claude.ai/code?environment=env_1"},
		"another site":     {"https://claude.ai.evil.test/code?environment=env_1\n", ""},
	} {
		if got := claudeLink(tc.out, "web"); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestListLinksAndQuestion(t *testing.T) {
	m, f, home := newTest(t)
	id, err := m.Add(t.Context(), Spec{Harness: "claude", Dir: mkdir(t, home, "web")}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	list := func(state, sub, log string, since time.Time) Remote {
		t.Helper()
		f.show = fmt.Sprintf("Id=%s\nActiveState=%s\nSubState=%s\nStateChangeTimestamp=@%d\n", unitName(id), state, sub, since.Unix())
		f.log = log
		rs, err := m.List(t.Context())
		if err != nil || len(rs) != 1 {
			t.Fatalf("%v, %v", rs, err)
		}
		return rs[0]
	}
	if r := list("active", "running", "hello\n", time.Now()); !r.Starting || r.Link != "" {
		t.Errorf("just started: %+v", r)
	}
	if r := list("active", "running", "hello\n", time.Now().Add(-time.Hour)); r.Starting {
		t.Errorf("silent for an hour: %+v", r)
	}
	if r := list("active", "running", "https://claude.ai/code?environment=env_1\n", time.Now()); r.Starting || r.Link == "" {
		t.Errorf("ready: %+v", r)
	}
	question := "Enable Remote Control? (y/n)\nRemote Control did not start: \"Enable Remote Control?\" got no answer. Run it at a terminal.\nerror: claude exited with 1\n"
	if r := list("activating", "auto-restart", question, time.Now()); !r.AsksConsent {
		t.Errorf("question: %+v", r)
	}
	if r := list("inactive", "dead", question, time.Now()); r.AsksConsent {
		t.Errorf("stopped by its user: %+v", r)
	}
	if r := list("activating", "auto-restart", "error: other\n", time.Now()); r.AsksConsent {
		t.Errorf("other failure: %+v", r)
	}
}

func TestAllowAnswersOnlyThatQuestion(t *testing.T) {
	m, _, home := newTest(t)
	id, err := m.Add(t.Context(), Spec{Harness: "claude", Dir: mkdir(t, home, "web")}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	am, err := m.Allow(id)
	if err != nil {
		t.Fatal(err)
	}
	answers := func(line string) (out string) {
		for _, ev := range am.Detect().Feed(line) {
			out += ev.Respond
		}
		return out
	}
	if got := answers("Enable Remote Control? (y/n) "); got != "y\r" {
		t.Errorf("answer: %q", got)
	}
	if got := answers("Delete everything? (y/n) "); got != "" {
		t.Errorf("answered another question: %q", got)
	}
	codex, err := m.Add(t.Context(), Spec{Harness: "codex"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Allow(codex); err == nil {
		t.Error("allowed codex")
	}
}
