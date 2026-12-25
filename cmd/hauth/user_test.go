package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNameUser(t *testing.T) {
	const (
		root  = "root:x:0:0:root:/root:/bin/bash\n"
		web   = "www-data:x:33:33:www-data:/var/www:/usr/sbin/nologin\n"
		image = root + web + "agent:x:1000:1000::/home/agent:/bin/sh\n"
	)
	for name, tc := range map[string]struct {
		passwd    string
		mode      os.FileMode
		uid       int
		chosen    string // the volume is always on /root
		home, now string
	}{
		"a NAS user, with their home":  {image, 0o666, 1026, "/data", "/data", root + web + "agent:x:1026:100::/data:/bin/sh\n"},
		"a NAS user after a restart":   {root + "agent:x:1026:100::/data:/bin/sh\n", 0o666, 1026, "/data", "", root + "agent:x:1026:100::/data:/bin/sh\n"},
		"a NAS user":                   {image, 0o666, 1026, "/", "/home/agent", root + web + "agent:x:1026:100::/home/agent:/bin/sh\n"},
		"the image's own":              {image, 0o666, 1000, "/home/agent", "", image},
		"a user of the system":         {image, 0o666, 33, "/var/www", "/home/agent", root + "www-data:x:33:33:www-data:/home/agent:/bin/sh\nagent:x:1000:1000::/home/agent:/bin/sh\n"},
		"a user with their home":       {image, 0o666, 33, "/data", "", image},
		"root, with a volume on /root": {image, 0o666, 0, "/root", "", image},
		"root of a machine":            {image, 0o644, 0, "", "", image},
		"an unknown user of a machine": {image, 0o644, 1026, "", "", image},
		"another image":                {root, 0o666, 1026, "", "", root},
		"no last newline":              {strings.TrimSpace(image), 0o666, 1026, "", "/home/agent", root + web + "agent:x:1026:100::/home/agent:/bin/sh"},
	} {
		file := filepath.Join(t.TempDir(), "passwd")
		if err := errors.Join(os.WriteFile(file, []byte(tc.passwd), 0o600), os.Chmod(file, tc.mode)); err != nil {
			t.Fatal(err)
		}
		home, err := nameUser(file, tc.uid, 100, tc.chosen, func(home string) bool { return home == "/root" })
		if err != nil || home != tc.home {
			t.Errorf("%s: %q, %v", name, home, err)
		}
		if now, err := os.ReadFile(file); err != nil || string(now) != tc.now {
			t.Errorf("%s: the file is\n%s, %v", name, now, err)
		}
	}
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	// As in a container that is read-only: the home is right all the same.
	file := filepath.Join(t.TempDir(), "passwd")
	if err := errors.Join(os.WriteFile(file, []byte(image), 0o600), os.Chmod(file, 0o442)); err != nil {
		t.Fatal(err)
	}
	if home, err := nameUser(file, 1026, 100, "/", func(string) bool { return false }); err == nil || home != "/home/agent" {
		t.Errorf("a file that cannot change: %q, %v", home, err)
	}
}

func TestWhoseHome(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("everything belongs to root")
	}
	home := t.TempDir()
	if got := whoseHome(home, filepath.Join(home, ".local", "share")); !strings.Contains(got, ":Z") {
		t.Errorf("mine, and refused all the same: %s", got)
	}
	if got := whoseHome("/", "/etc"); !strings.Contains(got, "sudo chown") || strings.Contains(got, "--user") {
		t.Errorf("a folder that Docker made for root: %s", got)
	}
}
