//go:build !linux

package remote

// Unkept reports whether the home directory is deleted with a container.
func (m *Manager) Unkept() bool { return false }

// OnVolume reports whether a folder outlives the container.
func OnVolume(string) bool { return false }

func inContainer() bool { return false }

func onOwnMount(string) bool { return false }
