# Herald

One operator can bring apps to a fresh Linux server with a single binary and a Git push. An agent can prepare changes without the authority to approve infrastructure.

## Ownership

The infrastructure script provisions the machine. It selects a distribution, configures SSH and firewall policy, hardens the OS and installs native Caddy for web hosts, Git and the required runtimes. It manages DNS, host credentials, updates and backups.

Herald installs its own service identities, restricted Git access, local repository, systemd units and a dedicated configuration for Caddy on web hosts. It owns application routes, release policy, approval requests and deployment results. The helper manages stack users, encrypted secrets, isolation and stack-specific network rules.

The operator upgrades Herald explicitly from a verified binary. Herald updates its own units and leaves app deployments to the existing release policies.

## Product limits

- One server, one local bare repository, one operator and either a passkey or a local operator session. No central account, database, general dashboard or hosted infrastructure dependency.
- Keep Git pushes and approvals independent. Show changes after login. Require confirmation for each exact revision.
- Keep automatic releases available for trusted app repositories. The operator opens the inbox manually for protected releases.
- Docker Compose, Podman Quadlet, host-managed Podman and native binaries share lifecycle commands. Their build and trust requirements differ.
- Use Git hooks and systemd for activation. Keep the helper and approval service separate. No polling daemon.
- Report a deploy as successful only after the app survived its start.

Start with [installation](../README.md), [configuration](config.md) and [deploy flows](deploy.md).
