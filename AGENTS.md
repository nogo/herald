# Working on Herald

Herald deploys apps on one Linux server. The infrastructure script provisions and hardens the host. Keep that boundary.

Read [project](docs/project.md), [decisions](docs/decisions.md), [deploy flows](docs/deploy.md), [architecture](docs/architecture.md), [security](docs/security.md) and [coding standards](CODING_STANDARDS.md) before editing. For server operations use [site/llms.txt](site/llms.txt).

## Rules

- Use the root Go module and one static binary. Keep installer assets in install/. Keep OS packages, accounts for human operators, SSH policy and firewall defaults in infrastructure.
- A push proposes infrastructure. Only the operator can approve it. A link identifies a request. On web hosts require a fresh passkey login before showing changes and fresh verification for each decision.
- Local approval requires an interactive operator session. Never enable the terminal shortcut on web hosts. Keep Podman service units and repository selection under host control.
- Check every decision against the private journal, its expiry, the approved base and the current revision. Never let a manual deploy bypass release approval.
- Keep the review service separate from Git, the root helper, runtime control and credentials for apps. Only Caddy faces the network over HTTPS.
- The worker must never receive secrets or output from native or Quadlet apps. Docker access grants root-equivalent authority. Keep it opt-in.
- Report pending until the runtime confirms an outcome. Preserve the last successful revision on failure. Document differences between Compose, Quadlet, host-managed Podman and native.
- Never put secrets, private keys or real hostnames in source, tests or docs.
- Update docs/config.md, docs/migration.md, examples/server and site/llms.txt when behaviour changes. Preserve the host boundary in docs/project.md.

## Verification

Run `mise run check` and `mise run build` as an ordinary user. Use temporary Git repositories and fake runtime commands. Exercise approval with a software authenticator. If internal/helper changes, also test real systemd inside a disposable container. Test installer and unit changes on Debian 13 with systemd 257 and Caddy from its own apt repository. Never install on the development machine.

Use `mise run package` for a local rehearsal. Follow [release checks](docs/release.md) before publication.

Commit, push and tag only with Danilo's permission. A push to main publishes the site. A tag publishes a release.
