# Security

Herald separates who proposes a change, who approves it and who applies it. Each part runs as its own account.

| Who | Can | Cannot |
| --- | --- | --- |
| Agent key | read and push the infrastructure repository | open a shell, approve, read secrets |
| Operator passkey | read open requests, approve or reject | supply a commit or a command |
| `hreview`, approval service | read open requests, record a decision | reach the worker's data, the helper or secrets |
| `hhook`, webhook receiver | wake the worker | choose what is deployed |
| `herald`, worker | apply what the journal allows, ask the helper to deploy | read the secret store |
| `herald` with Docker | **everything, like root** | |
| root helper | hold secrets, create users, units and firewall rules | accept a unit that breaks its rules |

## Local approval

The installation selects one mode. Local mode trusts the host login and access to a root terminal. It adds no independent second factor. Keep the operator account and credentials away from the proposing agent. An unattended root session can approve. Web hosts refuse terminal approvals.

For host-managed Podman, trust the image publisher and the host unit. A compromised worker can select any digest in the provisioned repository or stop that service. The unit determines network access, capabilities and mounted data. Quadlet isolation does not apply.

## What protects a decision on web hosts

- A link names a request and gives no access. The diff appears only after a passkey login, which lasts five minutes.
- Each approval or rejection needs a new passkey check, bound to one request.
- The worker compares the decision with its private journal: the request, its expiry, the approved base and the current commit must match.
- The review shows the complete diff of everything the worker reads, and names every binary file. A push cannot hide a file with Git attributes. Herald refuses characters that a browser and a parser treat differently.
- Too many anonymous logins cannot block yours.

The worker trusts the approval service to check your passkey. The journal belongs to the worker. Protect both accounts, Caddy and the DNS of the approval domain.

## What you approve

- **Infrastructure is code.** With Compose, a bind mount or `privileged` controls the host.
- **A `.caddy` file is code for Caddy.** It can publish any file that Caddy may read and any port of the server. Herald checks only that it stays inside its site, imports nothing and does not reach Herald's own sockets.
- **Image tags can move.** For third-party images, use a digest. For Quadlet releases, you trust whoever can push to `ghcr.io/OWNER/REPO`.
- **Binary files show only their Git hash.** This includes native apps. Compare it with `git hash-object FILE` on a build you trust.
- **A continuous app deploys what its branch contains.** Whoever can push there runs code in that stack.

## Isolation

| Runtime | A compromised app reaches |
| --- | --- |
| `native` | its data, its secrets, localhost and the public internet |
| `quadlet` | its data, its secrets and the public internet. An escape lands in its own user |
| `compose` | what `compose.yml` grants. An escape is root |

Quadlet stacks reach a private DNS server on port 53 only. systemd cannot filter by port, so a native app reaches every port of it. On many networks this is the router.

The helper keeps the firewall rules of Quadlet stacks in its own nftables table and restores them when `nftables.service` restarts or reloads. If a Quadlet container is stopping at that moment, systemd restores them only after it has stopped. If you stop that service, or another tool runs `flush ruleset`, run `sudo systemctl reload-or-restart herald-helper.service`. Until then, these stacks reach your private network.

Native apps can reach other services on localhost. Require authentication on sensitive local endpoints. Use Quadlet for workloads you do not trust with loopback access.

Caddy exposes the approval page over HTTPS. Its administrative socket stays in a directory accessible only to Caddy and root. The helper socket accepts root and the worker. Only Caddy and root can open the approval and webhook sockets. Native units also mask the Herald and Caddy control paths and the default Docker and Podman sockets. Keep these permissions even with the sandbox in place. A socket created after startup may appear inside an existing sandbox.

Without Docker, a compromised worker is not root. It can still deploy any Quadlet or native stack and use that stack's secrets. To freeze a stack against this, run `sudo herald helper pin NAME`. It then refuses every deploy and stop until `unpin`. A pin has no effect on a Compose stack. The command warns when the helper has no such stack.

## Secrets

Each secret is a file that systemd encrypts with AES-256 and a key only root can read. No public-key step is involved, so a stolen copy stays safe from a quantum computer. Only root can list or change secrets. A worker with Docker access may read values, to pass them to Compose. Docker shows these values in `docker inspect`. Native secrets are encrypted systemd credentials. Podman keeps Quadlet secrets unencrypted and readable by root only.

Never commit a secret. Use the hidden prompt of `sudo herald secret set`, not a command argument.

## Known limits

- The check of a push runs `caddy adapt` on a proposed `.caddy` file, as `herald` and before your approval. It parses the file and loads nothing.
- One operator, one passkey on web hosts.
- Slow uploads can fill the webhook receiver's 64 connections and delay automatic releases. Approvals do not use the receiver.
- The agent can fill the disk with large pushes. Give its key only to an agent you trust that far.
