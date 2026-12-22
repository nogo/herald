# Project

## Goal

Your repo. Your server. Herald in between.

Herald lets you and your agents run apps on your own server with `git push`: on Docker Compose, on Podman or as a plain binary, with no database.

It is built for its author's servers first and is open to anyone with the same problem. A feature needs a server that uses it; "others have it" is not a reason.

One server repo describes everything that runs. A push to it, or to an app repo, deploys what changed and answers with the result. Herald handles the glue between git, the runtime, Caddy TLS, encrypted secrets and operational status.

Without GitHub, the server repo is a bare repo on the server itself (`herald init` with no argument). The operator's `git push` over SSH is the deploy path; no GitHub token or `deploy_domain` is needed.

## Outcome

A single binary that runs on one server, as a daemon and a root helper, and reacts to pushes. Push app code, and the matching stack deploys. Push server config, and Herald pulls the server repo, reloads config, keeps webhooks and Caddy wiring current, and deploys the changed stacks that opted into auto-deploy. The push says whether that worked. Secrets are encrypted. TLS is automatic. The server is reproducible from one repo. Stacks run on Docker Compose, on Podman under systemd or as sandboxed binaries, side by side, and move from one to another one at a time; a server without compose stacks needs no Docker.

Herald manages **stacks** — compose projects, Quadlet units or native services, with secrets, a source and usually a domain — and **routes** from the server's Caddy to services on its network. Whether a stack is your app from GitHub or Nextcloud from your server repo, it's the same concept, same config, same deploy command. A route deploys nothing: it gives a domain on this server to a service that runs on another machine.

## Value Proposition

Herald's value is the wiring you'd never want to do by hand:

1. **Git-to-production pipeline** — A push pulls code, builds, deploys and reports back. No CI/CD service needed. No SSH-based deploy scripts.

2. **Server repo automation** — The server repo is also webhook-driven. Changing `config.yml` should not require SSHing into the box to refresh deployment wiring.

3. **Config-as-code without Terraform semantics** — One `config.yml` per server, versioned in git. No database, no web UI state, no provider graph, no remote state. The repo describes what should run on this server; Herald operates it.

4. **Secrets management** — Age-encrypted at rest, auto-generated on first deploy, resolved at deploy time into env files and Docker secrets, or Podman secrets for Quadlet stacks. The master key can be sealed to the machine with systemd-creds. No external vault needed for single-server setups.

5. **Automatic TLS** — Caddy provisions certificates for every domain declared in config. Adding a domain is one line in YAML.

6. **Private operations, public availability** — Detailed status and diagnosis are for the admin. Public badges/status pages should expose only whether opted-in services are up, degraded, or down.

7. **Same repo, N deploys** — One GitHub repo can be deployed multiple times under different names, branches, tags, or domains. No other self-hosted tool does this cleanly.

Herald is **not** a Docker Compose wrapper. If the user is running `herald` commands that they could run with `docker compose` directly, herald is failing at its job. Every command should do something the user can't trivially do themselves.

## Constraints

### Single binary, no database
Herald stores state in files and git repos. No PostgreSQL, no Redis, no SQLite. Config lives in a git repo. Secrets live in an age-encrypted file. Runtime state is the filesystem, Docker, and systemd.

### One server
Herald deploys to one server. Its Caddy may route to services on other machines of the network. Multi-server orchestration is out of scope. If you need that, use Kubernetes or Nomad.

### GitHub-native

Herald runs in one of two modes, chosen by `herald init`:

- **GitHub** (`herald init owner/repo`): GitHub is the event source. Webhook integration is GitHub-specific (HMAC-SHA256 signatures, GitHub event payloads, GitHub OAuth device flow). Requires `server.deploy_domain`. After each push, Herald sets a commit status on the pushed commit: pending while it deploys, then ✓, or ✗ with the reason.
- **Bare repo** (`herald init`): the server repo is `<data_dir>/server.git`, cloned to `<data_dir>/repo`. A `pre-receive` hook rejects a push the daemon would refuse — a file that is not YAML, or an invalid `server:` section — so the error appears in the pusher's terminal; a `post-receive` hook runs `herald sync`, which waits for the deploys and prints their result there too. The operator pushes over SSH as the herald user, with a key restricted to `git-shell`, so the hooks run as herald, the user that owns them. Pushing is root-equivalent through Docker on a server that runs Docker, and reaches every unpinned stack on one that does not, so that SSH key is the only access control. `repo:` stacks still clone from GitHub.

