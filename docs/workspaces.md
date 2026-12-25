# hauth in a cloud workspace

Sign in to `gh`, `glab`, `claude`, `codex`, `opencode` and `agy` once, and stay signed in across the workspaces of a platform such as [Coder](coder.md). To run agents on a server of your own, see [server.md](server.md).

## The page

<p align="center">
  <img src="screenshots/overview.png" alt="Glanceable status list" width="58%" />
  <img src="screenshots/login-mobile.png" alt="Guided login flow on a phone" width="27%" />
</p>

A glanceable status list, and a guided login flow: open the sign-in link on any device, tap to copy the one-time code, paste back when the CLI asks. A collapsed terminal panel (with on-screen arrow and enter keys for phones) is there when a flow goes off script.

## The problem

Interactive CLIs (`gh`, `glab`, `claude`, `codex`, `opencode`, `agy`) authenticate via browser OAuth with loopback redirects and cache credentials in the user's home directory. In a cloud workspace (for example a Coder pod) this fails twice: the user's browser cannot reach the pod's loopback, and the credential cache dies with the home volume or is duplicated across workspaces.

hauth makes the browser-free flows the default, brokers the one-time URLs and codes through a loopback web UI (fronted by whatever the platform provides: a Coder app, an SSH tunnel, Tailscale), and keeps the resulting credentials in a per-user store so any workspace of that user starts authenticated.

hauth does not know Coder or any other platform. It sees env vars, files, and a store. If a CLI is already authenticated by something else (an env var, a mounted secret, a manual login), hauth reports "managed externally" and stays out of the way.

## How it works

```
+---------------------------------------- workspace pod -----------------------------------+
|  startup script ----(hauth agent)---> hauth agent                                          |
|                                        |  restore   at start                               |
|                                        |  watch     inotify on adapter paths               |
|                                        |  page      http://127.0.0.1:43117                 |
|                                        |  sessions  pty per login attempt                  |
|  claude / codex / opencode / agy / gh  <---- files restored by hauth                       |
+--------------------------------------------------------------------------------------------+
            |                                      ^
            | platform front door (owner only)     | store backend
            v                                      v
   user's browser / phone                 per-user file store
                                          (home volume, or shared storage
                                           to follow the user across workspaces)
```

Core concepts:

- **Adapter**: one per CLI. Declares credential file locations, env-var short-circuits, login methods, a status probe, and refresh semantics.
- **Bundle**: versioned tarball of the adapter's credential files plus a manifest with a hash per file and per login.
- **Store**: key-value of `{CLI -> bundle}` per user, with compare-and-swap on a revision.
- **Source**: where a CLI's current auth comes from (`env`, `file-external`, `store`, `none`). Drives what the UI shows and which actions are allowed.

## Quickstart

Inside a workspace, start the agent. It restores credentials from the store, watches for changes, and serves the page on loopback:

```sh
hauth agent
```

Open the page through your platform's front door:

- Coder: the `Agent Auth` app from one of the [Coder templates](../deploy), shared with the workspace owner only.
- SSH: `ssh -L 43117:127.0.0.1:43117 <workspace>` then browse to `http://127.0.0.1:43117`.
- Tailscale: `hauth agent --owner <your Tailscale login>`, then `tailscale serve --bg 43117`.

Or skip the UI entirely and log in from a terminal:

```sh
hauth login gh
hauth status
hauth logout gh
```

