# Coder integration

hauth never reads `CODER_*` variables. The template maps Coder identity onto hauth's own env vars; the binary stays platform-agnostic.

## Variable mapping

| hauth | from Coder | purpose |
|---|---|---|
| `HAUTH_USER` | `data.coder_workspace_owner.me.name` | store identity: which per-user store entry to use |
| `HAUTH_INSTANCE` | `data.coder_workspace.me.name` | the name of this workspace in the store: who stored a login last |
| `HAUTH_ALLOWED_ORIGINS` | the host of the app, to use agents | sign-ins work without it. Starting agents and listing projects through a proxy needs the host it serves, because these run commands. Also needed when a front serves the page from a different host than its API |

## Template snippet

Two complete, importable Kubernetes templates ship on every release for direct upload in Coder's template creation UI: [deploy/coder-template-hauth](../deploy/coder-template-hauth/) (`coder-template-hauth.zip`, hauth only) and [deploy/coder-template-hapi-hauth](../deploy/coder-template-hapi-hauth/) (`coder-template-hapi-hauth.zip`, hauth plus a HAPI hub and runner). The resources below are for adding hauth to an existing template instead.

The two `coder_script` and the `coder_app` in [deploy/coder-template-hauth/main.tf](../deploy/coder-template-hauth/main.tf) are the resources to lift into an existing template:

- `coder_script "hauth"` installs or updates hauth at workspace start, unless the image has it, and runs `hauth agent` with the mapping above. `HAUTH_INSTALL` lists the CLIs that the agent installs when they are missing.
- `coder_script "hauth_stop"` ends it when the workspace stops. hauth then stops its agents, stores the last sign-ins and gives its leases back. Give the pod a `termination_grace_period_seconds` above the timeout of this script.
- `coder_app` exposes the page as an "Agent Auth" app at `http://localhost:43117` with `share = "owner"`. The page has no auth of its own; owner-only sharing is the access control.
- An optional `coder_external_auth` example exports `GH_TOKEN`. hauth detects it as an env-managed credential, reports "managed externally" on the gh row, and touches nothing. This is the intended behavior, not a limitation.

Wire `agent_id` to your `coder_agent` resource. The image needs `bash`, `curl` and `tar`, or hauth itself (the `ghcr.io/aslafy-z/hauth-hapi` image ships it at `/usr/local/bin/hauth`).

## Agents in a workspace

Agents run in a workspace too, started and kept up by `hauth agent` ([details](server.md#without-systemd)). The page only offers them at a host listed in `HAUTH_ALLOWED_ORIGINS`, since whoever opens it can run commands there: share the app with the workspace's owner only. The `coder-template-hauth` template lists the host of its app. In your own, for an app whose slug is `auth`:

```sh
# https://{{port}}--main--shop--you.coder.example.com, set by Coder
if [ -n "${VSCODE_PROXY_URI:-}" ]; then
  front="${VSCODE_PROXY_URI#*://*--}"
  export HAUTH_ALLOWED_ORIGINS="auth--${front},auth--${front#*--}"
fi
```

Coder leaves the agent's name out of the address when the workspace has only one, hence the two forms.

## Store wiring

The store is a directory. Keep the default (`~/.local/share/hauth/store`) on a persistent home volume so credentials survive workspace restarts:

```
HAUTH_STORE=file
HAUTH_STORE_PATH=/home/coder/.local/share/hauth/store
```

To share credentials across all of a user's workspaces, mount per-user shared storage into each workspace and point `HAUTH_STORE_PATH` at it. Workspaces that run at the same time then follow each other: a login that a CLI renews in one reaches the others in about half a minute ([details](workspaces.md#store)).

## Non-Coder front doors

Nothing in the binary assumes Coder. Equivalent front doors:

```sh
# SSH tunnel
ssh -L 43117:127.0.0.1:43117 user@workspace
# then open http://127.0.0.1:43117

# Tailscale
tailscale serve 43117
```
