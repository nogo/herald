# Security Policy

## Reporting a Vulnerability

Please report security issues privately using GitHub's
[**Report a vulnerability**](https://github.com/nogo/herald/security/advisories/new)
flow, or by emailing the maintainer. Do not open a public issue for security
reports.

Include the affected version, a description of the issue, and reproduction steps
if available. You can expect an initial response within a few days.

## Security Model

See [trust boundaries](docs/security.md) for credential handling and service isolation.

- An agent can push proposed infrastructure. The operator signs in with a passkey and verifies each decision.
- Protect the worker, approval service and native Caddy. Anyone who controls the worker can change its journal.
- The root helper holds the age-encrypted secret store. Use `sudo herald helper seal-key` to seal its key to the machine.
- Each Quadlet stack has its own user. Native apps run in a systemd sandbox.
- Docker grants root-equivalent access. It is off unless you install with `--with-docker`.

## Supported Versions

Security fixes are applied to the latest release. Keep the herald binary updated.
