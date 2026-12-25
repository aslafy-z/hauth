//go:build !linux && !darwin

package remote

// Only the process group of an agent is ended, by the hauth that started it.
func killMarked(string) {}
func note(string, int)  {}
func killNoted(string)  {}
