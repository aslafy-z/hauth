package remote

import "testing"

func TestSameDisk(t *testing.T) {
	dir := t.TempDir()
	if !sameDisk(dir, dir) {
		t.Error("a folder is not on its own disk")
	}
	if sameDisk(dir, "/proc") {
		t.Error("/proc is on the disk of a folder")
	}
	if sameDisk(dir, dir+"/missing") {
		t.Error("a missing folder is on a disk")
	}
}
