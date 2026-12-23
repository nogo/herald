# Architecture

## Core Idea

Herald is a git-to-production bridge for self-hosters. You declare what runs on your server in one YAML file. Herald handles everything between a config change and a live site with TLS.

The user thinks in terms of "things with domains," not Docker projects, compose files, or container orchestration. A stack runs on one of three runtimes: a Docker Compose project (the default), Podman Quadlet units run by rootful Podman as the stack's own Unix user (`runtime: quadlet`), or a released binary as a sandboxed systemd service (`runtime: native`). One server repo may mix them, and a server needs only the runtimes its stacks use.

Herald is two processes. The daemon (`herald serve`, user `herald`) faces the network and decides what to deploy. The root helper (`herald helper serve`) holds the secret store and does every step that needs root or another user. They talk over `/run/herald/helper.sock`; the helper checks each call against the caller's uid. See [security.md](security.md).

## Domain Model

One entity: the **stack**. A stack is anything herald deploys — your app from GitHub, a Nextcloud instance from your server repo. The only difference is where the source lives and what triggers a deploy.

```yaml
stacks:
  myapp:
    repo: myorg/myapp            # source: GitHub
    branch: main
    domain: myapp.example.com

  nextcloud:
    path: stacks/nextcloud       # source: server repo directory
    domain: cloud.example.com
```

`repo:` and `path:` are mutually exclusive. That field is the only fork in the deploy pipeline. Everything downstream — secrets, env, override generation, compose up, caddy labels — is one code path.

## Deploy Pipeline

[deploy.md](deploy.md) defines the terms and the flow. Every trigger builds a `deployer.Request` and every deploy runs through `Deployer.Deploy`, in two phases:

| Phase | Compose | Quadlet | Native | An error is |
|---|---|---|---|---|
| Check | quick checks, then source, `.env` and override in `next/`, pull, build | quick checks, then Quadlet's dry run; the helper checks the units and pulls | quick checks, then download, SHA-256, find the binary | `blocked` |
| Deploy | place files, compose up, `update:` hook | link the source; the helper installs secrets and units and restarts | the helper installs binary, credentials and unit and restarts | `failed` |
| Look | still running 10 seconds later | the same | the same | `failed` |

A runtime's check returns the function that deploys what it checked, so nothing can be deployed that was not checked. Each step writes the stack's record before it starts.

- **Compose** prepares the new version completely in `<stack>/next/`. A repo stack's commit is cloned there. Images are pulled and built there under the same project name. The live clone then gets the files of that commit and its `.git`; git runs with the new clone's configuration, because a container may have changed the live one's. It is never swapped for another directory, because a container keeps the directory it mounted.
- **Quadlet** (path stacks only) sends the unit contents to the helper twice: once to check them and pull the images, outside the helper's lock, and once to apply them. The helper checks both times. It renders the units with the stack user's uid and gid, no capabilities, no user namespace and the stack's slice, applies the egress firewall and the limits, stores each secret as root's Podman secret `<stack>.<target>`, swaps the root-owned units and restarts the stack. systemd owns the runtime, including ordering on host units.
- **Native** streams the binary to the helper, which stores it root-owned under its own SHA-256, seals each secret with `systemd-creds` for this machine, and writes and restarts `herald-<stack>.service` (DynamicUser, sandbox, address allow list).

The daemon gets a compose stack's secret values from the helper only when the herald user is in the `docker` group, which is root-equivalent anyway. For the other runtimes it handles names only.

One deploy per stack runs at a time: a queue in the daemon, and a `flock` on `<stack>/deploy.lock` between the daemon and a command. The kernel drops the lock with the process, so an attempt without an end and without a lock was interrupted.

## Domain Map

### Core — what only herald knows

**`config`** — The domain model. Defines stacks, secrets, routes, server identity. Innermost package, no outward imports. This is the language of herald.

**`deployer`** — The single deploy orchestrator. Owns the pipeline above. Source resolution is a strategy fork within one `Deploy()` function, not separate packages. Handles deploy serialization. Owns a deployment's on-disk layout and compose project name (`Instance`), its record (`Record`), how a stack compares with it (`Compare`) and the orphans: other packages ask it instead of joining paths or `herald-` prefixes themselves.

**`webhook`** — Translates GitHub events into deploy intents. Matches repo+branch+tag to stacks, verifies HMAC signatures. Herald-specific matching logic that no external tool provides.

**`maintenance`** — The one sync behind `herald sync`, daemon startup and server pushes: pull, read the config, ensure Caddy, reconcile webhooks, compare every stack with its record and hand the new and changed ones to the deployer. Turns the results into the receipt.

### Supporting — enables core, swappable

**`compose`** — Override generation and Docker Compose types (`Override`, `ServiceOverride`, `SecretFileDef`). Knows the compose file format. Does not know about stacks or deploy policy. Swappable if herald ever supports another container runtime.

**`caddy`** — Reverse proxy lifecycle, in one of two modes chosen by `server.proxy`. `docker` (the default) runs caddy-docker-proxy, which routes compose stacks by container labels. `quadlet` runs a rootless Quadlet unit, `herald-caddy`, on the host network from a Caddyfile herald writes; it serves no compose stacks. The mode is a server setting, never derived from the stacks, because a switch starts Caddy with an empty certificate store. No Caddy runs when nothing has a domain. Swappable for Traefik or nginx without changing the deploy model.

