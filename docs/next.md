# Next Direction

## Principle

An admin should not SSH into the server for normal deployment wiring. After setup, the workflow is: edit `config.yml` or app code, push, Herald reacts and reports problems clearly. SSH is for recovery, not routine work.

The maintenance pass behind `herald sync`, daemon startup and server-repo pushes, `herald doctor`, and the public availability page carry this today. What follows is what is still open, the rules any new automation must keep, and what was decided against.

## Open

- **Availability badges.** An SVG badge per server and per public stack (`/badge.svg`, `/badge/<stack>.svg`) on top of the existing availability page and its JSONL history. Same public data rules as the page: aggregate or opted-in stack state and the check time, nothing else.
- **`last-sync.json` is a pass record, not a state cache.** It still carries live state (stack state, orphans). Those fields are advisory "as seen during the last pass"; consumers that need "is it up now" query Docker. Shrink the file to pass history when it is next touched.
- **`herald doctor --fix`.** Safe, Herald-owned repairs only: start Caddy, create the Caddy network, sync webhooks, generate declared `generate:` secrets. Never deploy, remove stacks, delete volumes or edit config.
- **Custom `services_dir`** needs a hand edit of `ReadWritePaths` in the systemd unit. The installer could take the directory as an option.
- **`runtime: unit`** ([#28](https://github.com/nogo/herald/issues/28)). Deliver a stack's secrets to a systemd user unit, on this server or another machine over SSH, with `systemd-creds encrypt --user` on the target, then restart the unit. Herald deploys nothing there. Tested by hand on systemd 262.
- **Certificate migration between the two Caddy modes.** Switching `server.proxy` starts the other Caddy with an empty store. The maintenance pass restores the ACME account from its backup in the secrets store, so the account and CAA `accounturi` pins survive, but every certificate is issued again. Copying the certificates across would avoid that burst against the rate limits.
- **Wait for a build that still runs.** A server push can name an image that GitHub Actions is still building. Today the stack is `blocked` until the next push or `herald sync`. Herald could ask GitHub whether the build of that commit runs, wait only then, and report a failed build at once. A plain timer cannot tell a running build from a typo; it is only for a server that cannot ask.
- **Quadlet dry run on push.** The bare repo's `pre-receive` hook checks routes but not Quadlet files. Running Quadlet's dry run there would reject a bad unit in the pusher's terminal, not at deploy.
- **Compose on rootless Podman, one user per stack.** Compose stays the format people know; running it with `DOCKER_HOST` set to the stack user's Podman socket would give compose stacks the Quadlet stacks' isolation. Needs a compatibility spike (builds, networks, labels) and Caddy routing without the Docker socket.
- **Caddy without shared loopback ports.** Quadlet and native stacks are reached on `127.0.0.1:<port>`, which every local user can also connect to. Unix-socket upstreams with per-stack ACLs, and Caddy as its own user, would close that.
- **Native releases from GitHub releases.** A native stack deploys when its pin in `config.yml` changes. A `release` webhook could propose the new pin; the pin itself stays a reviewed commit.
- **Approval for pinned stacks.** A pinned stack refuses daemon deploys; `sudo herald deploy` is the way in. Showing the pending unit diff for approval would make that routine.
- **Deploy the pushed commit.** Deploys fetch the branch head. Replays are ignored, and the head is what GitHub holds, so pinning the payload's SHA adds little until deploys need exact reproducibility.
- **Quadlet repo stacks.** Only path stacks can run on Podman. App repos would ship Quadlet files and a `.build` unit.
- **Pods, builds and images in rootful Quadlet stacks.** The helper refuses `.pod`, `.build` and `.image`. A rootful `.build` runs its steps as root, so it would need a build as the stack user (or in a VM); `.pod` and `.image` only need their keys checked.
- **Rootful Quadlet Caddy.** `server.proxy: quadlet` still runs Caddy rootless in the herald user's manager, which needs user namespaces. Running it under root's Podman like the stacks would let a hardened server drop Docker.
- **gVisor for third-party images.** `runsc` as the OCI runtime of Quadlet stacks would answer their system calls in user space, so the host kernel sees far fewer. Costs speed and a dependency.
- **`herald destroy <stack>`** (down plus removing the deploy dir, volumes opt-in) is the fix command an orphan report wants. Manual only, never run by the daemon. Deferred until teardown semantics are designed.

## Rules for automated maintenance

[deploy.md](deploy.md) defines the terms and describes each flow.

Automation may do Herald-owned wiring:

- pull the server repo, fast-forward only
- apply config per stack: an invalid entry blocks its own stack, an unreadable file or an invalid `server:` blocks every deploy
- ensure Caddy runs when something has a domain: the Docker container and network, or the Quadlet unit
- reconcile GitHub webhooks: create missing, prune stale
- write the report files
- redeploy an `auto_deploy` stack whose directory or `config.yml` entry changed since its last successful deploy

Automation must not:

- first-deploy a stack, whatever the trigger: a human approves each new app on the server
- deploy a repo stack because its remote moved; app-repo webhooks do that
- remove unknown containers, delete volumes, or remove deploy directories
- edit config files or rotate secrets
- hide a failed check

## Decided against

- **Preview environments.** Herald 1 to 5 had them. In nine months no server used them, and every change to deploys, webhooks and status carried them.
- **`auto_deploy: false` as a gate for app pushes.** `auto_deploy` is about server-repo pushes only. Release gating is `tag_pattern:`; "deploy when ready" is already covered because preflight fails a deploy with a missing secret and changes nothing. Revisit only for a real need to freeze a branch-tracked stack, and then as a command (`herald freeze <stack>`), not a config field.
- **Polling as the automation model.** GitHub webhooks drive the GitHub mode; `herald signal` from a post-receive hook drives the bare-repo mode. Polling stays out unless webhook delivery proves unreliable.
- **`herald init --install` and `--deploy`.** systemd belongs to `install.sh`, which already runs as root; first deploy stays a manual `herald deploy`.
- **Terraform vocabulary and shape.** No `plan`/`apply`/`state`/`drift`, providers, plugins or dependency graph. Herald operates one provisioned server; it does not provision it.
- **Wrappers.** No `herald logs` or `herald exec`. If a command only saves typing `docker compose -p herald-<name> …`, it should not exist.
