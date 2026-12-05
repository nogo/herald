# Security Model

## Trust Boundaries

Herald operates with three trust levels:

### 1. The herald binary (highest trust)

Herald runs as a dedicated system user. What that user can reach depends on the server:

- **With Docker** (any compose stack, or `server.proxy: docker`, the default), the herald user is in the `docker` group. **Docker socket access is equivalent to root** on the host: any process that can talk to the Docker socket can run privileged containers, mount the host filesystem, and escalate to full root. Herald mitigates this with systemd hardening (`NoNewPrivileges`, `ProtectSystem=strict`, `PrivateTmp`), but the Docker socket itself remains the primary attack surface.
- **Without Docker** (only `runtime: quadlet` stacks and `server.proxy: quadlet`), the herald user is **not root-equivalent**. Stacks and Caddy run as rootless Podman containers in the herald user's own systemd manager, with no container socket mounted anywhere. A compromise reaches the herald user: its rootless containers, its files under the data dir and `services_dir`, and the secrets herald can decrypt. It does not reach root or other users' files, barring a kernel or Podman escape.

Herald calls Podman only through `systemd-run --user`, so herald.service keeps its hardening (`RestrictNamespaces`, read-only `/run/user`); the user manager runs Podman outside that sandbox.

### 2. The server IaC repo (high trust)

The server repo (`config.yml`, compose files, deploy scripts) has the same effective trust level as the herald binary. A compromised IaC repo can:

- Execute arbitrary shell scripts via `update_script`
- Mount arbitrary host paths via compose `override`
- Run privileged containers via compose override
- Run any Quadlet unit as the herald user, with any Podman option (`PodmanArgs=`, host-path `Volume=`), on a Quadlet stack
- Access all secrets in the store

**Treat the IaC repo with the same security as root access to the server.** On a server without Docker it is the same as access to the herald user, which holds every secret.

Quadlet stacks are path stacks: their units come only from the IaC repo, so the app-repo host-access check below does not apply to them. Herald checks their file names, `[Install]` sections and Quadlet's own dry run, which catch mistakes, not malice.

### 3. App repos (moderate trust)

App repos contain Dockerfiles and application code. Herald clones and builds them. Mitigations:

- **Git hooks are disabled** (`core.hooksPath=/dev/null`) on all clone/fetch operations, preventing code execution during git operations
- **Host access is refused.** Before `compose up`, herald renders the app's compose file with `docker compose config` and refuses the deploy if it reaches the host or another stack: `privileged`, `cap_add`, `devices`, `use_api_socket`, any `security_opt` but `no-new-privileges`, host or foreign `network_mode`/`pid`/`ipc`/`uts`/`userns_mode`/`cgroup`, `volumes_from` another project's container, a privileged `post_start`/`pre_stop` hook, a build with host network, `ssh`, `entitlements` or `privileged`, an external or foreign-named volume or network, or a bind mount, `env_file`, build context, dockerfile, volume device, secret or config file outside the repo (symlinks resolved). This covers production deploys of repo stacks and every preview. Path stacks live in the IaC repo and are not checked.
- **Host access is granted only in the IaC repo**, through the stack's `override` in `config.yml`. The check runs on the app's file alone, so the override is not refused.

A compromised app repo can run arbitrary code **inside its container** but cannot reach the host through its compose file (assuming no Docker vulnerabilities).

**Not covered:** the check lists what it refuses, so a compose key it does not know passes. An app's compose file can also set Caddy labels that claim another domain, and publish ports on every host interface. Treat push access to an app repo as access to the server's public ports and domains.

## Credential Handling

### GitHub tokens

- **Never embedded in git URLs** — passed via git credential helper environment variables, invisible in `ps`, `/proc`, and `.git/config`
- **Never in systemd unit files** — stored in `/etc/herald/environment` (0600) or the encrypted secrets store
- **Never logged** — log messages contain key names only, never values
- **Stored encrypted at rest** with age encryption in `secrets.age`

### Secrets store

