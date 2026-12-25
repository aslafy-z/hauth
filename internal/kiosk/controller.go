package kiosk

import (
	"context"
	"time"

	"github.com/aslafy-z/hauth/internal/remote"
)

// Controller is the seam between the kiosk HTTP layer and the rest of hauth.
// The kiosk never touches adapters, sessions, or the store directly; the
// integrator provides an implementation of this interface.
type Controller interface {
	// Statuses returns the cached view of every harness. It must be cheap.
	Statuses(ctx context.Context) []HarnessView
	// Check runs an expensive probe for one harness on user demand. A
	// recent result may be served from cache unless force is set.
	Check(ctx context.Context, harness string, force bool) (HarnessView, error)
	// StartLogin starts a login session for harness with the given method, on
	// the given server for those that know several.
	// Starting a new session cancels any active one for that harness.
	StartLogin(ctx context.Context, harness, host, method string) (sessionID string, err error)
	SendInput(ctx context.Context, sessionID, text string) error
	CancelSession(ctx context.Context, sessionID string) error
	Logout(ctx context.Context, harness string) error
	// LogoutHost signs a CLI that knows several servers out of one of them.
	LogoutHost(ctx context.Context, harness, host string) error
	// Relogin performs logout followed by the default login method as one
	// operation, so the user never ends up half logged out.
	Relogin(ctx context.Context, harness string) (sessionID string, err error)
	// Adopt imports externally created credential files into the store.
	Adopt(ctx context.Context, harness string) error
	// Install installs the harness's CLI in a session so the UI can
	// stream progress like a login flow.
	Install(ctx context.Context, harness string) (sessionID string, err error)
	// Remotes returns the supervised remote control servers of this host.
	Remotes(ctx context.Context) RemotesView
	// Alerts tells where messages for the owner's phone go. SetAlerts tries
	// an address and keeps it; an empty one turns them off.
	Alerts() AlertsView
	SetAlerts(ctx context.Context, address string) error
	// Projects lists what a new agent could work on.
	// Without online, only what is known at once: folders and sites.
	Projects(ctx context.Context, online bool) ProjectsView
	// AddRemote creates a remote. An error may come with the id of the one that
	// is there already. When that takes long (building a
	// sandbox), sessionID names the session that shows its progress.
	AddRemote(ctx context.Context, req RemoteRequest) (id, sessionID string, err error)
	RestartRemote(ctx context.Context, id string) error
	// StopRemote stops a remote until StartRemote, also across reboots.
	StopRemote(ctx context.Context, id string) error
	StartRemote(ctx context.Context, id string) error
	RemoveRemote(ctx context.Context, id string, force bool) error
	// AllowRemote answers yes to Claude's one-time question about Remote
	// Control. It is there for when the answer hauth gives by itself failed.
	AllowRemote(ctx context.Context, id string) error
	// LogoutRemote signs the containers out of the remote's CLI, or of a site.
	// Those that share the login of this one lose it too.
	LogoutRemote(ctx context.Context, id string, to remote.SignIn) error
	// RemoteSession opens a session for a remote: "connect" is the
	// vendor's pairing or first-run confirmation, "login" the sign-in of its
	// CLI in a container, "site" the one to a GitHub or a GitLab, "shell" a
	// terminal inside it, "retry" runs a setup that failed again. Sessions of a remote carry its id where login
	// sessions carry the harness name.
	RemoteSession(ctx context.Context, id, kind string, to remote.SignIn) (sessionID string, err error)
	Attach(sessionID string) (AttachedSession, bool)
	// Subscribe returns a channel of status and session events plus a
	// cancel function. The channel is closed after cancel.
	Subscribe() (<-chan Event, func())
}

