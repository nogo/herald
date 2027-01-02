# Decisions and limits

What holds, why, and what was rejected. The list starts with the rewrite of 2026-12-30. Older decisions are in Git: `git show 52b4160:docs/next.md`.

## Shape

- Herald 6 is written from scratch, as if nobody used Herald 5. The status page, the GitHub login, the automatic webhook setup and most settings per stack did not justify their code.
- Host bootstrap stays in the infrastructure script. Herald does not detect distributions, harden the host or install runtimes.
- Herald runs on fresh servers only. It does not convert a live installation or remove orphaned stacks.
- Until v6.0.0 is released, a format can change without compatibility code. Herald stops at the old file and says what to do.
- There is no deploy daemon and no database. Git hooks and systemd start the worker when there is work. Rejected: polling, because each deploy would wait for the next round.

## Approval

- The server holds the authoritative infrastructure repository. A push proposes, and only the operator approves.
- An agent may prepare a change but must not be able to approve it. So proposing, approving and deploying run as separate accounts.
- Web hosts approve with a passkey and a fresh login. The link only names the request. Rejected: signed commits from a hardware key, because the machine that proposes would also approve. Rejected: branch rules on GitHub, because the server would depend on them.
- Hosts without Caddy approve in a root terminal. This is not a second factor: it trusts the login to the host. That is enough where only the operator and the provider can reach the machine. Web hosts refuse it.
- There is no notification service. The operator opens the approval page or reviews a push in a local session.
- In files that Herald does not read itself, the review spells out hidden characters. Rejected: refuse them at push. The removed line stays in the diff, so an approved file with CRLF could never be deleted.
- The journal keeps a push or an approval until a pass ends, so a killed worker loses nothing. An approval can therefore run after its 24 hours, but only for its exact commit. Rejected: remove the markers after the work, because a push during a build would be lost.

## Stacks and releases

- A new directory or unit of Herald takes a dot after `herald`, such as `/var/lib/herald.cache`. Stack names have no dot, so an app can never get the same name. The older names with a hyphen stay, because a move breaks Git remotes and the mounts of running Compose stacks.
- A stack is one directory with everything Herald needs, so it can move to another server. There is no file for the whole server: the review and the fast-forward rule show a push to the wrong one.
- People edit `stack.yml`, so it is YAML. `stack.json` works too. Rejected: one `server.json`, because Herald ignored a stack directory without an entry. Rejected: settings inside `compose.yml`, because Quadlet and native stacks have no such file.
- `stack.yml` is strict YAML from one parser, `go.yaml.in/yaml/v3`. The stdlib has no YAML, and its JSON parser accepts a key twice.
- Each stack has 15 minutes of its own. Stacks still deploy one after the other, in the order of their names.
- Each stack chooses how its app releases: on a push, on a version tag, by hand or after approval. Apps live in their own repositories and differ in risk. Rejected: leave the approval of app releases to GitHub.
- App pushes update only the sources that the operator approved.
- Herald looks up the app commit once, before it decides. Approval, build and result all use that commit. Rejected: only record a failed lookup, because the approval checks would stay in two places.
- An app release never restarts the other containers of its stack. Every other deploy starts all of them, because Compose and systemd do not notice a changed file or secret.
- Compose stacks mount their own files read-only. Data belongs in a volume or below `/srv`.
- Each version of a Compose stack has its own directory. Rejected: replace files in place, because the mount of a running container turns empty.

## Caddy and routes

- Caddy runs natively and is the only proxy. One configuration serves all runtimes, and Caddy never needs the Docker socket. The price is no container labels and no DNS plugins from the package. Rejected: Caddy in a container, because every web host would need a container runtime.
- Web hosts need Caddy 2.11 or newer. Debian 13 ships 2.6, so its hosts use Caddy's own apt repository. Herald does not ship Caddy, because every security fix in Caddy would then need a Herald release.
- Caddy stays for now. nginx, Ferron, rpxy and kamal-proxy save 20 to 40 MB of memory, but at 200 requests per second all take about 1 ms. Run `scripts/bench-proxy.sh` before you reopen this.
- A route names a port or an address, never a host name, which could point to this server later.
- A route that needs more uses a `.caddy` file in its stack. Herald checks the complete routes before they go live: after a reboot, Caddy would not start with a bad file, and the approval page would be gone. Rejected: write such routes by hand in `/etc/herald/Caddyfile`, because the stack could not move as a whole.

## Runtimes

- Compose, Quadlet, native and host-managed Podman all stay, so that other people can use Herald too. Rejected: drop Compose. Docker access equals root, but most of the operator's stacks use Compose.
- The runtimes share no common type in the code. Add one when a fifth runtime comes.
- Infrastructure can opt a host-owned Podman service into digest updates. Git cannot supply its unit, mounts or hooks.
- Quadlet and native stacks share one network rule and one resource cap. There is no setting per stack. Add one when a real app needs it.
- Quadlet and native apps reach the public internet, but no private network. Native apps also reach localhost, because systemd filters both directions and Caddy connects from there. Rejected: a list of allowed addresses per stack, because the addresses of most APIs change. Not now: a network namespace for each native app.

## Secrets

- Secrets rely on symmetric encryption only, through systemd and its host key. This is safe from quantum computers. The TPM stays unused, because a new machine could not read the backup.
- A secret has one name. Compose and native apps see it as a variable of that name, and a Quadlet unit picks its own. A stack says only who creates the value. There is no setting for its key, file path or length.

## Operation

- `sudo herald` says what needs the operator, why, and which command comes next. It changes to the right account itself, because nobody should have to know three accounts. Rejected: bring back only the old banner and colors, because the status would still need the manual.
- The operator upgrades Herald by hand, the binary and the systemd units together. A new binary with old units could miss a security fix. Rejected: updates that Herald installs by itself.

## Not now and out of scope

- Not now: parallel builds, an order between stacks, build arguments for app repositories.
- Parallel builds would save little, because few stacks build an image, and two builds compete for memory. An order between stacks is a list that somebody must maintain.
- Out of scope: more operators, automatic rollback, a fleet controller.
- Also out of scope: plans and a resource graph like Terraform. Herald deploys approved files and leaves the machine to the infrastructure script.
