package common

import (
	"slices"
	"testing"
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

func TestMergeHosts(t *testing.T) {
	const local = "editor: vim\nhosts:\n    # the servers\n    a.example.com:\n        token: a1\n    b.example.com:\n        token: b1\n    mine.example.com:\n        token: m\n\nhost: a.example.com\n"
	const stored = "editor: nano\nhosts:\n  b.example.com:\n    token: b2\n  a.example.com:\n    token: a2\n  c.example.com:\n    token: c2"
	for name, c := range map[string]struct{ local, stored, under, want string }{
		"nested": {local, stored, "hosts",
			"editor: vim\nhosts:\n    # the servers\n    a.example.com:\n        token: a1\n    b.example.com:\n      token: b2\n    mine.example.com:\n        token: m\n\n    c.example.com:\n      token: c2\nhost: a.example.com\n"},
		"no server here":   {"editor: vim", stored, "hosts", "editor: vim\nhosts:\n    b.example.com:\n      token: b2\n    c.example.com:\n      token: c2\n"},
		"empty here":       {"hosts: {}\nhost: x\n", "hosts:\n  b.example.com:\n    token: b2\n", "hosts", "hosts:\n    b.example.com:\n      token: b2\nhost: x\n"},
		"nothing stored":   {local, "editor: nano\n", "hosts", local},
		"at the top":       {"a.example.com:\n    user: x\nb.example.com:\n    user: old\n    users:\n        old:", "b.example.com:\n    user: new\na.example.com:\n    user: y\n", "", "a.example.com:\n    user: x\nb.example.com:\n    user: new\n"},
		"signed out there": {"{}\n", "b.example.com:\n    user: new\n", "", "b.example.com:\n    user: new\n"},
	} {
		if got := string(MergeHosts([]byte(c.local), []byte(c.stored), c.under, "a.example.com")); got != c.want {
			t.Errorf("%s:\n%s", name, got)
		}
	}
}
