# Herald

Your repo. Your server. Herald in between.

Herald is a single-binary deployment daemon for one server. It reacts to GitHub webhooks or a `git push` to the server, deploys stacks as Docker Compose projects or Podman Quadlet units, wires Caddy TLS, resolves encrypted secrets, and keeps the server reproducible from a git repo.

No database. No dashboard. No SSH deploy scripts. `git push` waits for the deploy and prints the result, as text for you and as JSON for your agent.

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/nogo/herald/main/scripts/install.sh | sh
```

Or with wget:

```sh
wget -qO- https://raw.githubusercontent.com/nogo/herald/main/scripts/install.sh | sh
```

Run as root on Linux with systemd and Git. The installer reads answers from your terminal, including when you pipe it into `sh`. Review the plan before you confirm. It downloads Herald, verifies the archive checksum, creates the `herald` user and enables the root helper.

Choose how to manage the server.

- **Local files** is the default. Place `config.yml` in `/etc/herald/repo/` and run `sudo systemctl enable --now herald`.
- **SSH** uses your existing SSH server. Give the installer a path to one public key on the VPS. Verify its fingerprint. Herald initializes the server repo, starts the daemon and prints the Git remote. Push your configuration from your laptop. Run the first deploy manually.
- **GitHub** enables HTTP for webhooks. Follow the setup steps below to authenticate and start Herald.

SSH and local installs disable the daemon's HTTP listener unless you request it. This disables webhooks, health and status endpoints. Omit `server.deploy_domain` in that mode. With HTTP enabled, the daemon listens on all interfaces on port 9483 by default. Review `server.bind` and your firewall.

Choose an installed Docker for Compose only if you accept root-equivalent access. Otherwise use Podman and set `server.proxy: quadlet` for domains. On apt systems the installer can install Podman with your approval. When Podman is present, setup assigns subordinate IDs and enables user services at boot. For Caddy, it lowers the host's unprivileged port threshold to 80 if needed. This affects **all users**.

Run `sudo herald permissions` to inspect installed settings, even before you create a configuration. It checks standard paths. It cannot verify firewall rules, SSH policy or systemd overrides.

### Unattended setup

Use `sh scripts/install.sh --help` to review options. With `--yes`, the installer prints the plan and proceeds without a terminal.

```sh
sudo sh scripts/install.sh --yes --mode ssh --ssh-key /root/deploy.pub --install-podman
sudo sh scripts/install.sh --yes --mode github --with-docker
```

These are separate examples for fresh servers. Add `--http` for webhooks and status on SSH or local installs.

### Upgrading

Run the installer again. Use only `--yes` for unattended upgrades. The installer preserves Docker membership, existing SSH keys and the standard service's HTTP setting. It refreshes units and restarts active services. Review older copies of operator keys in `~herald/.ssh/authorized_keys` separately. Read [docs/migration.md](docs/migration.md) first: it lists what each release changes.

### From source

```sh
git clone https://github.com/nogo/herald.git && cd herald && make
```

## GitHub setup

Docker is optional: compose stacks need it, Quadlet stacks (`runtime: quadlet`) run on Podman alone. A server without Docker sets `server.proxy: quadlet`, so Caddy runs as a rootless Quadlet unit too. `herald init` without a repo suggests that setting when Docker is missing.

```sh
# 1. Choose GitHub and grant Docker access only if you use Compose
curl -fsSL https://raw.githubusercontent.com/nogo/herald/main/scripts/install.sh | sudo sh

# 2. Bootstrap from your server repo (handles auth, secrets, webhooks)
sudo -iu herald herald init myorg/my-server

# 3. Start the daemon (wires Caddy + webhooks on first start)
sudo systemctl enable --now herald

# 4. Set secrets (as root: the helper holds them) and deploy
sudo herald secret set myapp/db_password
sudo -iu herald herald deploy myapp
```

### Uninstall

```sh
# Remove the service and binary. Data, secrets, and deployed stacks are KEPT.
curl -fsSL https://raw.githubusercontent.com/nogo/herald/main/scripts/uninstall.sh | sudo sh