// HarnessView is the kiosk-facing state of one harness.
type HarnessView struct {
	Name      string    `json:"name"`
	Source    string    `json:"source"` // none | store | file-external | env
	Detail    string    `json:"detail"`
	Validity  string    `json:"validity"` // valid | invalid | unknown
	Account   string    `json:"account,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
	Refresh   string    `json:"refresh"` // none | stable | rotating

	// LoginEndsAt is when the provider ends this login, when known.
	LoginEndsAt time.Time `json:"login_ends_at,omitzero"`

	Methods []MethodView `json:"methods"`

	// DefaultHost is set for a CLI that signs in to several servers: it is
	// the vendor's own. Hosts are those it is signed in to.
	DefaultHost string     `json:"default_host,omitempty"`
	Hosts       []HostView `json:"hosts,omitempty"`

	SessionID     string `json:"session_id,omitempty"`
	SessionMethod string `json:"session_method,omitempty"` // a login method, "install" or "remote"
	SessionState  string `json:"session_state,omitempty"`
	SessionInput  string `json:"session_input,omitempty"`
	SessionSite   string `json:"session_site,omitempty"`
	// Accumulated artifacts of the active session, so clients that
	// connect (or reconnect) mid-login can rebuild the flow: live events
	// are not replayed.
	SessionURL    string `json:"session_url,omitempty"`
	SessionCode   string `json:"session_code,omitempty"`
	SessionPrompt string `json:"session_prompt,omitempty"`
	SessionError  string `json:"session_error,omitempty"` // why it failed

	// Installed reports whether the harness's CLI is on PATH; CanInstall
	// is set when hauth knows how to install it.
	Installed bool `json:"installed"`
	// Shared reports whether the store is one that other machines may use.
	Shared     bool `json:"shared"`
	CanInstall bool `json:"can_install"`

	CanLogout    bool   `json:"can_logout"`
	LogoutReason string `json:"logout_reason,omitempty"`
	CanLogin     bool   `json:"can_login"`
	LoginReason  string `json:"login_reason,omitempty"`
	CanAdopt     bool   `json:"can_adopt"`
	// CheckIsExpensive marks harnesses whose validity probe makes a
	// network call; the UI shows an explicit "check" button for them.
	CheckIsExpensive bool `json:"check_is_expensive"`
}

// RemotesView is the state of remote control on this host.
type RemotesView struct {
	// Unavailable says why this host cannot supervise remotes; the UI
	// then only shows the accounts, and this.
	Unavailable string          `json:"unavailable,omitempty"`
	Remotes     []remote.Remote `json:"remotes"`
	// OnePlace is set where agents can only run beside hauth, with all that
	// its user can see: there is no place to choose.
	OnePlace bool `json:"one_place,omitempty"`
	// Fence is set where the kernel can keep an agent to its project, and
	// containers cannot run.
	Fence bool `json:"fence,omitempty"`
	// NoContainer says why containers cannot be used, empty when they can.
	NoContainer string `json:"no_container,omitempty"`
	// NoMicroVM is the same for micro-VMs.
	NoMicroVM string `json:"no_microvm,omitempty"`
	// Unkept is the home directory when it goes with the container that hauth
	// runs in, for want of a volume.
	Unkept string `json:"unkept,omitempty"`
	// Host names this machine.
	Host string `json:"host,omitempty"`
	// Newer is the latest release of hauth, when it is newer than this one.
	Newer string `json:"newer,omitempty"`
	// Shared are the logins sandboxed agents have in common.
	Shared remote.SharedLogins `json:"shared"`
	// Alerts is set when messages go to the owner's phone.
	Alerts bool `json:"alerts,omitempty"`
	// Sessions are the current sessions of remotes, by remote id.
	Sessions map[string]SessionView `json:"sessions"`
}

// AlertsView is where messages for the owner's phone go.
type AlertsView struct {
	Address string `json:"address"`
}

// SessionView lets a page that connects late rebuild a session.
type SessionView struct {
	ID     string `json:"id"`
	Method string `json:"method"`
	Input  string `json:"input"`
	CLI    string `json:"cli,omitempty"`
	Site   string `json:"site,omitempty"`
	State  string `json:"state"`
	Title  string `json:"title,omitempty"` // the agent that a setup is for
	URL    string `json:"url,omitempty"`
	Code   string `json:"code,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	// Error is why a setup failed.
	Error string `json:"error,omitempty"`
}

// ProjectsView is what the project picker shows.
type ProjectsView struct {
	Folders []remote.Project `json:"folders"`
	// Online are those of the sites this host is signed in to.
	Online []remote.Project `json:"online"`
	Sites  []remote.Site    `json:"sites"`
	// Error says which sites did not answer.
	Error string `json:"error,omitempty"`
	// Clusters are the kubectl contexts an agent could run in.
	Clusters []string `json:"clusters,omitempty"`
}

// RemoteRequest asks for a new remote. TrustFolder records that the user
// was told a Claude project's own hooks and settings will run.
type RemoteRequest struct {
	// Change is set to change an agent that exists, not to start a new one.
	Change      bool   `json:"change"`
	Harness     string `json:"harness"`
	Dir         string `json:"dir"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Place       string `json:"place"`
	Access      string `json:"access"`
	TrustFolder bool   `json:"trust_folder"`
	// StartsAgents lets it start other agents.
	StartsAgents bool   `json:"starts_agents"`
	Context      string `json:"context"`   // kubernetes only
	Namespace    string `json:"namespace"` // kubernetes only
}

// HostView is one server a CLI is signed in to.
type HostView struct {
	Host     string `json:"host"`
	Account  string `json:"account,omitempty"`
	Validity string `json:"validity"`
	Author   string `json:"author,omitempty"` // who git makes commits as there
}

// MethodView describes one login method button.
type MethodView struct {
	ID    string `json:"id"`
	Title string `json:"title"`
	Input string `json:"input"` // none | code | token | free_text
}

// AttachedSession is a live pty session as seen by the WebSocket handler.
type AttachedSession interface {
	// Subscribe returns a byte stream that replays the session's ring
	// buffer first, then follows live output. cancel detaches.
	Subscribe() (<-chan []byte, func())
	Write(p []byte) (int, error)
	// SendLine writes text plus a newline, used by the form input path.
	SendLine(text string) error
	Resize(rows, cols uint16) error
	Done() <-chan struct{}
}

// Event is pushed to SSE clients. Type is one of: status_changed,
// remotes_changed, session_url, session_code, session_prompt,
// session_refused, session_state.
type Event struct {
	Type      string `json:"type"`
	Harness   string `json:"harness,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	URL       string `json:"url,omitempty"`
	Code      string `json:"code,omitempty"`
	Prompt    string `json:"prompt,omitempty"`
	State     string `json:"state,omitempty"`
}
