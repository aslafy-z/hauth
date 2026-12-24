# Threat model

What hauth protects, what it deliberately does not, and where the trust boundaries sit.

## Assets

- Provider credentials on disk (OAuth token caches, `hosts.yml`, `auth.json` files).
- Credential bundles in the store backend.
- One-time login URLs and device codes in transit through the kiosk.

## Trust boundaries

### Who can reach the kiosk

The kiosk binds `127.0.0.1` unless told otherwise. There, it has no authentication of its own. The front door (Coder `coder_app` with `share = "owner"`, an SSH tunnel, Tailscale serve) is the authentication layer, and the deployment docs say so explicitly.

With `--owner`, requests that come through `tailscale serve` must carry that login. Tailscale sets the header itself and replaces any sent by the client. It is only believed under a `.ts.net` name or an allowed host, since a page that reaches the port by another way could send any header. Tagged devices and Funnel visitors have none and are refused. Requests from the host's own Tailscale address are refused too, because Tailscale gives them the login of the host's owner and a sandbox on the host can reach that address. These checks have unit tests but were not exercised against a real Tailscale network.

Tailscale names the owner of the device a request leaves from, not the program. On a server that joined the tailnet as you, a sandboxed agent can therefore open the hauth page of your *other* servers as you. Give servers that run agents a [tag](https://tailscale.com/kb/1068/tags): a tagged device has no user, and visitors are still recognized. `hauth doctor` warns about untagged servers.

Consequences:

- Any process that can reach loopback can drive the kiosk, whatever user it runs as, and so run commands as the user hauth runs as. In a workspace pod this adds nothing: there is one user, whose files the process already has. **On a server it does**: another account, or a web service that was broken into, gets a shell as that user. Install hauth on a server where nobody else has an account and that runs nothing you would not trust with your agents' accounts. `hauth link --new` narrows this: the page then asks for an access key there too.
- Browser requests are held to a same-origin policy: an `Origin` header must match the request's `Host`, port included, or be listed in `HAUTH_ALLOWED_ORIGINS` for fronts that serve the page from a different host. Other ports of localhost are refused because a tunnel may show there what an agent serves. The page cannot be framed by other sites, and every request that changes something must say it is JSON, which other sites and tools that follow an address from a repository (git-lfs) cannot.
- DNS rebinding pairs a matching Origin and Host. `hauth setup` closes it: with an owner, only loopback, `.ts.net` and allowed hosts are served; without one, only loopback and allowed hosts are served (`HAUTH_LOCAL_ONLY`), and loopback does not count for what a proxy forwards, since a client can write any Host. `hauth agent` started without either, as in a Coder workspace, accepts any Host for logins, but starting an agent, listing projects or typing into an agent's terminal still takes a loopback or allowed one.

Listening on any other address takes an access key: 130 random bits in `~/.local/share/hauth/page.key`, `0600`. On `127.0.0.1`, the page asks for the key as soon as that file exists, which is how to put it behind a proxy with https. The link that carries it has it after a `#`, which browsers do not send, so it is in no proxy's log. `hauth agent` logs the link when it makes the key, `hauth setup` and `hauth link` print it each time. A browser trades it for a cookie that lasts a year, and `hauth link --new` ends them all: at once for new requests, within 25 seconds for a page or terminal that is open.

- Every request needs the cookie, those of the host itself included, except the health check and the page that asks for the key. Neither a loopback `Host` nor the headers of a proxy stand for it, and a site that rebinds its name to the kiosk's address has no cookie.
- Without https, whoever can watch the network sees the cookie and can use it.
- Cookies do not stop at a port: a page that an agent serves on another port of the same name receives it, if you open that page in the same browser. Open what agents serve under another name, or in a private window.

### Store contents

Bundles are plaintext files, `0600` inside `0700` directories, owned by the workspace user. Protection is filesystem permissions plus whatever encryption-at-rest the volume provides. When the store path is on storage shared between a user's workspaces, mounting that storage is the access boundary: mount it per user, never per team. hauth does not add its own encryption layer in v1; an encrypting backend is the planned path for stronger guarantees.

## Logs and redaction

- Session output passes through a redaction filter before it reaches the ring buffer, the SSE event stream, or any log line. Known token shapes are masked: GitHub (`ghp_`, `gho_`, `github_pat_`), GitLab (`glpat-`), `sk-` keys, signed web tokens and bearer headers. A secret with no such shape is not recognized, whatever the name of its field.
- The redaction guarantee covers what hauth writes. It cannot cover what a CLI writes to its own log files.
- One-time URLs and device codes are deliberately not redacted: displaying them is the product. They are short-lived and bound to the provider-side flow.

## Malicious or compromised harness CLI

hauth runs the CLIs as the workspace user, exactly as the user would in a shell. A malicious CLI update can already read every file the user can; hauth grants it no additional privilege. When hauth installs a CLI, it downloads it from its vendor over https and does not check it further. The pty sessions add no capability the user's own terminal lacks.

## Agents and their sandboxes

An agent is assumed hostile as soon as it reads something hostile: a prompt injection in an issue or a dependency is enough. What it can then do depends on where it runs.

**On the host**: everything the user can, including reading every credential and starting other agents. `ask` relies on the vendor's prompts and on the person reading them.

**Without systemd**, as in a container or a cloud workspace, an agent on the host has what holds hauth for only wall: it reaches the other agents, their logins and hauth itself. Give the container only what its agents may reach, and never the socket of the Docker daemon, which is root on the machine.

**In a fence** (Landlock, Linux 6.12 or later, only without systemd; experimental): the agent runs beside hauth as the same user, and the kernel refuses it, and all that it starts, every file but its project folder, the sandboxes' shared home, a temporary folder of its own, and the system's programs and settings, read-only. It cannot send signals to other programs, look into them or become root, `sudo` included, and gets none of hauth's environment variables. All that it started ends with it. What is said below of the project folder, the shared home, the network and the claude.ai connectors holds here too. It is a thinner wall than a container:

- It shares the machine's loopback: it reaches what listens there. hauth's page asks for its access key, which the agent cannot read, and no agent runs in a fence while the page has none. `hauth agent` takes commands on a socket of the same user, for which it wants a key from a file beside it.
- Before Linux 7.1, it can connect to other sockets of the same user when it knows their path. hauth refuses a fence beside Codex, which sees all projects, or a Docker, Podman or containerd socket that its user can write to. It does not know about others that you add.
- It can see that a file exists, change its permissions and dates, and read the command lines of other programs. It can also slow them down.

**In a container** (rootless Podman, never Docker, whose daemon is root on the host): it runs in its own user namespace and sees three things of the host: its project folder, the sandboxes' shared home, and the hauth binary, read-only. The host's loopback, and so the kiosk, is out of reach, unless `containers.conf` gives containers the host's network. A page that listens on other addresses is within reach, behind its key.

- The project folder is writable. Whatever a person later runs from it on the host (`npm install`, git hooks, an editor's tasks) runs with their rights. hauth itself never runs git in a folder that a sandbox holds: it clones next to it and moves the result into place.
- The shared home means shared logins: one compromised sandbox can use, or replace, the Claude, GitHub and GitLab logins of all of them, and plant files that the others run. Sign the sandboxes in to GitHub and GitLab with an account or token limited to what they need. The CLIs that sign in come from that home too: hauth only shows their links when they lead to the site being signed in to, but the one-time code next to it is the CLI's word. Refuse a sign-in page that asks for more than you expect.
- The network is open: the agent can send out what it can read, and reach the machines the server can reach. Filter on the server's network if that matters.
- A kernel flaw ends the isolation. SELinux confinement is off for these containers, since the project keeps its own label.
- A sandboxed agent's folder may not contain another agent's folder or be inside one: the outer agent could swap the inner folder for a link to any place of the host.

- The Claude login comes with the connectors of the claude.ai account (mail, calendar, files): an agent can use those too. Disconnect the ones it should not reach, or sign the sandboxes in with another account.
- With "Can start other agents", off by default, it can open an agent on any of your projects, on the server or on the sites it is signed in to. hauth checks each request on the host: the right belongs to the socket that only this container has, what it starts gets no more rights than it has at that moment, cannot start others, and five at most exist at a time. Folders that the server itself uses, such as a repository of dotfiles that your home links to, are left out: writing there would run on the host. Since sandboxes share a home, count on it, and on every other sandbox while it exists, reaching what those agents see.

**In a micro-VM**: the same, with its own kernel between the agent and the host's. Experimental.

**In a cluster**: a non-root pod without a service account token, with its own volume and login. Network access is what the namespace's policies allow; hauth adds none. Its image runs `sudo`, so clusters that forbid privilege escalation need another one.

Agents' output is stripped of terminal control sequences before hauth prints it, except in the terminals you open yourself (`hauth remote shell`, `connect`, `login`).

Starting an agent is what accepts a project's own hooks and settings and allows Claude's Remote Control for its login; the page and the command say so first. Signing in, and Claude's consent to skip permissions, are always left to the person.

## Externally managed credentials

Credentials that arrive via env vars (`GH_TOKEN` from platform external auth, mounted secrets) are detected and reported, never stored, synced, or revoked by hauth. This is a deliberate do-no-harm rule: the tool refuses to manage material it did not create.

## Non-goals

- Protecting against a hostile workspace platform (the platform terminates TLS and owns the pod).
- Multi-user isolation inside one workspace or server: one hauth serves one person.
- Secrecy of bundle metadata (file names, sizes, timestamps) from cluster operators.