Other forges (Gitea, GitLab) are possible later, but not until these two are excellent.

### Three runtimes, one promise
Each runtime has its place, and none is the way to be:

- **Compose** (the default) runs any app that ships a compose file.
- **Quadlet** (`runtime: quadlet`) runs third-party apps you do not trust: Podman units under systemd, as the stack's own user, without capabilities and behind an egress firewall.
- **Native** (`runtime: native`) runs your own single-binary apps in a systemd sandbox, with no container.

Deploying, the result of a push, `status` and `down` work the same on all three. Herald generates compose overrides and runs `docker compose up`, or installs units and restarts their services. It does not manage containers directly, so it inherits each runtime's capabilities and limitations. A server needs only the runtimes its stacks use. A fourth runtime needs a stack that none of these can run.

### Caddy as reverse proxy
TLS and routing are delegated to Caddy. With `server.proxy: docker` (the default) it runs as caddy-docker-proxy and herald generates container labels. With `server.proxy: quadlet` it runs as a rootless Quadlet unit and herald writes its Caddyfile. Either way, Caddy does the work, and no Caddy runs when nothing has a domain.

## Non-Goals

- **Dashboard or web UI.** Config is YAML in git, and a push answers for itself. The public availability page is the one page Herald serves.
- **MCP server or API for agents.** An agent already speaks git and a shell. Herald's part is an answer it can read.
- **App marketplace or templates.** Herald deploys your compose files, not curated images.
- **Multi-server coordination.** One herald per server.
- **Replacing CI/CD.** Herald builds via `docker compose build`. If you need test pipelines, use GitHub Actions and deploy on success.
- **Wrapping Docker Compose commands.** Commands like `logs` and `exec` that add no herald-specific logic should not exist. Teach the naming convention (`herald-<name>`) instead.
- **Terraform/OpenTofu-style planning or state.** Herald operates one server from a repo. It does not provide providers, resource graphs, imports, or remote state.
- **Generic monitoring platform.** Public availability history is in: opted-in stacks show their up/degraded/down state and 90 days of it on the public page. Detailed monitoring, incidents, alerting, and subscriptions are out of scope.

## Design Principles

### One interface for people and agents
Git and the `herald` command are the whole interface. What they answer reads as text for a person and as JSON for a program, says what to do next, and never needs the server's log to find out whether something worked. An agent needs no key of its own beyond push access, and that is its limit too: it can release what the repo describes, and pinned stacks wait for root.

### One entity type: the stack
Everything herald deploys is a stack. A stack has a domain, secrets, and a source — a GitHub repo (`repo:`), a directory in the server repo (`path:`) or a released binary (`native:`). One config section (`stacks:`), one deploy command (`herald deploy`), one code path. No "apps vs services" distinction.

A route is not a second kind of stack. It has a domain and an upstream, and nothing to deploy, so it has its own section (`routes:`) and no deploy command.

### Herald owns the wiring, not the runtime
Herald's job ends after `docker compose up` succeeds, or after a Quadlet stack's services restart. It does not monitor containers, restart crashed services, or collect logs. Docker and compose, or systemd and Podman, own the runtime. Herald owns the path from "config changed" to "containers running."

### Events over polling
GitHub webhooks are the primary automation path. App repo pushes deploy apps. Server repo pushes update deployment wiring. Polling is a fallback for recovery or future non-GitHub setups, not the product model.

### Public availability, private operations
Operational detail belongs behind authentication: repos, branches, deployed refs, webhook state, paths, and secret key names are admin data. Public availability should be minimal and opt-in: up, degraded, down, or unknown.

### Minimal command surface
Every command must do something only herald can do. If `docker compose` can do it with a project name, herald shouldn't wrap it. The test: "would removing this command force the user to write a script?" If no, cut it.

### Config is the source of truth
The server repo's `config.yml` is the single source of truth for what runs on the server. Herald derives everything else: compose overrides, env files, caddy labels, webhook registrations. Nothing is configured imperatively.