**`secrets`** — Age-encrypted key-value store with auto-generation. Handles encrypt/decrypt, atomic writes, file locking. A `Store` is local (the helper's, or a pre-helper server's) or remote: every call then goes to the helper. Does not know about deploy pipelines.

**`helper`** — The root half. Serves the store with a per-caller policy, creates Quadlet stack users, checks and installs their units and Podman secrets, keeps their nftables egress table, installs native services with sealed credentials, and holds the pins. Takes values, never paths; writes every unit itself, a Quadlet unit only after parsing it against a key allow-list (`quadlet.go`). `Client` is the daemon's side of the runtime operations; the deployer sees it through its own `QuadletRuntime` and `NativeRuntime` interfaces.

**`github`** — GitHub API client for webhook CRUD and OAuth device flow. Isolated from core domain.

**`init`** — Bootstrap orchestration. Clones server repo, sets up secrets, starts caddy, registers webhooks. Procedural, runs once.

**`status`** / **`web`** — Read-side observability. Collects state from Docker, git, and config into a unified view. No write-side effects. `status` owns what "running" means for a compose project.

**`doctor`** — The live, read-only checks behind `herald status`, with a fix for every failing one.

### Generic — could be libraries

**`runner`** — Command execution with stream capture.

**`systemd`** — Commands against the herald user's own systemd manager (`UserCommand` sets `XDG_RUNTIME_DIR`, which a system service lacks) and the user's Quadlet directory. Only the Quadlet Caddy and doctor's linger check run there now; Quadlet stacks run in their own users' managers, which only the helper reaches.

**`sockhttp`** — JSON calls over HTTP on a Unix socket: the transport between daemon, CLI and helper.

**`git`** — Authenticated git operations. Credential helper injection. No herald concepts.

**`ui`** — Step-based progress output (TTY and nop implementations).

## Dependency Graph

```
                    ┌─────────┐
                    │ config  │
                    └────┬────┘
                         │
          ┌──────────────┼──────────────┐
          │              │              │
     ┌────▼────┐   ┌─────▼─────┐  ┌────▼────┐
     │ secrets │   │  compose  │  │   git   │
     └────┬────┘   └─────┬─────┘  └────┬────┘
          │              │              │
     ┌────▼──────────────▼──────────────▼────┐
     │             deployer                  │
     └────┬──────────────┬──────────────┬────┘
          │              │              │
     ┌────▼────┐   ┌─────▼─────┐  ┌────▼────┐
     │  caddy  │   │  runner   │  │   ui    │
     └─────────┘   └───────────┘  └─────────┘

     webhook dispatches to deployer
     deployer reaches the helper (helper.Client, through sockhttp) for Quadlet and native stacks
     caddy reaches the herald user's systemd manager through systemd
```

One orchestrator. Supporting packages are leaves. No circular dependencies.

## Command Surface

Commands exist only when herald adds value beyond `docker compose`:

| Command | Value |
|---------|-------|
| `herald serve` | Webhook daemon — the core product |
| `herald deploy <stack>` | Check and deploy; the first time also the approval |
| `herald deploy --all` | Reproduce entire server from config |
| `herald down <stack>` | Stop a stack of any runtime, or an orphan, and take the approval back |
| `herald status` | What needs action and how to fix it, across all stacks |
| `herald secret set/list` | Encrypted store, held by the helper |
| `herald helper seal-key/pin/unpin/migrate` | Root-side administration of the helper |
| `herald init/install/auth` | One-time setup |
| `herald sync` | Have the daemon pull the server repo and deploy what changed; prints the receipt |

Not included: `logs`, `exec`, or anything that's just `docker compose <cmd>` with a project name lookup. Herald's naming convention (`herald-<name>`) is documented in `status` output.

## File Layout

```
/etc/herald/                  herald data (owner herald)
  herald.sock                 control socket (POST /sync from herald sync)
  routes.json                 the routes in use, for when an entry breaks
  server.git/                 bare server repo, when there is no GitHub
  repo/                       cloned server repo
    config.yml                server configuration
    stacks/<name>/            compose files, update scripts, config

/opt/deploy/<name>/           per-stack runtime state
  repo/                       cloned GitHub repo, or link into the server repo
  .env                        generated: config base merged with secrets
  secrets/<name>              docker secret files
  compose.override.yml        generated: caddy labels, networks, secret mounts
  record.json                 approval, deployed version and last attempt, see deploy.md
  deploy.lock                 held while a deploy of the stack runs
  next/                       the version being checked, only during a deploy

/opt/deploy/caddy/            caddy-docker-proxy, or the Caddyfile (and DNS-01 Dockerfile) of the Quadlet Caddy

~herald/.config/containers/systemd/
  herald-caddy/               Caddy's Quadlet unit with server.proxy: quadlet

/var/lib/herald/              the helper's (root only)
  age.key, age.key.cred       master key, plain or sealed with systemd-creds
  secrets.age                 encrypted secrets store
  creds/<stack>/<name>.cred   native stacks' credentials, sealed for this machine
  egress.json                 each Quadlet stack's bridges and firewall exceptions
  pinned                      stacks only root may deploy

/etc/containers/systemd/herald/<stack>/   a Quadlet stack's units, root-owned, as the helper rendered them
/var/lib/containers/storage/   root's Podman storage: every Quadlet stack's images, volumes and secrets
/etc/systemd/system/herald-<stack>.service   a native stack's service
/usr/local/lib/herald/native/<stack>/<sha256>   a native stack's binaries
```

Flat deploy directory. No `apps/` vs `services/` split — all stacks are peers.
