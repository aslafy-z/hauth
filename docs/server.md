# A server for your agents

Put hauth on a server you own, and drive Claude Code, Codex or opencode on it from your phone or any browser, through the vendors' own apps. hauth starts their official remote control servers, keeps them running, isolates them if you want, and gives you one page to sign in and manage them.

There is no database and nothing else to deploy: one binary, and systemd user services that you can read with `systemctl --user cat 'hauth-*'`. [Without systemd](#without-systemd), as in a container, hauth runs the agents itself.

## Install

On a fresh Debian, Ubuntu, Fedora or Arch server, as root:

```sh
curl -fsSL https://raw.githubusercontent.com/aslafy-z/hauth/main/install.sh | sudo sh -s -- --as agent --podman --owner you@example.com
```

This installs the binary, creates the user `agent`, installs Podman for sandboxes, and starts the page at boot. `--owner` is your Tailscale login; leave it out if you do not use Tailscale. The same command runs unattended: [deploy/cloud-init.yaml](../deploy/cloud-init.yaml) is ready to paste as user data.

On a machine you already use, without root:

```sh
curl -fsSL https://raw.githubusercontent.com/aslafy-z/hauth/main/install.sh | sh
~/.local/bin/hauth setup   # starts the page now and at every boot
```

Plan for 4 GB of memory, swap included, and 10 GB of free disk. That is for the agents: hauth itself takes about 20 MB.

hauth runs as that user. From your own login, its commands start with `sudo -iu agent`: `sudo -iu agent hauth doctor` checks the host and says how to fix what is wrong.

### In one container

From 0.3.0, one image holds hauth and the usual tools (git, a compiler, Python), and installs Claude Code at its first start.

At home, on a NAS or a server that the internet does not reach:

```sh
docker run -d --name hauth --hostname hauth --restart unless-stopped --stop-timeout 30 \
  -p 43117:43117 -v hauth:/home/agent ghcr.io/aslafy-z/hauth-server
docker exec hauth hauth link --at <address of this machine>   # opens the page
```

With Compose or Portainer, use [deploy/docker/compose.yaml](../deploy/docker/compose.yaml).

On a server with a public address, keep the page off it: Docker publishes ports past most firewalls, and the page is plain http. Then come through SSH, or a [proxy of yours](#open-the-page).

```sh
docker run -d --name hauth --hostname hauth --restart unless-stopped --stop-timeout 30 \
  -p 127.0.0.1:43117:43117 -v hauth:/home/agent ghcr.io/aslafy-z/hauth-server
docker exec hauth hauth link   # through ssh -L 43117:127.0.0.1:43117 you@server
```

- The volume holds everything: projects, logins, agents and the access key. Without one, they are lost with the container, and the page says so. A folder of the machine works too: `-v /srv/hauth:/home/agent`.
- To work on projects that the machine has already, mount their folder too: `-v /srv/projects:/home/agent/projects`.
- hauth and its agents are user 1000. Where the folders you mount belong to another, as on a NAS, run them as that one: `--user 1026:100`, the numbers that `ls -ln` shows for the folder (from 0.3.1). A folder that Docker created belongs to root: `sudo chown 1000:1000` it. The page says "read-only" of a project that agents could not change.
- To change the user of a volume that has been used: `docker run --rm --user root -v hauth:/home/agent ghcr.io/aslafy-z/hauth-server chown -R 1026:100 /home/agent`.
- With Podman, the same commands work. Without root, add `--userns=keep-id:uid=1000,gid=1000` to mount folders of yours, which stay yours; a volume used before without it needs `:U` at the end of its mount, once: `-v hauth:/home/agent:U`. With SELinux, as on Fedora, end their mount with `:Z`. To start hauth at boot, use `--restart always`, then `systemctl --user enable podman-restart.service` and `sudo loginctl enable-linger $USER`.
- `--hostname` is the name that the page and the Claude app show for this machine.
- For Codex too, add `-e HAUTH_INSTALL=claude,codex`.
- opencode listens on `127.0.0.1:4096` inside the container. To reach it, run the container with `--network host` in place of `-p`, then give that port an address.
- For more tools, name their Debian packages: `-e HAUTH_PACKAGES=nodejs,npm` (from 0.3.1). hauth installs them each time the container is made, and all agents have them, those that see only their project too. What an agent installs with `sudo apt` lasts until the container is made again. For anything else, build your own image from this one.

### Without systemd

In any other container, a cloud workspace or on a system that has no systemd, there is nothing to set up: `hauth agent` serves the page and keeps the agents running itself.

```sh
HAUTH_STORE=none hauth agent
```

- Agents start with it, come back when they end, and stop with it. What you stopped stays stopped.
- Closing its terminal stops it and its agents. To leave it running, have the machine start it, or use `nohup hauth agent &`.
- The records are in `~/.config/systemd/user`, as on a server: keep the home directory on a volume.
- An agent sees all that hauth's user can, or only its project. The second takes Linux 6.12 or later (`uname -r`, that of the machine for a container): the kernel itself keeps the agent to its folder. `hauth doctor` says whether it works, and why not.
- Where it does not, the container is the only wall: put in it only what its agents may reach.
- `hauth remote` works from any shell of the same user, `docker exec` included.
- When hauth is the first process of a container, it also does what an init has to. Agents get 25 seconds to close their sessions: `docker stop --time 30` leaves them that.

#### On a Mac

```sh
curl -fsSL https://raw.githubusercontent.com/aslafy-z/hauth/main/install.sh | sh
~/.local/bin/hauth setup
```

hauth and its agents then start when you log in, and the page is on <http://localhost:43117>. `hauth setup` takes the same options as on a server, except `--as`. Two limits:

- Agents see all that you can: there are no sandboxes on macOS.
- They stop while the Mac sleeps. `caffeinate -s` in a terminal keeps it awake on mains power.

To stop it until your next login: `launchctl bootout gui/$(id -u)/io.github.aslafy-z.hauth`. Its log is `~/Library/Logs/hauth.log`. Without `hauth setup`, `HAUTH_STORE=none ~/.local/bin/hauth agent` runs it in a terminal, as above.

## Open the page

It only listens on `127.0.0.1:43117`, and has no password there: every account and program of the server can open it and run commands as `agent`. Use a server where you are the only one.

- **SSH**: `ssh -L 43117:127.0.0.1:43117 you@server` with any login of the server, then <http://localhost:43117>.
- **Tailscale**: `tailscale serve --bg 43117` on the server, then `https://<server>.<tailnet>.ts.net`. Only the login given as `--owner` gets in; without an owner, hauth refuses these requests (`sudo -iu agent hauth setup --owner you@example.com` sets it later). Give the server a [tag](https://tailscale.com/kb/1068/tags), or its agents could open the hauth page of your other servers as you ([why](threat-model.md#who-can-reach-the-page)).
- **Your home network**: `sudo -iu agent hauth setup --listen 0.0.0.0:43117`, or `HAUTH_LISTEN=0.0.0.0:43117 hauth agent` [without systemd](#without-systemd). The page then asks for an access key.
- **A domain of yours, over https**: `sudo -iu agent hauth link --new --at https://hauth.example.com` makes a key and prints the link, then point your reverse proxy at `127.0.0.1:43117`. If hauth was set up with an owner, first run `sudo -iu agent hauth setup --owner none`. With Caddy, `reverse_proxy 127.0.0.1:43117` is all it takes. Any other has to pass the `Host` header and WebSockets on. With nginx:

  ```nginx
  location / {
    proxy_pass http://127.0.0.1:43117;
    proxy_http_version 1.1;
    proxy_set_header Host $http_host;
    proxy_set_header X-Forwarded-For $remote_addr;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection "upgrade";
  }
  ```

`hauth link` prints the link that carries the key: open it once in each browser, it stays in for a year. On a phone, "Add to Home Screen" in the browser's menu gives hauth its own icon, and over https the whole screen; it may ask for the key once more. In a container, put the address of the machine instead of `localhost`. `hauth link --new` makes another key: the old link stops working, and pages and terminals it opened close within half a minute.

Once there is a key, the page asks for it wherever it listens, `127.0.0.1` included. `hauth setup --owner` has it check your Tailscale login instead.

Whoever opens the page can run commands on the server. Never put a page without a key behind a public proxy, and never open its port to the internet: it is plain http, so the key could be read on the way. On a home network that is your choice to make.

## Start an agent

<img src="screenshots/start-agent.png" alt="Choosing a project, then where the agent runs and what it may do" width="600" />

Tap "New agent" and pick one or more projects: a folder of the server, one of your GitHub or GitLab repositories (see [below](#github-gitlab-and-your-own-servers)), any `https://` repository, or a new name, which creates the folder. A folder that holds several projects works too: type `~/projects`, for example, and one agent sees them all. Those projects can then have no sandboxed agent of their own. All of them start with the same settings, those of your last agent unless you tap "Change". To change an agent later, open it and tap "Change its settings". From a terminal:

```sh
hauth remote add claude https://github.com/you/shop --in container --access full
hauth remote list
```

The first start in a sandbox builds its image, which takes a few minutes. Then sign in from the page, and tap "Open in Claude" on the agent, or find it in the Claude app, under Code. Starting an agent also allows Claude's Remote Control, which is how your phone reaches it. Claude needs a claude.ai subscription for this; API keys do not work.

| | Claude Code | Codex | opencode |
|---|---|---|---|
| Serves | one project per agent | the whole host | the whole host |
| Phone side | Claude app, claude.ai/code | ChatGPT app, by pairing code | its own web page, at the address you give with `--url` |
| Sandboxes | yes | not yet | not yet |

### Where it runs

| Place | On the page | What it can reach | Needs |
|---|---|---|---|
| `host` | The whole server, or no choice where it is the only place | everything your user can | nothing |
| `container` | Only its project | its project folder and the internet | rootless Podman |
| `fence` (experimental) | Only its project | the same, and what listens on the machine; no `sudo` | hauth [in a container](#in-one-container) or without systemd, Linux 6.12, and the page's access key |
| `microvm` (experimental) | Only its project, better protected (shown once available) | the same, behind its own kernel | Podman, `krun` (packaged by Fedora and Arch) and `/dev/kvm`, which many cloud servers do not have |
| `kubernetes` (experimental) | Only its project, in a Kubernetes cluster | its own clone in a pod of your cluster, without credentials for the cluster's API | `kubectl` on this host |

All sandboxes of a server share one home directory, so you sign in once for all of them. The page and `hauth doctor` say so five days before that login ends. It is separate from your own: a sandboxed agent sees neither your SSH keys nor the logins of the host. Each cluster agent has its own home and login.

### What it may do

- `ask`: Claude asks on your phone before each sensitive action.
- `full`: it never asks. In a sandbox this risks the project, the sandboxes' shared logins and whatever those give access to. On the host it risks everything your user can touch.

### GitHub, GitLab and your own servers

There are two places to sign in, each on the page:

- **The server**, to list your repositories and clone them, private ones included: "New agent" offers it under your folders.
- **Your sandboxed agents**, so that they can push: "Accounts for your agents".

GitHub and GitLab take one tap and a code. For GitLab Self-Managed or GitHub Enterprise, tap "Add a site" and give its address. You can be signed in to several at once. A GitLab older than 17.9, or whose administrator removed `glab` from its applications, does not offer the sign-in with a code: use an access token, which the page helps you create. A token can also have fewer rights than you, which is the way to limit what agents may do. From a terminal:

```sh
hauth login glab
hauth login glab --host gitlab.example.com
hauth login gh --host github.example.com --method token
hauth logout glab --host gitlab.example.com
```

To sign your sandboxed agents out, tap the account under "Accounts for your agents", then "Sign out". This takes it from all of them, and those that use this Claude account stop until you sign in again. From a terminal, with the name of any of them:

```sh
hauth remote logout shop                                  # Claude
hauth remote logout shop --with gh
hauth remote logout shop --with glab --host gitlab.example.com
```

Commits carry the name of these accounts: in a repository of a site, that of your account there, with the address that the site gives for commits; anywhere else, that of the first account. While a site has not told the name yet, git refuses to commit in its repositories. A name of your own always comes first: `git config --global user.name` and `user.email`, on the server, or in the terminal of an agent that sees only its project. The page of the account and `hauth doctor` say who commits. hauth writes nothing in your git settings: it gives its own to agents and to the terminals of the page, through `GIT_CONFIG_SYSTEM`. This takes git 2.32. Before 2.36, which cannot choose by site, one account signs everywhere, and with several there is no name.

Only `https://` addresses work, and only servers at the root of their address, not under a path such as `example.com/gitlab`. A server whose certificate comes from an authority of your own is accepted once this host trusts that authority (`update-ca-certificates` or your distribution's equivalent). Containers get it from the host when they are created: for an agent that exists already, change one of its settings to have its container made again. In a cluster, it has to be in the image.

### Agents that start others

An agent in a container can be allowed to start others: tick "Can start other agents", or add it with `--can-start-agents`. Then ask it, for example, "start an agent on shop to update its dependencies, and one on blog to fix its feed".

<img src="screenshots/start-others.png" alt="What an agent sees, whether it asks first, and the box that lets it start other agents" width="280" />

- It picks among the projects the page offers you, a repository of github.com, gitlab.com or a site this server is signed in to, or a new folder in `~/projects`. A project that already has an agent is refused. Large files (Git LFS) are left out of what is downloaded this way: the agent can fetch them itself.
- What it starts runs in a container too, asks you first if it does, and cannot start others. It has five at most.
- Each one shows on the page as "started by" it, and in the Claude app. It can follow and stop those it started, not yours.
- Claude gives a first task to an agent that never asks only after you have accepted its warning once: open the terminal of a sandboxed agent and run `claude --dangerously-skip-permissions`. Until then, an agent started this way asks you before sensitive actions while it works on that task.

### In a cluster

```sh
hauth remote add claude https://github.com/you/shop --in kubernetes --context my-cluster --namespace agents --access full
```

The page offers this too when `kubectl` on the host knows a cluster and the project is a repository. The context is always explicit; hauth never uses the current one. The pod runs the image released with hauth; `--image`, or `HAUTH_SANDBOX_IMAGE` in the environment, names another, built from `hauth remote containerfile` with the hauth binary next to it. The agent is a StatefulSet with one volume and keeps running when this host is off. `--runtime-class` selects gVisor or Kata where the cluster has them. Removing the agent deletes its volume, with the clone and any work not pushed.

## Day to day

```sh
hauth remote list              # state and last output
hauth remote logs <id>         # or its name, when no other has the same
hauth remote shell <id>        # a terminal in the sandbox
hauth remote stop <id>         # until `hauth remote start <id>`, also across reboots
hauth remote restart <id>
hauth remote update <id>       # the latest Claude, then a restart if there was a newer one
hauth remote remove <id>       # the project folder stays; --force if its container or cluster is gone
```

A terminal is on the page too: open an agent, then "Open a terminal". On a phone it takes the whole screen (from 0.3.1), with the keys that its keyboard lacks, "copy" for what is on the screen and "paste". It goes on when you leave it, until "End this terminal", two hours where nothing happens, or a restart of hauth.

A Claude whose server ends is started again after 90 seconds, Codex and opencode after 15, and any of them right after a sign-in. One that loses its connection to Claude shows as "Reconnecting…", and comes back by itself. What an agent installs in its container with `apt` stays until you add the agent again; the home directory and the project always stay.

An agent keeps the version of Claude it started with. "Update Claude" on the page of an agent, or `hauth remote update <id>`, installs the latest one, then restarts this agent if it ran an older one or could not run: do it when it has nothing to do. All agents that see only their project share one Claude, and those that see the whole server another; the others get it at their next start, and their page says so. In a cluster, run `claude update` in a terminal of the agent, then restart it.

A Claude that a power cut or a full disk has damaged is installed again by itself in a sandbox, and when the [one container](#in-one-container) starts. Elsewhere, the page of the agent offers to do it.

To hear from them on your phone, tap "Alerts on your phone" at the bottom of the page, which proposes a topic to subscribe to, or run `hauth alerts https://ntfy.sh/<a name nobody can guess>` and subscribe to the same topic in the [ntfy](https://ntfy.sh) app. hauth writes when an agent has waited two minutes for a sign-in, has failed for five, when a setup longer than a minute ends, and five days before the shared Claude sign-in ends. It says each thing once for as long as it lasts, and again if hauth restarts meanwhile. A message holds the agent's name, never its work. Any address that takes a POST will do, such as your own ntfy server; `hauth alerts --off` stops it.

To change what an agent may do or see, tap "Change its settings" on its page, or run `hauth remote add` again for the same project with the new options. An agent in a cluster is only changed with the command.

## Update

At the bottom, the page says when a newer hauth is out, with a link to what it brings. Your settings, projects, sign-ins and agents stay. Open pages turn to the new version by themselves (from 0.3.1), and leave a form that you were filling until you close it.

- **On a server:** run the install commands again. An `--owner` or a `--listen` given again wins over what you changed since, so leave them out. Agents go on working meanwhile.
- **On a Mac:** run the install command again, then `~/.local/bin/hauth setup`. Agents stop and start again.
- **Without systemd:** run the install command again, then stop `hauth agent` and start it again. Agents stop and start with it.
- **In one container:** `docker pull ghcr.io/aslafy-z/hauth-server`, `docker stop hauth`, `docker rm hauth`, then the same `docker run`. With Compose: `docker compose pull && docker compose up -d`. Agents stop and start again.

To know this, a released hauth asks github.com once a day which version is the latest, and sends nothing about you or your server. To turn it off: `sudo -iu agent hauth setup --check-updates=false` on a server (on a Mac, without `sudo -iu agent`), which later updates keep, or `HAUTH_CHECK_UPDATES=false` in the environment of the container or of `hauth agent`. Claude has its own updates, [per agent](#day-to-day).

## Back up

[In one container](#in-one-container), the volume has everything, your logins included. To copy it to a file:

```sh
docker stop hauth
docker run --rm --user root -v hauth:/home/agent ghcr.io/aslafy-z/hauth-server tar -C /home/agent -czf - . > hauth.tgz
docker start hauth
```

To restore it, on another machine too, fill a new volume, then start hauth with the usual `docker run`:

```sh
docker run --rm -i --user root -v hauth:/home/agent ghcr.io/aslafy-z/hauth-server tar -C /home/agent -xzf - < hauth.tgz
```

Do not run hauth on both copies: a login renewed by one ends for the other.

## Uninstall

Remove the agents with `hauth remote remove <id>`, then as the same user:

```sh
systemctl --user disable --now hauth
rm ~/.config/systemd/user/hauth.service
rm -rf ~/.local/share/hauth ~/.local/state/hauth ~/.config/git/hauth
```

`~/.local/share/hauth/sandbox` holds the sandboxes' logins. The image goes with `podman image rm --force $(podman images --quiet localhost/hauth-sandbox)`, and the program with `sudo rm /usr/local/bin/hauth`, or `rm ~/.local/bin/hauth` if you installed without root.

On a Mac, the first two lines are `launchctl bootout gui/$(id -u)/io.github.aslafy-z.hauth` and `rm ~/Library/LaunchAgents/io.github.aslafy-z.hauth.plist`.

[In one container](#in-one-container), `docker rm -f hauth` is enough. `docker volume rm hauth` then deletes the rest, **your projects included**.

To keep the agents and only sign them out, see [their accounts](#github-gitlab-and-your-own-servers).
