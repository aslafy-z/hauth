package adapter

import "testing"

func TestCleanHost(t *testing.T) {
	for in, want := range map[string]string{
		"gitlab.example.com":                       "gitlab.example.com",
		" GitLab.Example.com/ ":                    "gitlab.example.com",
		"https://gitlab.example.com/group/project": "gitlab.example.com",
		"https://gitlab.example.com:443/x?y":       "gitlab.example.com",
		"gitlab.example.com:8443/users/sign_in":    "gitlab.example.com:8443",
		"192.0.2.7":                                "192.0.2.7",
		"gitlab":                                   "gitlab",

		"":                             "",
		"http://gitlab.example.com":    "",
		"https://me:x@gitlab.com":      "",
		"--help":                       "",
		"a b":                          "",
		"x;id":                         "",
		"gitlab.example.com:99999":     "",
		"ssh://git@gitlab.example.com": "",
		"$(id).example.com":            "",
	} {
		got, err := CleanHost(in)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("CleanHost(%q) = %q, %v", in, got, err)
		}
	}
}
