# Security Model

Herald is split in two. The **daemon** runs as the `herald` user and faces the network: webhooks, git, deploy decisions. The **root helper** holds the secret store and does what needs root: it creates each stack's own user, installs its units, hands it its secrets and keeps its firewall. The daemon reaches the helper over a Unix socket and gets only what the helper's policy allows.

Which runtime a stack uses decides how well it is isolated:

| Runtime | Runs as | A compromised stack reaches |
|---|---|---|
| `native` | a fresh `DynamicUser` per start, in a systemd sandbox | its own state directory and credentials, localhost and its `native.allow` addresses |
| `quadlet` | its own user, `herald-<stack>`, under rootful Podman without capabilities or user namespace | its own volumes and Podman secrets, the public internet, its `allow_private` addresses |
| `compose` | the Docker daemon, as root | the containers and networks Docker gives it; **an escape is root** |

## Trust boundaries

### The root helper (highest trust)

`herald helper serve`, started by `herald-helper.socket` and at boot. It holds:

- the secret store, `/var/lib/herald/secrets.age` and its key (root, 0600; seal the key with `sudo herald helper seal-key`);
- the stack users, Quadlet units in `/etc/containers/systemd/herald/<stack>/`, Podman secrets in root's Podman store, native units in `/etc/systemd/system/herald-<stack>.service`, native binaries in `/usr/local/lib/herald/native/`, sealed native credentials in `/var/lib/herald/creds/`;
- the egress firewall (nftables table `inet herald_egress`) and the pins.

It identifies each caller by the kernel (`SO_PEERCRED`): root, the herald user, or nobody. Its policy:

| Operation | root | herald |
|---|---|---|
| read a `herald/*` secret (GitHub token, webhook secret, DNS token, ACME backup) | yes | yes |
| read a stack's secret value | yes | **only if herald is in the `docker` group**, which is root-equivalent anyway; compose needs the values for `.env` files |
| set or delete a secret | any | only `herald/*` |
| list secret names, check which are missing | yes | yes |
| deploy or stop a Quadlet or native stack | yes | yes, unless the stack is **pinned** |
| pin or unpin a stack | yes | no |

The helper builds every unit itself; the daemon supplies values only. For native stacks those are checked fields. For Quadlet stacks they are unit file contents, which rootful Podman would run as root: the helper parses each, refuses every key outside a fixed list, checks the values that reach the host or another stack (networks, volumes, host paths, published ports, secrets, dependencies, unit names), and installs its own rendering with the confining keys added. It takes unit contents and binaries in the request, never a path to read, and writes only into root-owned directories, so no stack user and no daemon can point it at another file. Secret keys of a Quadlet or native stack must start with `<stack>/`: a deploy can never hand one stack another's secrets.

### Commands that root runs

`sudo herald deploy`, `down` and `status` work as the herald user, because they read and write directories that this user owns: a link or a git setting that a compromised daemon left there must not act as root. The process keeps root only for the moment it connects to the helper, which is how a pinned stack accepts the deploy. Programs that it starts do not get it.

### The herald daemon (high trust)

Runs `herald serve` as the `herald` user, hardened by systemd (`NoNewPrivileges`, `ProtectSystem=strict`, `PrivateTmp`, …).

- **With Docker access** (an explicit grant on fresh installs for Compose or `server.proxy: docker`), the herald user is in the `docker` group. **Docker socket access is equivalent to root**: a compromised daemon owns the server, whatever the helper refuses.
- **Without Docker**, the herald user is **not root-equivalent**. A compromised daemon can read its own `herald/*` secrets, run the Quadlet Caddy, and ask the helper to deploy any unpinned stack, so it can run its own code as that stack's user and use that stack's secrets. It cannot read the store, read a stack's secret values directly, touch a pinned stack, or become root.

### The server repo (high trust)

The server repo (`config.yml`, compose files, Quadlet files, deploy scripts) has the daemon's trust: it decides what runs. A compromised server repo can:

- execute shell scripts via `update_script` (as herald), mount host paths via a compose `override` (as root, through Docker);
- ship any Quadlet unit or native release for any unpinned stack; it runs as that stack's user, with that stack's secrets.

**Treat the server repo with the same security as root access to a server with Docker, and as access to every unpinned stack on one without.** Pin the stacks that must not change without you: `sudo herald helper pin <stack>`; then only `sudo herald deploy <stack>` deploys them.

### App repos (moderate trust)

App repos contain Dockerfiles and application code. Herald clones and builds them. Mitigations:

- **Git hooks are disabled** (`core.hooksPath=/dev/null`) on all git operations. Each deploy clones the app repo anew, and git never uses the configuration of the clone that the app runs from: a container that could write to it could name programs there that git starts
- **Host access is refused.** Before `compose up`, herald renders the app's compose file with `docker compose config` and refuses the deploy if it reaches the host or another stack: `privileged`, `cap_add`, `devices`, `use_api_socket`, any `security_opt` but `no-new-privileges`, host or foreign `network_mode`/`pid`/`ipc`/`uts`/`userns_mode`/`cgroup`, `volumes_from` another project's container, a published port not bound to `127.0.0.1` or `::1` (it would bypass Caddy), a privileged `post_start`/`pre_stop` hook, a build with host network, `ssh`, `entitlements` or `privileged`, an external or foreign-named volume or network, or a bind mount, `env_file`, build context, dockerfile, volume device, secret or config file outside the repo (symlinks resolved). A key that the check does not know is refused too, `provider`, `device_cgroup_rules`, `gpus` and `runtime` among them. This covers every deploy of a repo stack. Path stacks live in the server repo and are not checked.
- **Mounts stay where they were checked.** A mount that contains `.git`, goes through a symbolic link, or is below a directory that a container can write to is refused: the container could replace it with a link to the host. The check runs in the new clone, and again in the app's own directory right before `compose up`.
- **Compose reads only the repo.** `include` and `extends` may name only files of the repo, without variables, and so may an include's `env_file`. This is checked before compose reads anything.
- **Host access is granted only in the server repo**, through the stack's `override` in `config.yml`. The check runs on the app's file alone, so the override is not refused.

A compromised app repo can run arbitrary code **inside its container** but cannot reach the host through its compose file (assuming no Docker vulnerabilities).

**Not covered:** the check does not look at the drivers of networks and volumes. An app's compose file can also set Caddy labels that claim another domain. Treat push access to an app repo as access to the server's domains.

### Stacks