# Full cleanup: also delete the secrets and their age key, the config, the deployed
# stacks and the herald user. Lists what it deletes and asks first.
curl -fsSL https://raw.githubusercontent.com/nogo/herald/main/scripts/uninstall.sh | sudo sh -s -- --purge
```

| Removed | default | `--purge` |
|---|---|---|
| systemd units of the daemon and the helper, binary | ✓ | ✓ |
| `/var/lib/herald` (age key, secrets) | — | ✓ |
| `/etc/herald` (config, server repo) | — | ✓ |
| Quadlet units and native services (stopped first) | — | ✓ |
| `/opt/deploy` (deployed stacks) | — | ✓ |
| `herald` system user | — | ✓ |

`--purge` is irreversible — the age key is deleted, so encrypted secrets can't be recovered. It asks for confirmation first; add `--yes` to skip the prompt in automation. Neither mode touches Docker: running `herald-*` containers and their volumes are left in place (the script prints how to remove them). `--purge` also keeps Podman's volumes and secrets, the stack users `herald-<stack>` and the `herald` user's home, which holds the Quadlet Caddy's unit. Without `--purge`, Quadlet stacks run on, but do not start again after a reboot: nothing restores their egress firewall.

After setup, the intended workflow is git-driven:

```text
push app repo      -> Herald deploys matching stack
push server repo   -> Herald reloads config and deploys the opted-in stacks it changed
```

## Config

Each server has its own repo with a `config.yml`:

```yaml
server:
  name: srv1
  deploy_domain: deploy.example.com
  services_dir: /opt/deploy
  port: 9483
  acme_email: ops@example.com

stacks:
  myapp:
    repo: myorg/myapp
    branch: main
    domain: myapp.example.com
    tag_pattern: "v[0-9]*"           # also deploy on matching tag push
    config: stacks/myapp/config.env  # non-secret env vars, committed to server repo
    secrets:
      - key: myapp/db_password
        target: db_password
        type: docker-secret
        generate: alphanumeric       # auto-generated on first deploy

  myapp-pinned:
    repo: myorg/myapp
    tag: v2.1.0                      # deploy exact tag; pushing a new one here releases it
    auto_deploy: true
    domain: stable.example.com

  nextcloud:
    path: stacks/nextcloud
    domain: cloud.example.com
    auto_deploy: false
    update: stacks/nextcloud/update.sh

  mail:
    path: stacks/mail                # .container / .volume Quadlet files
    runtime: quadlet                 # Podman under systemd, as the stack's own user
    secrets:
      - key: mail/admin_password
        target: admin_password       # podman secret "mail.admin_password"
        generate: alphanumeric
