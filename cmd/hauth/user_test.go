package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNameUser(t *testing.T) {
	const image = "root:x:0:0:root:/root:/bin/bash\nagent:x:1000:1000::/home/agent:/bin/sh\n"
	for name, tc := range map[string]struct {
		passwd    string
		uid       int
		home, now string
	}{
		"a NAS user":      {image, 1026, "/home/agent", "root:x:0:0:root:/root:/bin/bash\nagent:x:1026:100::/home/agent:/bin/sh\n"},
		"the image's own": {image, 1000, "", image},
		"root":            {image, 0, "", image},
		"another image":   {"root:x:0:0:root:/root:/bin/bash\n", 1026, "", "root:x:0:0:root:/root:/bin/bash\n"},
		"no last newline": {strings.TrimSpace(image), 1026, "/home/agent", "root:x:0:0:root:/root:/bin/bash\nagent:x:1026:100::/home/agent:/bin/sh"},
	} {
		file := filepath.Join(t.TempDir(), "passwd")
		if err := os.WriteFile(file, []byte(tc.passwd), 0o600); err != nil {
			t.Fatal(err)
		}
		home, err := nameUser(file, tc.uid, 100)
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
	file := filepath.Join(t.TempDir(), "passwd")
	if err := os.WriteFile(file, []byte(image), 0o400); err != nil {
		t.Fatal(err)
	}
	if home, err := nameUser(file, 1026, 100); err == nil || home != "" {
		t.Errorf("a system's own passwd: %q, %v", home, err)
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
