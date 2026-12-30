# Security Policy

## Reporting a Vulnerability

Report security issues privately with GitHub's
[**Report a vulnerability**](https://github.com/nogo/herald/security/advisories/new)
form. Do not open a public issue for security reports.

Include the affected version, a description of the issue, and reproduction steps
if available. You can expect an initial response within a few days.

## Security Model

See [trust boundaries](docs/security.md) for credential handling and service isolation.

- An agent can push proposed infrastructure. The operator approves each change with a passkey, or in a root terminal on a host without Caddy.
- Protect the worker, approval service and native Caddy. Anyone who controls the worker can change its journal.
- systemd encrypts each secret with the host key. Back this key up, or the secrets are lost.
- Each Quadlet stack has its own user. Native apps run in a systemd sandbox.
- Docker grants root-equivalent access. It is off unless you install with `--with-docker`.

## Supported Versions

Security fixes go into the latest release. On a Herald 6 server, install it with
`sudo ./herald upgrade`. Herald 5 has no upgrade in place. Move to a fresh host
with the [migration guide](docs/migration.md).