- **Native stacks** run with `DynamicUser=yes`, `ProtectSystem=strict`, `ProtectHome`, `PrivateTmp`, `PrivateDevices`, no capabilities, `SystemCallFilter=@system-service`, `MemoryDenyWriteExecute`, and `IPAddressDeny=any` with `IPAddressAllow=localhost` plus `native.allow`. Their secrets are sealed with `systemd-creds` for this machine and decrypted by systemd into the service's private credentials directory at start. The binary must match the SHA-256 in `config.yml`.
- **Quadlet stacks** run under rootful Podman as their own user: `User=` and `Group=` are the stack user's, `DropCapability=all`, `NoNewPrivileges=true`, `UserNS=host`, and `RestrictNamespaces=~user` on the service. There is no root inside the container. Rootful Podman needs no user namespaces, so the host may keep them off: they are kernel attack surface, and the stack's processes cannot create one either. Each stack has its own bridge networks; the shared default network, host networking and other stacks' networks, volumes and secrets are refused. Their Podman secrets live in root's Podman store (base64, not encrypted, root only) and are mounted into the stack's own containers. The egress firewall matches the stack's bridges and drops traffic to private, CGNAT and link-local ranges (the LAN, NetBird, the host's private addresses) except `allow_private`, the host's DNS servers and the network's own resolver. After a reboot the helper restores the firewall, and a stack's containers do not start without it. A container escape reaches that one stack's user, barring a kernel, Podman or helper-check escape.
- **Limits**: every native service and every Quadlet stack's slice is capped at 2 GB of memory, no swap and 1024 tasks unless `limits` says otherwise, so one stack cannot take all memory or processes. Disk and CPU are not capped; compose stacks set their own limits; the caps of all stacks together may exceed the server's memory.
- **Compose stacks** run under Docker as before: an escape from a container is root on the host.

### Threats, by attacker

| Attacker | Reaches |
|---|---|
| Internet | the status page, `/health`, `/webhook` (signed), the stacks' public ports |
| Webhook forger without the secret | nothing: signatures are checked, failures rate limited |
| Replayer of a captured webhook | nothing: a signed body seen among the last 1024 is ignored |
| App-repo pusher | code in that stack's containers; the compose check refuses host access |
| Compromised native or Quadlet stack | that stack's own data and secrets |
| Container escape, Quadlet | that stack's user |
| Container escape, compose | root |
| Compromised daemon, server without Docker | every unpinned stack, through deploys; not the store, not root |
| Compromised daemon or server repo, server with Docker | root |

## Credential handling

### GitHub tokens

- **Never embedded in git URLs** — passed to git's credential helper in an environment variable, which `ps` and `.git/config` do not show, and `/proc` only to root and the herald user
- **Never in systemd unit files** — stored in the secret store (`herald/github_token`)
- **Never logged** — log messages contain key names only, never values

### Secret store

- Encrypted with [age](https://age-encryption.org/) (X25519 + ChaCha20-Poly1305), in `/var/lib/herald/secrets.age`, held by the root helper
- Master key `/var/lib/herald/age.key` (root, 0600). `sudo herald helper seal-key` encrypts it with `systemd-creds` into `age.key.cred`, bound to this machine (TPM2 where present). A disk image or backup then cannot decrypt the store. Back the plaintext key up offline first, then delete it: lose the machine without that backup, and every secret is gone.
- Set and read stack secrets as root: `sudo herald secret set <stack>/<key>`. The herald user may set only `herald/*`.
- A server set up before the helper kept the store in `/etc/herald`, readable by the herald user. `install.sh` moves it into the helper (`sudo herald helper migrate`) and parks the old files in a root-only `/var/lib/herald/retired-<time>/`; back them up and delete them.

### Where values live in plain form

| Runtime | Where | Readable by |
|---|---|---|
| compose | `<services_dir>/<stack>/.env` and secret files (0600) | herald, and root through Docker |
| quadlet | Podman secrets in `/var/lib/containers/storage/secrets/` (base64), mounted into the stack's containers | root, and that stack's containers |
| native | the service's private credentials directory, only while it runs | that service |

Exclude `services_dir` and `/var/lib/herald-stacks` from backups, or encrypt those backups. Values always travel on stdin, never on a command line.

## Network Security

### Webhook endpoint

- **HMAC-SHA256 signature verification** on every request (constant-time comparison via `hmac.Equal`)
- **10 MB body size limit** prevents memory exhaustion
- **Replays are ignored**: a signed body among the last 1024 seen is answered "duplicate" and deploys nothing. A redelivery from GitHub's settings page is a replay too; push again instead
- **Failed signatures are rate limited** per client IP: 30/minute with burst of 10. Valid signatures are never limited, so an unsigned flood through Caddy (which every request shares as its client IP) cannot lock GitHub out
- Payload repo names are matched against config (case-insensitive) — unknown repos are ignored
- Webhook payloads cannot trigger arbitrary commands; only configured apps/stacks are deployable
- Git refs from webhooks are validated (no leading `-`, restricted charset) to prevent argument injection
- Only `push` events deploy. A pull request deploys nothing, from a fork or not

### Control socket

- `POST /sync`, which starts a sync, exists only on the Unix socket `<data_dir>/herald.sock` (mode 0600, owner herald). The HTTP listener has no `/sync`, so nothing Caddy forwards can reach it, also when Caddy runs on the host network and connects from loopback.
- `herald sync` posts to that socket; the bare repo's `post-receive` hook runs it. The reply, and so the output of `git push`, carries the error of a failed deploy: whoever may push may read it. On an app repo, which can be public, the commit status names only the failed stage.

### Bare repo pushes

- On fresh installs, only SSH mode grants a key access. The installer accepts one plain public key. Root owns the home directory, `.ssh`, and `authorized_keys`. The key uses `restrict` and a forced command that accepts only fetch and push requests for `/etc/herald/server.git`. Git runs as `herald`. A push can change what runs on the server. Protect this key like the server repo.
- The installer leaves sshd and firewall configuration alone. Upgrades keep previous keys and restrictions. Older installers copied operator keys independently. Revoking the operator's key does not revoke those copies. Review `~herald/.ssh/authorized_keys` and the ownership of its parent directories.
- For local and SSH modes, the default service uses `serve --no-http`. Only the local control socket accepts daemon requests. GitHub mode and explicit HTTP opt-in enable the routes below.
- The repo and its hooks belong to herald, so the hooks run as the user that can already edit them. A push as any other user would run herald-editable hooks as that user, so herald could take over the operator, often root. Git refuses such a push: the installer no longer trusts the repo system-wide with `safe.directory`, and removes that entry from earlier releases.

### Status page

- `GET /` is a **public, unauthenticated** availability page
- It shows only stacks that opt in with `availability.public`: name, up/degraded/down, uptime and day bars
- It carries no domain, repo, ref, commit, webhook or path information; that lives in the CLI (`herald status`)
- Error responses never expose Docker internals

### Health endpoint

- `/health` returns only `{"status":"ok"}` — no version, no internal state
- No authentication required (used for monitoring)

## Recommendations

1. **Prefer native and Quadlet stacks** to compose, and a server without Docker (`server.proxy: quadlet`): then no stack and no daemon compromise is root.
2. **Pin high-value stacks**: `sudo herald helper pin <stack>`.
3. **Seal the helper's key** with `sudo herald helper seal-key`, after an offline backup of `/var/lib/herald/age.key`.
4. **Use `herald auth login`** instead of `--github-token` flags (CLI args are visible in process listings).
5. **Use stdin for secrets**: `echo "value" | sudo herald secret set key`, or the hidden prompt.
6. **Review server repo changes**; use branch protection. Push to a bare repo only with a key restricted to the server repo as the herald user.
7. **Keep herald updated**: `install.sh` again; it repeats every setup step.
