# Decisions and limits

## Decided

- Host bootstrap stays in the infrastructure script. Herald does not detect distributions, harden the host or install runtimes.
- Web hosts need Caddy 2.11 or newer. Debian 13 ships 2.6, so its hosts use Caddy's own apt repository. Herald does not ship Caddy, because every security fix in Caddy would then need a Herald release.
- The server holds the authoritative infrastructure repository. A push proposes, and only the operator approves.
- Each stack has 15 minutes of its own. Stacks still deploy one after the other, in the order of their names.
- App pushes update only the sources that the operator approved.
- There is no notification service. The operator opens the approval page or reviews a push in a local session.
- Herald runs on fresh servers only. It does not convert a live installation or remove orphaned stacks.
- Infrastructure can opt a host-owned Podman service into digest updates. Git cannot supply its unit, mounts or hooks.
- Secrets rely on symmetric encryption only, through systemd and its host key. This is safe from quantum computers. The TPM stays unused, because a new machine could not read the backup.
- Out of scope: more operators, automatic rollback, a fleet controller.
- Quadlet and native stacks share one network rule and one resource cap. There is no setting per stack. Add one when a real app needs it.
