# Decisions and limits

## Decided

- Host bootstrap stays in the infrastructure script. Herald does not detect distributions, harden the host or install runtimes.
- Web hosts need Caddy 2.11 or newer. Debian 13 ships 2.6, so its hosts use Caddy's own apt repository. Herald does not ship Caddy, because every security fix in Caddy would then need a Herald release.
- The server holds the authoritative infrastructure repository. A push proposes, and only the operator approves.
- A stack is one directory with everything Herald needs, so it can move to another server. There is no file for the whole server: the review and the fast-forward rule show a push to the wrong one.
- `stack.yml` is strict YAML from one parser, `go.yaml.in/yaml/v3`. The stdlib has no YAML, and its JSON parser accepts a key twice.
- Each stack has 15 minutes of its own. Stacks still deploy one after the other, in the order of their names.
- An app release never restarts the other containers of its stack. Every other deploy starts all of them, because Compose and systemd do not notice a changed file or secret.
- Compose stacks mount their own files read-only. Data belongs in a volume or below `/srv`.
- A route names a port or an address, never a host name, which could point to this server later.
- App pushes update only the sources that the operator approved.
- There is no notification service. The operator opens the approval page or reviews a push in a local session.
- Herald runs on fresh servers only. It does not convert a live installation or remove orphaned stacks.
- Infrastructure can opt a host-owned Podman service into digest updates. Git cannot supply its unit, mounts or hooks.
- Secrets rely on symmetric encryption only, through systemd and its host key. This is safe from quantum computers. The TPM stays unused, because a new machine could not read the backup.
- Not now: parallel builds, an order between stacks, build arguments for app repositories.
- Out of scope: more operators, automatic rollback, a fleet controller.
- Quadlet and native stacks share one network rule and one resource cap. There is no setting per stack. Add one when a real app needs it.
