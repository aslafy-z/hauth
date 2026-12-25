<div align="center">

<a href="docs/server.md"><img src="docs/screenshots/demo.gif" alt="hauth: your coding agents on your own server, driven from your phone. On the phone, two projects are picked and their agents start; the server's terminal lists them." width="100%" /></a>

<p>
  <a href="https://github.com/aslafy-z/hauth/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/aslafy-z/hauth/actions/workflows/ci.yml/badge.svg" /></a>
  <a href="https://github.com/aslafy-z/hauth/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/aslafy-z/hauth?include_prereleases&color=e8b04b" /></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-Apache--2.0-blue" /></a>
</p>

<p>
  <a href="#get-started">Get started</a> ·
  <a href="docs/server.md">Guide</a> ·
  <a href="docs/threat-model.md">Security</a> ·
  <a href="https://github.com/aslafy-z/hauth/discussions">Discussions</a>
</p>

</div>

# hauth

hauth runs coding agents on a server you own. Pick a project on one page and an agent starts on it; you talk to it from the Claude or ChatGPT app, wherever you are.

Underneath are the **official** remote control servers of Claude Code, Codex and opencode. hauth starts them, keeps them up, isolates them and signs them in. The conversation stays between you and the vendor's app.

- **One binary, or one container.** No database, no web server, no account. With systemd, agents are user services that you can read. Anywhere else, hauth keeps them up itself.
- **Sandboxed by default on the page.** Each agent gets a rootless container that sees its project and nothing else of your server.
- **It stays up.** Agents start at boot and come back when they stop. The page says when one needs you, can [write to your phone](docs/server.md#day-to-day), and updates Claude in one tap.
- **Agents can start agents**, if you allow it: at most five, with no more rights than the one that asks.
- **Sign in from your phone.** No browser on the server, no port forwarding for a login.
- **Your projects are already there.** Folders of the server, your GitHub and GitLab repositories, self-hosted ones included, any `https://` repository, or a name for a new one.

## Get started

You need a claude.ai subscription for Claude Code, and a machine that stays on.

### On a server

Debian, Ubuntu, Fedora or Arch. As root, on a fresh one:

```sh
curl -fsSL https://raw.githubusercontent.com/aslafy-z/hauth/main/install.sh | sudo sh -s -- --as agent --podman
```

It creates the user `agent`, installs Podman for the sandboxes, and starts the page at boot. There is a [cloud-init file](deploy/cloud-init.yaml) for new servers, and an [install without root](docs/server.md#install) for a machine you already use.

The page only listens on the server itself. From your computer, with any login you have there:

```sh
ssh -L 43117:127.0.0.1:43117 you@server
```

Then open <http://localhost:43117>. For your phone, use [Tailscale, an access key on your home network, or your own https proxy](docs/server.md#open-the-page).

### In Docker

On a NAS or any machine at home, hauth and its agents in one container:

```sh
docker run -d --name hauth --hostname hauth --restart unless-stopped --stop-timeout 30 \
  -p 43117:43117 -v hauth:/home/agent ghcr.io/aslafy-z/hauth-server
docker exec hauth hauth link --at <address of this machine>
```

The second command prints the link that opens the page, on your phone too. The volume keeps your projects and sign-ins. On Linux 6.12 or later, agents can be kept to their project there too; before that, they all see the same home folder. There is a [Compose file](deploy/docker/compose.yaml), and [another way to run it](docs/server.md#in-one-container) on a machine with a public address.

### Start an agent

Tap "New agent", pick a project, sign in to Claude, then "Open in Claude".

<p align="center">
  <img src="docs/screenshots/start-agent.png" alt="The list of agents, the choice of projects, and the choice of what an agent sees and whether it asks first" width="100%" />
</p>

> [!WARNING]
> This project is highly vibe coded. Review it before trusting it with anything you care about.
>
> Whoever opens the page can run commands on the server, and on `127.0.0.1` it has no password: every account of the server can. Use a server where you are alone, and reach it through SSH, Tailscale with `--owner`, or an [access key](docs/server.md#open-the-page) on a network you trust.
>
> Early v0: commands and flags may change between minor versions.

## Where an agent runs

| | Sees | Good for |
|---|---|---|
| **Container** | its project and the internet | everyday work, without being asked at each step |
| **Micro-VM** (experimental) | the same, behind its own kernel | a stronger wall, on servers with KVM |
| **Fence** (experimental) | the same, kept there by the kernel alone | hauth in one container or without systemd, on Linux 6.12 or later |
| **Kubernetes** (experimental) | its own clone, in a pod | work that goes on when the server is off |
| **The server** | everything your user can | looking after the server itself |

Each agent also either asks you before sensitive actions, on your phone, or never asks. The sandboxes of a server share one Claude login, and those to GitHub and GitLab. What each place protects, and what it does not, is in the [threat model](docs/threat-model.md).

## How it works

```mermaid
flowchart LR
  you(["You"]) -->|"Claude or ChatGPT app"| vendor["Vendor's service"]
  you -->|"SSH, Tailscale or an access key"| page
  subgraph server["Your server"]
    page["hauth's page"] --> keeper["systemd, or hauth itself"]
    keeper --> shop["shop<br/>container"]
    keeper --> blog["blog<br/>container"]
    keeper --> infra["infra<br/>on the server"]
  end
  shop & blog & infra <--> vendor
```

Agents connect out to their vendor, so the server opens no port for them. hauth does not see your conversations.

Everything on the page is also a command:

```sh
hauth remote add claude https://github.com/you/shop --in container --access full
hauth remote list
hauth remote logs <id>
hauth remote update <id>       # the latest Claude, for this agent
hauth doctor                   # checks the server and says how to fix it
```

## Questions

<details>
<summary><b>Why not run <code>claude remote-control</code> in tmux?</b></summary>
<br />

That works, and hauth runs the same command. It adds what you would otherwise do by hand for each project: start it at boot, restart it, put it in a container, clone the repository, sign in without a browser, update Claude, and see which one is stuck, all from a phone.
</details>

<details>
<summary><b>Which agents can I use?</b></summary>
<br />

| | Claude Code | Codex (experimental) | opencode |
|---|---|---|---|
| Serves | one project per agent | the whole server | the whole server |
| From your phone | Claude app, claude.ai/code | ChatGPT app | its own web page |
| Sandboxes | yes | not yet | not yet |
</details>

<details>
<summary><b>Does it work with an API key?</b></summary>
<br />

Not for Claude: its Remote Control needs a claude.ai subscription.
</details>

<details>
<summary><b>How do I update or remove it?</b></summary>
<br />

Run the install command again, or pull the new image: settings and agents stay ([details](docs/server.md#update)). The page says when a newer version is out. To remove it, see [Uninstall](docs/server.md#uninstall).
</details>

## In a cloud workspace

hauth began as a way to sign in to `gh`, `glab`, `claude`, `codex`, `opencode` and `agy` once, and stay signed in across the workspaces of a platform such as Coder. It still does that, with ready-made Coder templates. Workspaces that run at the same time can share their sign-ins: what one renews reaches the others. See [docs/workspaces.md](docs/workspaces.md).

## Other ways to install

Binaries for Linux and macOS (amd64, arm64) are on the [releases page](https://github.com/aslafy-z/hauth/releases), with checksums. The install command above works [on a Mac](docs/server.md#on-a-mac) too. On a system without systemd or in a container of yours, run [`hauth agent`](docs/server.md#without-systemd).

```sh
go install github.com/aslafy-z/hauth/cmd/hauth@latest
docker run --rm ghcr.io/aslafy-z/hauth version
```

## Taking part

- **A question or an idea:** open a [discussion](https://github.com/aslafy-z/hauth/discussions).
- **A bug:** open an [issue](https://github.com/aslafy-z/hauth/issues/new/choose), with the output of `hauth doctor`.
- **Code:** [CONTRIBUTING.md](CONTRIBUTING.md) gets you to a running page in three commands. Adding another CLI is described in [docs/adapters.md](docs/adapters.md).
- **A security problem:** [SECURITY.md](SECURITY.md), never a public issue.

Tested it on a distribution, a provider or a phone not mentioned here? Saying so in a discussion helps a lot, whether it worked or not.

## License

[Apache-2.0](LICENSE)
