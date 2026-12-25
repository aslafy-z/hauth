//go:build !linux

package remote

// Unkept reports whether the home directory is deleted with a container.
func (m *Manager) Unkept() bool { return false }
