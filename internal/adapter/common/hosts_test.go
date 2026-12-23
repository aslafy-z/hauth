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
