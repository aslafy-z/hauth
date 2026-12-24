# Security policy

## Supported versions

| Version | Supported |
|---|---|
| latest v0.x release | yes |
| anything older | no |

v0 moves fast; fixes land in the next release rather than being backported.

## Reporting a vulnerability

Use [GitHub private vulnerability reporting](https://github.com/aslafy-z/hauth/security/advisories/new). Do not open a public issue for security reports.

Reports that are in scope, with the threat model in [docs/threat-model.md](docs/threat-model.md) as the reference:

- A sandboxed agent reaching what its place does not give it: the page, another project, the host's files or logins.
- Someone other than `--owner` getting through behind `tailscale serve`.
- `install.sh` or `hauth setup` running something that does not match the published checksums.
- A bypass of the page's Origin/Host validation, or any way to drive the page from another site.
- Store isolation bypass: reading or writing another user's store entries through hauth.
- Redaction bypass: credential material reaching the ring buffer, SSE stream, or logs unmasked.
- Bundle path traversal: a crafted bundle writing outside `$HOME` or outside the adapter's declared paths.

Out of scope: attacks requiring code execution as the user hauth runs as, outside a sandbox (that position already owns the credential files hauth manages); what sandboxes of one server can do to each other through the home they share (documented); and the page having no authentication of its own (documented design; the front door authenticates).
