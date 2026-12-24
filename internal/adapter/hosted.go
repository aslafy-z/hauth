package adapter

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Hosted is implemented by adapters whose CLI signs in to the vendor's own
// site and to servers run by others, several at the same time.
type Hosted interface {
	Adapter

	// DefaultHost is the vendor's own site, which Methods signs in to.
	DefaultHost() string

	// Hosts lists the servers signed in to. It only reads files.
	Hosts() []string

	// MethodsFor is Methods for one server, as CleanHost returns it.
	MethodsFor(host string) ([]Method, error)

	// LogoutHost signs out of one server and leaves the others.
	LogoutHost(ctx context.Context, host string) error
}

// HostMerger is implemented by Hosted adapters that keep the logins to all
// servers in one file.
type HostMerger interface {
	// MergeHosts returns local with the logins of stored to every server but
	// host.
	MergeHosts(rel string, local, stored []byte, host string) []byte
}

// HostStatus is the state of the login to one server.
type HostStatus struct {
	Host    string
	Account string
	Valid   Validity
}

// Renewer is implemented by Hosted adapters whose CLI replaces tokens that
// work once. Such a CLI reads its file when a sign-in starts and writes it back
// at the end: a token renewed in between would be lost.
type Renewer interface {
	// RenewOthers gives the logins to other servers than host a fresh token.
	RenewOthers(ctx context.Context, host string)
}

// RenewOthers prepares a sign-in to host. After a few seconds it asks no other
// server, but the call that runs then ends first: it must not write the file
// during the sign-in.
func RenewOthers(ctx context.Context, a Adapter, host string) {
	r, ok := a.(Renewer)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	r.RenewOthers(ctx, host)
}

var hostName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

// CleanHost reduces what someone types or pastes, a name or the address of any
// page of the server, to its name, with its port when it is not the usual one.
func CleanHost(input string) (string, error) {
	s := strings.TrimSpace(input)
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("%q is not the address of a server", input)
	}
	if u.Scheme != "https" {
		return "", errors.New("only servers with an https:// address are supported: the sign-in would travel in clear otherwise")
	}
	if u.User != nil {
		return "", errors.New("leave the credentials out of the address")
	}
	name, port := strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")), u.Port()
	if !hostName.MatchString(name) || len(name) > 253 {
		return "", fmt.Errorf("%q is not the address of a server", input)
	}
	if port == "" || port == "443" {
		return name, nil
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("%q is not the address of a server", input)
	}
	return name + ":" + port, nil
}

// FindMethod returns the login method id of an adapter, or its first one. A
// host other than "" chooses the server, for adapters that know several.
func FindMethod(a Adapter, host, id string) (Method, error) {
	methods := a.Methods()
	if host != "" {
		h, ok := a.(Hosted)
		if !ok {
			return Method{}, fmt.Errorf("%s signs in to one place only", a.Name())
		}
		host, err := CleanHost(host)
		if err != nil {
			return Method{}, err
		}
		if methods, err = h.MethodsFor(host); err != nil {
			return Method{}, err
		}
	}
	if len(methods) == 0 {
		return Method{}, fmt.Errorf("%s has no login method", a.Name())
	}
	for i := range methods {
		methods[i].CLI = a.Name()
	}
	if id == "" {
		return methods[0], nil
	}
	known := make([]string, 0, len(methods))
	for _, m := range methods {
		if m.ID == id {
			return m, nil
		}
		known = append(known, m.ID)
	}
	return Method{}, fmt.Errorf("%s has no login method %q (available: %s)", a.Name(), id, strings.Join(known, ", "))
}