- Encrypted with [age](https://age-encryption.org/) (X25519 + ChaCha20-Poly1305)
- Master key at `/etc/herald/age.key` (0600, owned by herald user)
- Secrets file at `/etc/herald/secrets.age` (0600)
- Atomic writes with file locking prevent corruption
- **Back up `age.key`** — if lost, all secrets are unrecoverable

### Sealed master key

`herald secret seal-key`, run as the herald user, encrypts `age.key` with `systemd-creds` into `age.key.cred` (systemd 256 or later). Herald then reads only the sealed key, and a failing decrypt is an error, never a fallback to the plaintext.

- **Protects:** the data dir at rest. A disk image, a backup or a copy on another machine cannot decrypt `secrets.age`, because the credential is bound to this machine (TPM2 where present, else the host key) and to the herald user.
- **Does not protect:** a running server. Whoever runs code as the herald user can still decrypt the key, as herald itself does.
- **The offline backup is mandatory.** Herald never deletes `age.key`; back it up offline, then delete it (`shred -u`). Lose the machine or its TPM without that backup, and every secret is gone.

### File permissions

| File | Mode | Contains |
|------|------|----------|
| `/etc/herald/age.key` | 0600 | Master encryption key |
| `/etc/herald/age.key.cred` | 0600 | Master key sealed with systemd-creds |
| `/etc/herald/secrets.age` | 0600 | Encrypted secrets |
| `/etc/herald/environment` | 0600 | Systemd env vars |
| `.env` files per app | 0600 | Resolved secrets for containers |
| Docker secret files | 0600 | Individual secret values |
| Compose overrides | 0644 | Caddy labels, network config (no secrets) |

**Deploy directories hold cleartext secrets.** To run containers, herald writes
resolved secret values to per-stack `.env` and Docker secret files (mode 0600)
under `services_dir`. These are unencrypted on disk. Protect `services_dir` and
**exclude it from backups**, or encrypt those backups — anyone who can read a
deploy directory can read that stack's secrets.

**Podman secrets are not encrypted either.** A Quadlet stack's secrets, and the
Hetzner token of the Quadlet Caddy, are stored as Podman secrets with Podman's
default file driver, which keeps the values base64-encoded, not encrypted, under
the herald user's `~/.local/share/containers/storage/secrets/`. Treat that
directory like a deploy directory: protect it and keep it out of backups. Herald
delivers each value on stdin, never on a command line.

## Network Security

### Webhook endpoint

- **HMAC-SHA256 signature verification** on every request (constant-time comparison via `hmac.Equal`)
- **10 MB body size limit** prevents memory exhaustion
- **Failed signatures are rate limited** per client IP: 30/minute with burst of 10. Valid signatures are never limited, so an unsigned flood through Caddy (which every request shares as its client IP) cannot lock GitHub out
- Payload repo names are matched against config (case-insensitive) — unknown repos are ignored
- Webhook payloads cannot trigger arbitrary commands; only configured apps/stacks are deployable
- Git refs from webhooks are validated (no leading `-`, restricted charset) to prevent argument injection
- **Preview environments receive no secrets**, and previews are only triggered by same-repo
  pushes/PRs — a pull request from a fork cannot spin up a preview

### Control socket

- `POST /sync`, which starts a maintenance pass, exists only on the Unix socket `<data_dir>/herald.sock` (mode 0600, owner herald). The HTTP listener has no `/sync`, so nothing Caddy forwards can reach it, also when Caddy runs on the host network and connects from loopback.
- `herald signal` posts to that socket; the bare repo's `post-receive` hook runs it.

### Bare repo pushes

- The operator pushes over SSH **as the herald user**. The installer copies the operator's plain keys from `authorized_keys` into herald's with `restrict` and a forced `git-shell` command: no shell, no forwarding, only git pushes and fetches. Keys with options (`from=`, `expiry-time=`, `command=`) and commented-out keys are not copied, so no limit is lost.
- The repo and its hooks belong to herald, so the hooks run as the user that can already edit them. A push as any other user would run herald-editable hooks as that user, so herald could take over the operator, often root. Git refuses such a push: the installer no longer trusts the repo system-wide with `safe.directory`, and removes that entry from earlier releases.

### Status page

- `GET /` is a **public, unauthenticated** availability page
- It shows only stacks that opt in with `availability.public`: name, up/degraded/down, uptime and day bars
- It carries no domain, repo, ref, commit, preview, webhook or path information; that lives in the CLI (`herald status`, `herald doctor`)
- Error responses never expose Docker internals

### Health endpoint

- `/health` returns only `{"status":"ok"}` — no version, no internal state
- No authentication required (used for monitoring)

## Recommendations

1. **Run herald as a dedicated user**, not root. The `herald` user should only be in the `docker` group, and only on a server that runs Docker.
2. **Back up `/etc/herald/age.key`** to a password manager or offline storage.
3. **Use `herald auth login`** instead of `--github-token` flags (CLI args are visible in process listings).
4. **Use stdin for secrets**: `echo "value" | herald secret set key` instead of `herald secret set key value`.
5. **Review IaC repo changes** — they have root-equivalent trust. Use branch protection and PR reviews.
6. **Keep the herald binary updated** — security fixes are applied via new releases.
7. **Prefer a server without Docker** where its stacks allow it: `runtime: quadlet` on every stack and `server.proxy: quadlet` remove the root-equivalent Docker socket from the herald user.
8. **Seal the master key** with `herald secret seal-key`, after an offline backup of `age.key`.
