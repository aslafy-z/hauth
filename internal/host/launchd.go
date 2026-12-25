package host

import (
	"cmp"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aslafy-z/hauth/internal/adapter/common"
	"github.com/aslafy-z/hauth/internal/remote"
)

// agentLabel names the service on macOS, where launchd starts what a user
// wants to have running for as long as their session is open.
const agentLabel = "io.github.aslafy-z.hauth"

func (h *Host) mac() bool { return h.cfg.OS == "darwin" }

func (h *Host) plistPath() string {
	return filepath.Join(h.cfg.Home, "Library", "LaunchAgents", agentLabel+".plist")
}

func (h *Host) macLog() string {
	return filepath.Join(h.cfg.Home, "Library", "Logs", "hauth.log")
}

// session is where launchd keeps the services of the user's session.
func (h *Host) session() string { return "gui/" + strconv.Itoa(h.cfg.UID) }

func (h *Host) loaded(ctx context.Context) bool {
	_, err := h.run(ctx, "launchctl", "print", h.session()+"/"+agentLabel)
	return err == nil
}

// checkMac refuses what launchd could not start.
func (h *Host) checkMac(ctx context.Context) error {
	if _, err := h.run(ctx, "launchctl", "print", h.session()); err != nil {
		return errors.New("nobody has a session open on this Mac as " + h.user() + ": log in on its screen, then run this again")
	}
	// A page that launchd runs is replaced; one in a terminal is not ours to stop.
	if !h.loaded(ctx) && errors.Is(h.cfg.Remotes.Systemd(ctx), remote.ErrNoSystemd) {
		return errors.New("`hauth agent` already runs, in a terminal: stop it there with Ctrl+C, then run this again")
	}
	return nil
}

// startOnMac has launchd run the page now and at each login.
func (h *Host) startOnMac(ctx context.Context, env []string) error {
	service := h.session() + "/" + agentLabel
	if h.loaded(ctx) {
		if _, err := h.run(ctx, "launchctl", "bootout", service); err != nil && h.loaded(ctx) {
			return err
		}
		// The agents end first, which takes them a while.
		if !h.within(ctx, 40*time.Second, func() bool { return !h.loaded(ctx) }) {
			return errors.New("the page does not stop: try again in a minute")
		}
	}
	for _, path := range []string{h.plistPath(), h.macLog()} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
	}
	if err := common.WriteFile(h.plistPath(), []byte(launchAgent(h.cfg.Home, h.cfg.Self, h.macLog(), env)), 0o644); err != nil {
		return err
	}
	if err := os.Remove(h.macLog()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// One that was turned off, in the settings for example, would not start.
	if _, err := h.run(ctx, "launchctl", "enable", service); err != nil {
		return err
	}
	if _, err := h.run(ctx, "launchctl", "bootstrap", h.session(), h.plistPath()); err != nil {
		return err
	}
	var why string
	up := false
	h.within(ctx, 30*time.Second, func() bool {
		data, _ := os.ReadFile(h.macLog())
		up = strings.Contains(string(data), "the page listens on ")
		why = h.pageError(ctx)
		return up || why != ""
	})
	switch {
	case up:
		return nil
	case why != "":
		return errors.New("the page does not start: " + why)
	}
	return errors.New("the page does not start: its log is " + h.macLog())
}

func (h *Host) within(ctx context.Context, limit time.Duration, done func() bool) bool {
	end := time.Now().Add(limit)
	for !done() {
		if ctx.Err() != nil || time.Now().After(end) {
			return false
		}
		time.Sleep(100 * time.Millisecond)
	}
	return true
}

// launchAgent describes the service to launchd, as remote.AgentUnit does to
// systemd.
func launchAgent(home, self, log string, env []string) string {
	var b strings.Builder
	b.WriteString(xml.Header)
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<!-- Written by `hauth setup`. Run it again to change it. -->\n<plist version=\"1.0\">\n<dict>\n")
	key := func(name, value string) { fmt.Fprintf(&b, "\t<key>%s</key>\n\t%s\n", name, value) }
	key("Label", xmlString(agentLabel))
	key("ProgramArguments", "<array>"+xmlString(self)+xmlString("agent")+"</array>")
	b.WriteString("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
	path := home + "/.local/bin:/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
	// Without a language, the terminals of the page garble accents.
	lang := cmp.Or(os.Getenv("LANG"), "en_US.UTF-8")
	for _, e := range slices.Concat([]string{"PATH=" + path, "LANG=" + lang, "HAUTH_STORE=none"}, env) {
		name, value, _ := strings.Cut(e, "=")
		fmt.Fprintf(&b, "\t\t<key>%s</key>%s\n", name, xmlString(value))
	}
	b.WriteString("\t</dict>\n")
	key("WorkingDirectory", xmlString(home))
	key("RunAtLoad", "<true/>")
	key("KeepAlive", "<true/>")
	// Others are slowed down, and the agents with them.
	key("ProcessType", xmlString("Interactive"))
	key("ExitTimeOut", "<integer>30</integer>")
	key("StandardOutPath", xmlString(log))
	key("StandardErrorPath", xmlString(log))
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

func xmlString(s string) string {
	var b strings.Builder
	b.WriteString("<string>")
	_ = xml.EscapeText(&b, []byte(s))
	b.WriteString("</string>")
	return b.String()
}

// macSetting reads a variable of the service that launchAgent described.
func (h *Host) macSetting(name string) string {
	data, err := os.ReadFile(h.plistPath())
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(data)) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "<key>"+name+"</key>"); ok {
			var value string
			if xml.Unmarshal([]byte(v), &value) != nil {
				return ""
			}
			return value
		}
	}
	return ""
}
