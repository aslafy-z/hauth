package remote

import "testing"

func TestOnVolume(t *testing.T) {
	const root = "1 0 0:50 / / rw - overlay overlay rw\n2 1 0:51 / /proc rw - proc proc rw\n"
	for _, c := range []struct {
		name, mounts string
		want         bool
	}{
		{"no volume", root, false},
		{"a volume", root + "3 1 8:1 /v/_data /home/agent rw - ext4 /dev/sda1 rw\n", true},
		{"the same disk as the container", "1 0 8:1 /vfs/dir/x / rw - ext4 /dev/sda1 rw\n3 1 8:1 /v/_data /home/agent rw master:1 - ext4 /dev/sda1 rw\n", true},
		{"a volume on its parent", root + "3 1 8:1 /v/_data /home rw - ext4 /dev/sda1 rw\n", true},
		{"a volume for its projects", root + "3 1 8:1 /v/_data /home/agent/projects rw - ext4 /dev/sda1 rw\n", false},
		{"a volume of another user", root + "3 1 8:1 /v/_data /home/agent2 rw - ext4 /dev/sda1 rw\n", false},
		{"memory", root + "3 1 0:60 / /home/agent rw - tmpfs tmpfs rw\n", false},
		{"a volume over memory", root + "3 1 0:60 / /home rw - tmpfs tmpfs rw\n4 3 8:1 /v/_data /home/agent rw - ext4 /dev/sda1 rw\n", true},
	} {
		if got := onVolume(c.mounts, "/home/agent"); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
	if !onVolume(root+`3 1 8:1 / /home/my\040agent rw - ext4 /dev/sda1 rw`, "/home/my agent") {
		t.Error("a path with a space")
	}
}