CLIs that are not present yet can be installed by hauth itself, with no package manager: `hauth install` installs every missing CLI natively (release binaries or the vendor's official install script, into `~/.local/bin`), `hauth agent --install all` does the same in the background at agent start, and the page shows an Install button for each CLI that is missing.

## Supported CLIs

| CLI | Default method | Env short-circuit | Sync policy |
|---|---|---|---|
| gh | device flow (`gh auth login --web`) | `GH_TOKEN`, `GITHUB_TOKEN` | stable |
| glab | device flow (`glab auth login --device`) | `GITLAB_TOKEN`, `GITLAB_ACCESS_TOKEN`, `OAUTH_TOKEN` | rotating |
| claude | paste code, fallback long-lived token | `CLAUDE_CODE_OAUTH_TOKEN`, `ANTHROPIC_API_KEY` | rotating |
| codex | device auth | `OPENAI_API_KEY` | rotating |
| opencode | provider paste flow | provider-specific | rotating |
| agy | paste code with remote hints | none documented | stable |

## Source detection

Every status probe resolves a source, in order: `env` (a CLI-honored env var is set), `file-external` (there is a login that hauth neither restored nor stored, or that is no longer in the store), `store` (every login here is as hauth left it), `none`. Examples on the page:

```
gh       managed externally (env GH_TOKEN)     valid     (log out disabled: env)
claude   managed externally (files)            expired   [log out] [log in]
codex    logged in (store, refreshed 2h ago)   valid     [log out] [re-login]
opencode not logged in                                   [log in]
agy      logged in (store)                     unknown   [check] [log out] [re-login]
```

Rules that follow from the source:

- `env`: hauth cannot unset another process's environment, so logout is disabled with the reason shown. Where the env var beats files (gh, glab, claude, codex), "log in anyway" is hidden too.
- `file-external`: files were not created by hauth. Logout warns; an explicit "adopt into store" action exists. hauth takes over nothing by itself until it signs in to that CLI, or you adopt its logins: from then on, it stores all the logins of that CLI on this machine, also those from a terminal.
- Re-login is logout plus the default login method as one action, so a CLI never ends up half logged out.

## Store

The store is a directory (`--store-path`, default `~/.local/share/hauth/store`) with per-user, per-CLI entries: bundle, manifest, and a revision under compare-and-swap. On a persistent home volume it survives workspace restarts; on storage mounted into all of a user's workspaces it follows the user across them. `--store none` disables it. The page speaks of your other machines when the store is outside of the home, or on another disk. Identity comes from `HAUTH_USER` and `HAUTH_INSTANCE` (defaults: `$USER` and `$USER@hostname`). Other backends (a secrets manager, Vault) can slot in behind the same store interface if the need shows up.

What workspaces that run at the same time do with a shared store:

- A login that a CLI renews in one reaches the others in about half a minute. So does a first sign-in on the page. Any of them can sign in and out, at the same time too.
- Each login goes its own way: the one to each server for gh and glab, to each provider for opencode. Two workspaces that renew different ones both get both.
- When two change the same login before they saw each other, an old login does not replace a newer one, and a sign-in that hauth ran, on the page or with `hauth login`, wins over what others renew of the login before it, from the moment it is stored. For gh and Antigravity, whose logins do not change by themselves, the last one to reach the store wins. What is left is a tie: the first one is stored, the other workspace keeps its own, and the page offers to store that one instead.
- Signing out on the page, or with `hauth logout`, signs out for all: no other workspace puts the login back in the store. Out of one server of several, it goes from all of them. After a full sign-out, each keeps the files it has until the next sign-in. What is stored but was not here stays in the store, and does not come here. If the store does not answer, this workspace is signed out at once, and the others as soon as the store is back.
- An empty store, a new one or one that got lost, gets the logins of the workspaces again, without those that someone signed out of.
- A sign-out with the CLI itself (`gh auth logout`) stays in its workspace, and so does a token that a CLI keeps in the keyring of the machine. `hauth store restore` brings back what was signed out this way.
- A login file that is empty, or JSON cut short, is filled again from the store. One of gh or glab that stops in the middle of a line is left alone, and not stored.
- Settings beside the login stay as they are in each workspace: the projects and theme of Claude, its MCP servers and plugins with their secrets, the settings of glab. Those that gh and glab have per server come with the next login to it.
- During a sign-in on the page, the files of that CLI are left alone. What another workspace renewed meanwhile is taken at the end.

Update all workspaces of a user together: hauth 0.2.0 stores whole files and may put an old login back, which a newer one then replaces again within half a minute. After a sign-out of everything, it may put the login back for good.

## Coder integration

Two complete, importable Kubernetes templates ship with each release, ready to upload in Coder's template creation UI:

- [deploy/coder-template-hauth](../deploy/coder-template-hauth) (`coder-template-hauth.zip`): workspace pod with persistent home and hauth as the auth companion. No purpose-built image needed: hauth is downloaded from the latest release at startup.
- [deploy/coder-template-hapi-hauth](../deploy/coder-template-hapi-hauth) (`coder-template-hapi-hauth.zip`): the same, plus a per-workspace [HAPI](https://hapi.run) hub and runner, using the `ghcr.io/aslafy-z/hauth-hapi` image.

To add hauth to an existing template instead, see [docs/coder.md](coder.md): a `coder_script` that starts `hauth agent` with `HAUTH_USER`/`HAUTH_INSTANCE` mapped from Coder workspace variables, and an owner-only `coder_app` for the page. The binary never reads `CODER_*` variables itself.

## HAPI workspace image

`ghcr.io/aslafy-z/hauth-hapi` is a ready-made Coder workspace image that bundles hauth, Node, and [HAPI](https://hapi.run), with a startup script that installs the selected CLIs via `hauth install`, starts `hauth agent` on `127.0.0.1:43117`, and starts the HAPI hub and runner. It is the default image of the [deploy/coder-template-hapi-hauth](../deploy/coder-template-hapi-hauth) template.
