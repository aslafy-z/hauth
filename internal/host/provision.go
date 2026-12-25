package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var userName = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// Provision prepares a machine as root, for an install script or cloud-init:
// it creates the user the agents run as, lets that user's services run
// without a login, installs Podman when asked, and runs `hauth setup` as that
// user. Every step is skipped when already done.
func (h *Host) Provision(ctx context.Context, name, owner, listen, checkUpdates string, podman bool, out io.Writer) error {
	if h.mac() {
		return errors.New("--as is for a Linux server; on a Mac, run hauth setup as yourself")
	}
	if h.cfg.UID != 0 {
		return errors.New("--as needs root: run it with sudo")
	}
	if name == "root" || !userName.MatchString(name) {
		return fmt.Errorf("%q cannot be the agents' user", name)
	}
	if strings.HasPrefix(h.cfg.Self, "/root/") || strings.HasPrefix(h.cfg.Self, "/tmp/") {
		return fmt.Errorf("move hauth to /usr/local/bin first: %s cannot use %s", name, h.cfg.Self)
	}
	if podman {
		if _, err := exec.LookPath("podman"); err != nil {
			if err := h.installPodman(ctx, out); err != nil {
				return err
			}
		}
	}
	if _, err := h.run(ctx, "id", "-u", name); err != nil {
		fmt.Fprintf(out, "ok    created the user %s\n", name)
		if _, err := h.run(ctx, "useradd", "--create-home", "--shell", "/bin/bash", name); err != nil {
			return err
		}
	}
	uid, err := h.run(ctx, "id", "-u", name)
	if err != nil {
		return err
	}
	if _, err := h.run(ctx, "loginctl", "enable-linger", name); err != nil {
		return err
	}
	runtime := "/run/user/" + uid
	if err := h.waitFor(ctx, filepath.Join(runtime, "bus")); err != nil {
		return fmt.Errorf("the systemd session of %s did not start (is dbus-user-session installed?): %w", name, err)
	}
	args := []string{"--user", name, "--", "env", "XDG_RUNTIME_DIR=" + runtime,
		"HOME=" + homeOf(name), "USER=" + name, h.cfg.Self, "setup"}
	if owner != "" {
		args = append(args, "--owner", owner)
	}
	if listen != "" {
		args = append(args, "--listen", listen)
	}
	if checkUpdates != "" {
		args = append(args, "--check-updates="+checkUpdates)
	}
	if err := h.stream(ctx, out, "runuser", args...); err != nil {
		return err
	}
	fmt.Fprintf(out, "note  hauth runs as %s. Its commands start with: sudo -iu %s hauth\n", name, name)
	return nil
}

func homeOf(name string) string {
	if u, err := user.Lookup(name); err == nil {
		return u.HomeDir
	}
	return "/home/" + name
}

func (h *Host) installPodman(ctx context.Context, out io.Writer) error {
	for _, pm := range []struct {
		bin  string
		cmds [][]string
	}{
		{"apt-get", [][]string{{"update"}, {"install", "--yes", "--no-install-recommends",
			"podman", "uidmap", "dbus-user-session", "git"}}},
		{"dnf", [][]string{{"install", "--assumeyes", "podman", "git"}}},
		{"pacman", [][]string{{"--sync", "--refresh", "--needed", "--noconfirm", "podman", "git"}}},
	} {
		if _, err := exec.LookPath(pm.bin); err != nil {
			continue
		}
		for _, args := range pm.cmds {
			if err := h.stream(ctx, out, pm.bin, args...); err != nil {
				return err
			}
		}
		if pm.bin == "apt-get" {
			// The network tools Podman wants depend on its version, and no
			// release of Debian or Ubuntu has them all.
			for _, name := range []string{"passt", "slirp4netns", "netavark", "aardvark-dns"} {
				if err := h.stream(ctx, out, pm.bin, "install", "--yes", "--no-install-recommends", name); err != nil {
					fmt.Fprintf(out, "%s is not available here, going on without it\n", name)
				}
			}
		}
		return nil
	}
	return errors.New("install Podman with this system's package manager, then try again")
}

func (h *Host) stream(ctx context.Context, out io.Writer, name string, args ...string) error {
	if h.cfg.Stream != nil {
		return h.cfg.Stream(ctx, out, name, args...)
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	if name == "apt-get" {
		// A new server is often still installing its first updates.
		cmd.Args = append([]string{name, "-o", "DPkg::Lock::Timeout=300"}, args...)
	}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

func (h *Host) waitFor(ctx context.Context, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	for {
		if _, err := os.Stat(filepath.Join(h.cfg.Root, path)); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}
