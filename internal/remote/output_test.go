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

const (
	// What the real one prints around a cut of the network.
	lost = "\x1b[8A\x1b[J·|· Reconnecting · retrying in 64.7s · disconnected 0s\n"
	back = "\x1b[1A\x1b[J[13:49:03] Reconnected after 55s\n"
)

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
		"back from a cut":  {frame(session("a", "web"), folder) + lost + back, "https://claude.ai/code/session_a"},
		"another site":     {"https://claude.ai.evil.test/code?environment=env_1\n", ""},
	} {
		if got := claudeLink(tc.out, "web"); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func TestLostClaude(t *testing.T) {
	again := "·/· Reconnecting · retrying in 66.0s · disconnected 0s\n" // nothing to clear
	for out, want := range map[string]bool{
		"": false, "x": false, "Connected\n": false,
		lost: true, "Connected\n" + again: true, lost + back: false, back + again: true,
		lost + "[13:50:02] Something else\n": false,
	} {
		if got := lostClaude(out); got != want {
			t.Errorf("lostClaude(%q) = %v", out, got)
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
	folder := "https://claude.ai/code?environment=env_2\n"
	start := time.Now().Add(-time.Hour)
	cuts := strings.Repeat(lost+back, 150)
	f.fails = "--output=cat" // the journal does not answer in time
	if r := list("active", "running", folder+cuts, start); r.Link != "" {
		t.Errorf("without a journal: %+v", r)
	}
	f.fails = ""
	if r := list("active", "running", folder+cuts, start); r.Link == "" || r.Offline {
		t.Errorf("back from many cuts: %+v", r)
	}
	if r := list("active", "running", cuts+lost, start); r.Link == "" || !r.Offline {
		t.Errorf("cut off, and its link gone from the journal: %+v", r)
	}
	if r := list("active", "running", cuts, start.Add(time.Minute)); r.Link != "" {
		t.Errorf("the link of the run before: %+v", r)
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
