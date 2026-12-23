# Browser-free login flows

One section per harness: the flow hauth drives, the env vars that short-circuit it, and the verification status of the detector fixtures.

> [!WARNING]
> Verification status matters here. Detector rules match exact CLI prompt
> text. The fixtures under `testdata/` are currently synthetic: written from
> upstream documentation and issue trackers, not recorded from live runs.
> Each section states what still needs a recorded transcript. Re-recording in
> a real workspace is the highest-priority follow-up for every adapter.

## gh (GitHub CLI)

- Method `device`: `gh auth login --web --git-protocol https --skip-ssh-key --hostname <host>`, `github.com` by default. The CLI prints a one-time code and the `https://<host>/login/device` URL, then polls until the user approves. hauth surfaces both; no input is fed back to the CLI besides an Enter keypress when prompted to continue, or to accept `gh` as the Git credential helper. Since 2.108 the token expires within hours and `gh` renews it.
- Method `token`: the user creates a token on the site and pastes it; hauth gives it to `gh auth login --with-token`, which checks it, then runs `gh auth setup-git`.
- Servers: github.com and any GitHub Enterprise, several at once. `gh` takes no port in their address.
- Env short-circuit: `GH_TOKEN`, then `GITHUB_TOKEN`. When set, `gh` ignores `hosts.yml`, so the source is `env` and login is pointless while it is set.
- Files: `~/.config/gh/hosts.yml`. Sync policy: stable.
- Logout: `gh auth logout --hostname <host>` for each server, then the file.
- Status probe: cheap probe inspects files/env only; the expensive probe runs `gh auth status`.
- Fixture status: the credential helper question is recorded from 2.108.0; the rest is synthetic. The daily contract test checks that the link of the current release is found.

## glab (GitLab CLI)

- Method `device`: `glab auth login --device --hostname <host> --api-protocol https --git-protocol https --setup-git-credential-helper`, `gitlab.com` by default, with `GLAB_NO_PROMPT`. The CLI prints a one-time code and the `https://<host>/oauth/device` URL, then polls. It needs GitLab 17.9, and the OAuth application that `glab` uses, which an instance may lack: the CLI then ends without a code and the page proposes the token.
- Method `token`: the user creates a token on the site and pastes it. `glab auth login --stdin` stores any token and ends well even when it is wrong, so hauth first asks the server who it belongs to (`glab api user`).
- Servers: gitlab.com and any GitLab Self-Managed, several at once. `glab api --hostname` refuses a port, so hauth names the server with `GITLAB_HOST` there.
- Env short-circuit: `GITLAB_TOKEN`, `GITLAB_ACCESS_TOKEN`, `OAUTH_TOKEN`, for the server in `GITLAB_HOST` (or `GL_HOST`), else the default `host` of the file, which is the last one signed in to, else gitlab.com. `glab` would send such a token to any server it is asked about, so hauth leaves the ones of the file alone while it is set.
- Files: `~/.config/glab-cli/config.yml`, which also holds settings and lists servers without a login: signed in means a token, or one in the keyring. Without any token it stays out of the store. Only the logins tell whose file it is, since `glab` also writes there when it last looked for a new version. Restoring a login replaces the whole file; settings that were there without a login are kept in `config.yml.before-hauth` (`hosts.yml.before-hauth` for `gh`).
- Sync policy: rotating. The device flow gives a token of two hours and a refresh token that works once. `glab` (1.141) takes no lock when it renews: of several processes that do so at the same moment one succeeds and the others fail that call, then all work again. hauth makes its own calls one at a time, but it cannot hold back your agents. A sign-in is apart: `glab` writes back at its end the file it read at its start, so hauth renews the logins to the other servers just before. An access token avoids it when many agents share the login.
- Logout: `glab auth logout --hostname <host>` for each server. The file stays, with its settings.
- Status probe: cheap probe inspects files/env only; the expensive probe runs `glab auth status` for each server. A server that cannot be reached is unknown, not signed out.
- Fixture status: recorded from 1.140.0 up to the wait for approval, the success line is written by hand. The daily contract test checks that the link of the current release is found.

## claude (Claude Code)

Verified against claude 2.1.357 on Debian 13 (refused login recorded; a completed one is not).

- Method `paste_code`: `claude auth login --claudeai`. It prints the sign-in URL and `Paste code here if prompted >`, validates the shape of the pasted code locally, and exits: 0 when signed in, 1 when the code is refused. The exit code is the outcome.
- Method `token`: `claude setup-token` prints a one-year token for `CLAUDE_CODE_OAUTH_TOKEN`. It is for scripts; Remote Control refuses it.
- Env short-circuit: `CLAUDE_CODE_OAUTH_TOKEN`, `ANTHROPIC_API_KEY`. Env beats files.
- Files: `~/.claude/.credentials.json` (identity), plus a filtered copy of `~/.claude.json` limited to onboarding and account keys. Project history in that file is never synced. Sync policy: rotating.
- Status probe: `claude auth status` prints JSON (`loggedIn`, `email`, `loginExpiresAt`) from local state, without a network call. `loginExpiresAt` is the date the login ends whatever its use, about a month after signing in. The `expiresAt` in the credentials file is only the access token, which the CLI renews by itself.
- Logout: `claude auth logout`.

## codex (OpenAI Codex CLI)

- Method `device`: `codex login --device-auth`; prints a URL and user code.
- Method `api_key`: `codex login --with-api-key` reading the key from stdin.
- Env short-circuit: `OPENAI_API_KEY`.
- Files: `~/.codex/auth.json`. Sync policy: rotating (the CLI refreshes tokens on its own).
- Logout: `codex logout`.
- Status probe: expensive probe runs `codex login status`.
- Fixture status: synthetic. Needs a recorded device-auth transcript and confirmation of current flag names.

## opencode

- Method `paste`: `opencode auth login`, an interactive provider picker followed by provider-specific paste flows.
- Env short-circuit: provider-specific (for example `ANTHROPIC_API_KEY` when the Anthropic provider is used). hauth treats none as authoritative.
- Files: `~/.local/share/opencode/auth.json`. Sync policy: rotating (provider-dependent; rotating is the safe assumption).
- Logout: `opencode auth logout`.
- Fixture status: synthetic. The provider list and prompt wording change between releases; needs a recorded transcript per supported provider.

## agy (Antigravity CLI)

Verified against agy 1.6.3 on Debian 13 (refused login recorded; a completed one is not). Older versions (1.5.21 checked) have no `login` command: hauth shows them as not installed, and installing replaces them.

- Method `paste_code`: `agy login --no-browser`. It prints a Google sign-in URL and waits for the authorization code or the full callback URL, then exits.
- Env short-circuit: none documented.
- Files: tokens land in the OS keyring when a secret service is reachable; on headless hosts the CLI falls back to a token directory under `~/.gemini/antigravity-cli/` (hauth covers `~/.gemini/antigravity-cli/tokens/**`; the directory name is inferred from the CLI's internals, to be confirmed with a completed headless login). Sync policy: stable.
- Status probe: `agy login --status` exits 0 when signed in, 1 when not.
- Logout: removes the file token directory; keyring-held credentials cannot be removed by hauth.

## fake (testing only)

Registered only when `HAUTH_ENABLE_FAKE=1`. A shell script standing in for a harness CLI: prints a URL and a device code, waits for a pasted code, writes a credentials file. Exists so the whole pipeline (detector, session, store round-trip) is exercisable in CI and demos without touching a real provider. Fixture status: authoritative by definition.
