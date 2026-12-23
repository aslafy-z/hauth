# Contributing

## Development setup

The repository uses [mise](https://mise.jdx.dev) for tool versions and tasks:

```sh
mise install     # Go, goreleaser, golangci-lint
mise tasks       # list available tasks
```

To see the page with your changes, on Linux:

```sh
mise run build
./hauth agent --store none --listen 127.0.0.1:43999
```

It shows the logins and agents of your own user, and what you do there is real. `--store none` keeps it from copying your logins. For anything that installs, adds or removes agents, use a virtual machine or a container with systemd.

Common tasks:

```sh
mise run build        # build ./hauth
mise run test         # go test -race ./...
mise run fmt          # gofmt
mise run lint         # golangci-lint
mise run snapshot     # local goreleaser snapshot, nothing published
mise run docker       # build the runtime image
mise run docker-hapi  # build the HAPI workspace image
```

Without mise, plain `go build ./...` and `go test ./...` work; CI runs gofmt, `go vet`, `go test -race`, and golangci-lint.

## Tests

- Unit tests live next to their packages. Detector tests run against transcript fixtures in `testdata/`.
- End-to-end tests use the fake adapter (`HAUTH_ENABLE_FAKE=1`) so no real provider is contacted.
- If you touch an adapter, update its fixture and its section in `docs/flows.md`, including the verification status.

## Where things are

| Folder | What it holds |
|---|---|
| `internal/remote` | agents: systemd units, containers, micro-VMs, Kubernetes, projects |
| `internal/kiosk` | the page: HTTP API and, in `static`, plain HTML, CSS and JavaScript without a build step |
| `internal/app` | what connects the page to agents, logins and the store |
| `internal/adapter` | one package per CLI: how it signs in and where it keeps its login |
| `internal/session` | terminals of logins, with secrets removed from what they show |
| `internal/host`, `install.sh` | setting a server up, and `hauth doctor` |

There is no database: the systemd unit files are the only record of agents. Keep it that way, and prefer the standard library to a new dependency.

## Adding a harness adapter

See [docs/adapters.md](docs/adapters.md). Start by recording a real transcript of the CLI's browser-free login into `testdata/<name>/`.

## Commits

- Conventional commits with a mandatory scope: `type(scope): description` (for example `feat(adapter): add gemini adapter`).
- Single-line messages preferred, 72 characters max.
- DCO sign-off required: commit with `git commit -s`.

## Pull requests

Describe the final net change, how it works, and how it was tested. CI must pass: formatting, vet, race tests, lint, goreleaser config check, and the Docker build stages.