```

Each stack has a domain, secrets, and a source — a GitHub repo (`repo:`), a directory in the server repo (`path:`) or, for a native stack, a released binary (`native:`). A stack runs as a Docker Compose project (the default), with `runtime: quadlet` as Podman Quadlet units under its own user, or with `runtime: native` as one binary in a systemd sandbox. One server repo may mix all three. A Quadlet stack's domain is optional: a mail server that terminates its own TLS needs no Caddy, and a server where nothing has a domain runs no Caddy at all.

See [docs/config.md](docs/config.md) for the full configuration reference.

## How it works

```
GitHub app push    → webhook → herald → git pull/build → docker compose up → live
GitHub server push → webhook → herald → reload config → changed stacks deploy
Quadlet stack      → herald deploy → root helper → stack user, podman secrets, units → restart
Native stack       → herald deploy → download, check SHA-256 → root helper → sandboxed service
```

Herald registers webhooks on your app repos and on the server repo via the GitHub API. When you push app code, Herald pulls, builds, and deploys the matching stack. When you push server config, Herald pulls the server repo, reloads config, and deploys the stacks with `auto_deploy: true` that the push changed: a new image in a compose file, or a new `tag:` in `config.yml`. Caddy provisions TLS certificates automatically.

Everything Herald manages is a stack: a Docker Compose project, a set of Quadlet units or a native service, with secrets, a source and usually a domain.

The first deploy of a stack is always yours: `herald deploy <stack>` on the server. After that, pushes deploy it. Herald checks everything it can while the old version still runs: the entry, the secrets, the files, and that every image can be pulled or built. A mistake in one entry blocks only that stack. A `config.yml` that is not YAML or has an invalid `server:` section stops every deploy; `herald init` without a repo installs a `pre-receive` hook that rejects such a push before it lands. [docs/deploy.md](docs/deploy.md) describes each flow.

### What a push answers

A push waits for its deploys and says what became of them. To a bare repo on the server, `git push` prints the receipt:

```text
remote: herald: failure 55ebcfe
remote:   wiki: deployed, now running
remote:   shop: blocked at Pull images: exit status 1
remote:     no such image: registry.example.com/shop:v9
remote: herald-receipt: {"commit":"55ebcfe…","outcome":"failure","message":"shop: blocked at …","stacks":[…]}
```

The last line is the same receipt as JSON, for a script or an agent. `git push` itself exits 0 even when a deploy failed, because the commits have landed, so read `outcome`:

| Field | Meaning |
|---|---|
| `commit` | the server-repo commit now applied |
| `outcome` | `success`, `failure`, or `pending` when a deploy outlasted the 30-minute wait |
| `message` | the first failure, or what was deployed |
| `routes` | what is wrong with each route that cannot be used |
| `stacks[].outcome` | `deployed`, `blocked` (a check failed, the old version still runs), `failed` (the deploy failed, the app may be down), `needs deploy` (nothing is wrong, but a person has to start it), `deploying` |
| `stacks[].step` | the step a blocked or failed deploy stopped in, such as `Pull images` or `Compose up` |
| `stacks[].version` | the commit, tag or SHA-256 of this deploy |
| `stacks[].state` | the containers or services right after the deploy: `running`, `degraded`, `stopped` |
| `stacks[].message` | the error, or the command that helps |

`deployed` means that the app was still running 10 seconds after its start. An app that crashes a minute later still shows `running` here, so check it with a request.

On GitHub the same outcome is the commit status `herald/<server name>` on the server-repo commit, and `herald/<server name>/<stack>` on the app-repo commit that started a deploy: pending, then ✓ or ✗. An app repo can be public, so its status names the step and leaves the error on the server, in `herald status`.

The bare repo's `post-receive` hook gets the receipt from `herald sync`, which you can also run by hand as the herald user. It asks the daemon over its control socket, `<data-dir>/herald.sock`, which only the herald user can open, and exits 1 when the push failed. Interrupting it does not stop the deploys. With only path stacks and a non-GitHub server repo, no GitHub token or webhook secret is needed.

The sync route exists only on the control socket. The HTTP listener, which
Caddy exposes to the internet, has no `/sync`.

## Commands

Run `herald` on its own to see where setup stands and the command to run next.

**Daemon**
```
herald serve                Start webhook listener (runs as the systemd service)
herald sync                 Pull the server repo, deploy what changed, print the receipt
herald status               What needs action, with the fix, then every stack (--json)
```

Install and removal are handled by `install.sh` / `uninstall.sh` (systemd is a one-time, root-only operation, not a herald subcommand).

**Stacks**
```
herald deploy <stack>       Deploy a stack
herald deploy --all         Deploy all stacks
herald down <stack>         Stop and remove a stack's containers (Quadlet: stop and uninstall its units)
```

**Secrets**
```
herald secret set <key>     Set a secret (interactive prompt; run with sudo)
herald secret list          List secret keys
herald helper seal-key      Seal the helper's age key with systemd-creds (bound to this machine)
herald helper pin <stack>   Let only root deploy a stack (unpin to undo)
herald helper migrate       Move a pre-helper store into the helper (install.sh runs it)
```

**Infrastructure**
```
herald caddy start|stop     Manage reverse proxy
herald webhooks sync        Register missing GitHub webhooks, remove stale ones
```

**Auth**
```
herald auth login           Authenticate with GitHub
herald auth status          Show authentication status
herald version              Print version
```

## GitHub Auth

```sh
# Interactive device flow (recommended)
herald auth login --client-id <client-id>

