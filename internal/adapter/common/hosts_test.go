package common

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/aslafy-z/hauth/internal/adapter"
)

func TestHostEntries(t *testing.T) {
	gh := "github.com:\n    git_protocol: https\n    users:\n        me:\n            oauth_token: x\n    user: me\n" +
		"# mine\n\"ghe.example.com\":\n  user: 'jo'\n"
	got := HostEntries([]byte(gh), "")
	if !slices.Equal(HostNames(got), []string{"github.com", "ghe.example.com"}) || got[0].Fields["user"] != "me" || got[1].Fields["user"] != "jo" {
		t.Errorf("gh: %+v", got)
	}
	if _, deep := got[0].Fields["oauth_token"]; deep {
		t.Error("a deeper level was taken for a field of the host")
	}
	glab := "git_protocol: ssh\nhosts:\n    # the servers\n    gitlab.com:\n        token: !!null abc\n        user: me\n" +
		"    gitlab.example.com:8443:\n        token: \"\"\nlast: x\n"
	got = HostEntries([]byte(glab), "hosts")
	if !slices.Equal(HostNames(got), []string{"gitlab.com", "gitlab.example.com:8443"}) || got[0].Fields["token"] != "abc" || got[1].Fields["token"] != "" {
		t.Errorf("glab: %+v", got)
	}
	for _, bad := range []string{"", "{}\n", "hosts:\n", "<script>:\n    user: x\n", "   \n\t:\n", "a b:\n  user: x\n", "hosts: {gitlab.com: {token: x}}\n"} {
		if got := HostEntries([]byte(bad), ""); len(got) > 0 && got[0].Host != "hosts" {
			t.Errorf("%q: %+v", bad, got)
		}
		if got := HostEntries([]byte(bad), "hosts"); len(got) > 0 {
			t.Errorf("%q under hosts: %+v", bad, got)
		}
	}
}

func TestSetHosts(t *testing.T) {
	const local = "editor: vim\nhosts:\n    # the servers\n    a.example.com:\n        token: a1\n    b.example.com:\n        token: b1\n    mine.example.com:\n        token: m\n\nhost: a.example.com\n"
	const stored = "editor: nano\nhosts:\n  b.example.com:\n    token: b2\n  a.example.com:\n    token: a2\n  c.example.com:\n    token: c2"
	for name, c := range map[string]struct{ local, stored, under, want string }{
		"nested": {local, stored, "hosts",
			"editor: vim\nhosts:\n    # the servers\n    a.example.com:\n        token: a1\n    b.example.com:\n      token: b2\n    mine.example.com:\n        token: m\n    c.example.com:\n      token: c2\n\nhost: a.example.com\n"},
		"no server here":      {"editor: vim", stored, "hosts", "editor: vim\nhosts:\n    b.example.com:\n      token: b2\n    c.example.com:\n      token: c2\n"},
		"empty here":          {"hosts: {}\nhost: x\n", "hosts:\n  b.example.com:\n    token: b2\n", "hosts", "hosts:\n    b.example.com:\n      token: b2\nhost: x\n"},
		"nothing stored":      {local, "editor: nano\n", "hosts", strings.Replace(local, "    b.example.com:\n        token: b1\n", "", 1)},
		"at the top":          {"a.example.com:\n    user: x\nb.example.com:\n    user: old\n    users:\n        old:", "b.example.com:\n    user: new\na.example.com:\n    user: y\n", "", "a.example.com:\n    user: x\nb.example.com:\n    user: new\n"},
		"signed out there":    {"{}\n", "b.example.com:\n    user: new\n", "", "b.example.com:\n    user: new\n"},
		"a comment between":   {"hosts:\n    a.example.com:\n        token: a1\n# mine\n    b.example.com:\n        token: b1\n# end\nhost: x\n", stored, "hosts", "hosts:\n    a.example.com:\n        token: a1\n    # mine\n    b.example.com:\n      token: b2\n    c.example.com:\n      token: c2\n# end\nhost: x\n"},
		"a comment in theirs": {"hosts:\n    a.example.com:\n        token: a1\n", "hosts:\n    a.example.com:\n        token: a2\n# mine\n    b.example.com:\n# hers\n        token: b2\n", "hosts", "hosts:\n    a.example.com:\n        token: a1\n    b.example.com:\n    # hers\n        token: b2\n"},
		"twice":               {"b.example.com:\n    user: x\nb.example.com:\n    user: y\n", "b.example.com:\n    user: z\n", "", "b.example.com:\n    user: z\n"},
	} {
		got := string(SetHosts([]byte(c.local), []byte(c.stored), c.under, []string{"b.example.com", "c.example.com"}))
		if got != c.want {
			t.Errorf("%s:\n%s", name, got)
		}
	}
}

func TestHostLogins(t *testing.T) {
	signedIn := func(e HostEntry) bool { return e.Fields["user"] != "" }
	read := func(content, under string) map[string]string {
		return HostLogins([]byte(content), under, "token", signedIn)
	}
	const plain = "a.example.com:\n    token: x\n    user: me\nb.example.com:\n    user: me\nc.example.com:\n    git_protocol: ssh\n"
	want := read(plain, "")
	if len(want) != 2 || want["b.example.com"] != adapter.InKeyring || want["a.example.com"] == "" {
		t.Errorf("%q", want)
	}
	// The same, however it is written.
	for name, content := range map[string]string{
		"nested":   "editor: vim\nhosts:\n  a.example.com:\n    token: !!null x\n    user: \"me\"\n  b.example.com:\n    user: me\nlast: 1\n",
		"comments": "hosts:\n    # first\n    a.example.com:\n# token: y\n        token: x\n\n        user: me\n    b.example.com:\n        user: me",
		"windows":  "hosts:\r\n    a.example.com:\r\n        token: x\r\n        user: me\r\n    b.example.com:\r\n        user: me\r\n",
	} {
		if got := read(content, "hosts"); !maps.Equal(got, want) {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	if got := read(strings.Replace(plain, "token: x", "token: y", 1), ""); got["a.example.com"] == want["a.example.com"] {
		t.Error("another token is the same login")
	}
}
