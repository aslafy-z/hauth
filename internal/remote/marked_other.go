//go:build !linux

package remote

// killMarked needs /proc: elsewhere, only an agent's process group is ended.
func killMarked(string) {}