# Personal access token: read it hidden, so it stays out of the shell history and process list
read -rsp 'Token: ' GITHUB_TOKEN && export GITHUB_TOKEN
herald init myorg/srv

# Check status
herald auth status
```

Token is stored encrypted. All subsequent commands use it automatically.

To create a GitHub OAuth App: [github.com/settings/applications/new](https://github.com/settings/applications/new) -- set "Enable Device Flow", callback URL `http://localhost`.

## Security

See [SECURITY.md](SECURITY.md) for the full security model. Key points:

- A root helper holds the secrets, encrypted with [age](https://age-encryption.org/); its key can be sealed to the machine (`sudo herald helper seal-key`). The network-facing daemon never sees a stack's secret, except on a server with Docker
- Quadlet stacks run as their own Unix user behind an egress firewall; native stacks run as a `DynamicUser` systemd sandbox; both are capped in memory and tasks (`limits`)
- Without Docker (`server.proxy: quadlet`, no compose stacks), the network-facing daemon is not root-equivalent; the root helper checks what it asks for
- GitHub tokens never in URLs, process args, or logs
- Git hooks disabled on all operations; webhook git refs validated
- Webhook HMAC-SHA256 + per-IP rate limiting
- Systemd hardening (NoNewPrivileges, ProtectSystem, kernel/namespace restrictions)
- Per-app Docker network isolation (only the front service joins Caddy)

The web surface is a single public availability page: it shows only the up/degraded/down state of stacks that opted in with `availability.public`, plus an overall status and last-checked time. No domains, refs, secrets, webhooks, or paths. Operational detail is admin-only and lives in the CLI (`herald status`).

## Comparison

As of December 2026, from least to most moving parts:

| | Runs | Database | Panel | Config lives in | Deploys on | TLS |
|---|---|---|---|---|---|---|
| **Herald** | **Compose, Podman, binaries** | **None** | **No** | A server repo | git push, webhook | Caddy |
| [doco-cd](https://github.com/kimdre/doco-cd) | Compose, Swarm | None | No | YAML in each repo | Webhook, polling | Bring your own |
| [Single Server](https://singleserver.com) | Docker | None | No | YAML on the server | GitHub push | Cloudflare |
| [Materia](https://github.com/stryan/materia) | Podman Quadlet | None | No | A server repo | Timer | Bring your own |
| [orches](https://github.com/orches-team/orches) | Podman Quadlet, systemd | None | No | A server repo | Polling | Bring your own |
| [Kamal](https://kamal-deploy.org) | Docker | None | No | YAML in the app repo | CLI over SSH | kamal-proxy |
| [Dokku](https://dokku.com) | Docker | None | No | CLI commands | git push | Plugin |
| [Haloy](https://haloy.dev) | Docker | SQLite | No | YAML in the app repo | CLI | Built in |
| [Uncloud](https://github.com/psviderski/uncloud) | Compose, many servers | Distributed SQLite | No | Compose files, CLI | CLI over SSH | Caddy |
| [Komodo](https://komo.do) | Compose, many servers | MongoDB or FerretDB | Yes | Web UI, TOML sync | Webhook, polling | Bring your own |
| [Levelrail](https://github.com/glincker/levelrail) | Docker or Podman | SQLite | Yes | Web UI, CLI | git push | Built in |
| [Dokploy](https://dokploy.com) | Docker, Compose | PostgreSQL | Yes | Web UI | Webhook | Traefik |
| [Coolify](https://coolify.io) | Docker, Compose | PostgreSQL + Redis | Yes | Web UI | Webhook | Traefik or Caddy |
| [Openship](https://openship.io) | Docker, Compose | PostgreSQL + Redis | Yes | Web UI, JSON in the app repo | Webhook, CLI | OpenResty |

**Which one fits you?**

- **You want a dashboard, one-click apps, managed databases or a team login:** Coolify, Dokploy, Openship or Levelrail. They do far more than Herald, and they run far more on your server.
- **You have several servers:** Uncloud, Komodo or Kamal. Materia does it for Podman.
- **You use GitLab or Gitea, or already run your own reverse proxy:** doco-cd.
- **Every app is a Dockerfile, and Cloudflare and Tailscale are fine:** Single Server.
- **Your one server mixes things:** Herald. A compose file you found, a third-party app you want to lock away, a Go binary of your own. They share one repo, one way to deploy and one answer, and you can move an app from Docker to Podman without touching the others.

**What Herald does not do:** zero-downtime deploys, automatic rollback (`git revert` and push instead), backups, log viewing, more than one server, forges other than GitHub.

**With an agent.** Coolify, Dokploy, Openship, Levelrail and doco-cd bring an MCP server, so an agent gets its own access and a set of tools. Herald has none. The agent pushes, and reads what the push answers. What it can reach is what the repo describes: on a server without Docker that is every stack you have not pinned, and never root. On a server with Docker a push to the server repo is as good as root, with or without an agent.

### Herald and doco-cd

doco-cd is the closest neighbour: also one daemon, also no database, also compose files from git, also an answer when a deploy ends. It does more: GitLab, Gitea and other forges, Docker Swarm, several hosts, polling and sync windows, notifications, Prometheus metrics, a REST API, and secrets from external providers or SOPS.

Herald covers the whole path from push to a live HTTPS URL, from one `config.yml`:

- **Routing and TLS.** A domain is one line; Caddy gets the certificate. doco-cd leaves the reverse proxy to you.
- **Podman and native binaries.** A stack can run as Podman Quadlet units, ordered on host units such as a mount, or as a binary in a systemd sandbox, each as its own user.
- **Generated secrets.** `generate:` creates a password on first deploy and keeps it age-encrypted on the server. Nobody types or sees it.
- **Webhooks registered for you.** Herald creates and prunes them through the GitHub API.
- **Guidance.** A bare `herald` says where setup stands and what to run next; `herald status` prints the fix.

If you already run your own proxy and certificates and want more forges or hosts, doco-cd is the better fit.

## Architecture

```
/etc/herald/                  herald data (owner herald)
  herald.sock                 control socket: herald sync
  routes.json                 the routes in use
  server.git/                 bare server repo (without GitHub)
  repo/                       cloned server repo
    config.yml
    stacks/<name>/            compose files, config, update scripts

/opt/deploy/                  deployments
  <name>/                     per-stack runtime state
    repo/                     cloned stack repo or link into the server repo
    .env                      generated: config base + env secrets
    record.json               what Herald did: approval, deployed version, last attempt
    secrets/<name>            docker secret files
    compose.override.yml      generated by herald
    next/                     the version being checked, only during a deploy
  caddy/                      caddy-docker-proxy, or the Caddyfile of the Quadlet Caddy

/var/lib/herald/              root helper (root only)
  age.key                     encryption key (BACK THIS UP)
  age.key.cred                the key sealed with systemd-creds (after seal-key)
  secrets.age                 encrypted secrets
  creds/<stack>/              native stacks' credentials, sealed for this machine
  egress.json, pinned         firewall exceptions, pinned stacks

/etc/containers/systemd/herald/<stack>/   a Quadlet stack's units, root-owned
/etc/systemd/system/herald-<stack>.service   a native stack's service
/usr/local/lib/herald/native/<stack>/  a native stack's binaries
/run/herald/helper.sock       the helper's socket (root and herald)

~herald/.config/containers/systemd/
  herald-caddy/               Caddy's Quadlet unit (server.proxy: quadlet)
```

## Why port 9483?

```
Herald:      H≈9  E≈4  R≈8  A≈3  →  9483
```

Derived from letter shapes. Unregistered, above 1024.

## License

[Apache-2.0](LICENSE)
