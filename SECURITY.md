# Security Policy

## Reporting a Vulnerability

Please report security issues privately using GitHub's
[**Report a vulnerability**](https://github.com/nogo/herald/security/advisories/new)
flow, or by emailing the maintainer. Do not open a public issue for security
reports.

Include the affected version, a description of the issue, and reproduction steps
if available. You can expect an initial response within a few days.

## Security Model

The full trust model, credential handling, file permissions, and network security
details live in [docs/security.md](docs/security.md). Key points:

- A **root helper** holds the secret store, encrypted with [age](https://age-encryption.org/);
  its key can be sealed to the machine with `sudo herald helper seal-key`. The network-facing
  daemon reads only its own `herald/*` secrets.
- **Quadlet stacks run as their own Unix user** with an egress firewall; **native stacks**
  run as a `DynamicUser` systemd sandbox. A compromised stack reaches only itself.
- Docker socket access is root-equivalent. Compose stacks, and the daemon on a server with
  Docker, are one trust domain with root.
- The **IaC repo** decides what runs: root-equivalent with Docker, every unpinned stack
  without. Pin high-value stacks with `sudo herald helper pin <stack>`.
- Compose deploy directories under `services_dir` hold **cleartext** `.env` and
  Docker secret files (mode 0600). Exclude them from backups or protect those backups.
- Preview environments receive **no secrets**, and pull requests from forks cannot
  trigger them.

## Supported Versions

Security fixes are applied to the latest release. Keep the herald binary updated.
