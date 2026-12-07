# Architecture

## Core Idea

Herald is a git-to-production bridge for self-hosters. You declare what runs on your server in one YAML file. Herald handles everything between a config change and a live site with TLS.

The user thinks in terms of "things with domains," not Docker projects, compose files, or container orchestration. A stack runs on one of three runtimes: a Docker Compose project (the default), Podman Quadlet units run by rootful Podman as the stack's own Unix user (`runtime: quadlet`), or a released binary as a sandboxed systemd service (`runtime: native`). One server repo may mix them, and a server needs only the runtimes its stacks use.

Herald is two processes. The daemon (`herald serve`, user `herald`) faces the network and decides what to deploy. The root helper (`herald helper serve`) holds the secret store and does every step that needs root or another user. They talk over `/run/herald/helper.sock`; the helper checks each call against the caller's uid. See [security.md](security.md).

## Domain Model

One entity: the **stack**. A stack is anything herald deploys — your app from GitHub, a Nextcloud instance from your IaC repo, a preview environment for a feature branch. The only difference is where the source lives and what triggers a deploy.

```yaml
stacks:
  myapp:
    repo: myorg/myapp            # source: GitHub
    branch: main
    domain: myapp.example.com

  nextcloud:
    path: stacks/nextcloud       # source: IaC repo directory
    domain: cloud.example.com
```

`repo:` and `path:` are mutually exclusive. That field is the only fork in the deploy pipeline. Everything downstream — secrets, env, override generation, compose up, caddy labels — is one code path.

## Deploy Pipeline

Every deploy, regardless of source, follows the same stages:

```
                                         ┌→ secrets → env + override → compose up             (compose)
resolve source → preflight ──────────────┼→ check + stage → helper: user, firewall, secrets, units, restart   (quadlet)
(native: none)                           └→ download + verify → helper: binary, credentials, unit, restart  (native)
```

1. **Resolve source** — Clone/fetch from GitHub (`repo:`) or symlink from IaC repo (`path:`). A native stack has no source tree: its release is the source.
2. **Preflight** — Verify required secrets exist (names only: the helper answers without values). Fail fast with actionable error.

A compose stack continues in the daemon:

3. **Secrets** — Resolve secret refs from the store. Auto-generate any with `generate:` set. Split into env vars and Docker secret files. The helper hands the daemon these values only when the herald user is in the `docker` group, which is root-equivalent anyway.
4. **Env + Override** — Merge config file base with resolved secrets into `.env`. Generate `compose.override.yml` with caddy labels, network isolation, secret mounts, and env file references.
5. **Compose up** — `docker compose up -d --build --remove-orphans`. Herald's job ends here.

A Quadlet stack (path stacks only) forks after preflight. It writes no `.env` and no override:

3. **Check** — every Quadlet file is a `.container`, `.network` or `.volume` named `<stack>` or `<stack>-*`, every `.container` has an `[Install]` section, Quadlet's own dry run over a staged copy accepts the files, and the helper's unit checks (`helper.CheckQuadlet`) pass. A rejected file fails the deploy before anything changes.
4. **Apply** — the daemon sends the unit contents, secret references and `allow_private` to the helper. The helper checks the units again and renders them with the stack user's uid and gid, no capabilities, no user namespace and the stack's slice. It creates `herald-<stack>` on first deploy (a system user without home), applies the egress firewall on the stack's bridges, caps the slice, stores each secret as root's Podman secret `<stack>.<target>`, swaps the root-owned units in `/etc/containers/systemd/herald/<stack>/`, stops removed services, reloads systemd and restarts the stack. Herald's job ends here; systemd owns the runtime, including ordering on host units (`Requires=`, `BindsTo=`).

A native stack forks after preflight too:

3. **Download** — the release from `native.url` into the deploy directory, checked against `native.sha256`, reused while the pin stays.
4. **Apply** — the daemon streams the binary to the helper, which stores it root-owned under its own SHA-256, seals each secret with `systemd-creds` for this machine, writes `herald-<stack>.service` (DynamicUser, sandbox, address allow list) and restarts it.

Preview environments are the same pipeline with an ephemeral lifecycle: deploy on branch push, teardown on merge/delete.

Post-deploy hooks (`update:`) run after compose up for stacks that need custom migration or restart logic.

## Domain Map

### Core — what only herald knows

**`config`** — The domain model. Defines stacks, secrets, previews, server identity. Innermost package, no outward imports. This is the language of herald.

**`deployer`** — The single deploy orchestrator. Owns the pipeline above. Source resolution is a strategy fork within one `Deploy()` function, not separate packages. Handles deploy serialization (per-stack locking, drop excess). Owns a deployment's on-disk layout, compose project name and deploy stamps (`Instance`): other packages ask it instead of joining paths or `herald-` prefixes themselves.

**`webhook`** — Translates GitHub events into deploy intents. Matches repo+branch+tag to stacks, routes preview events, verifies HMAC signatures. Herald-specific matching logic that no external tool provides.

**`preview`** — Preview environment lifecycle management. State tracking, subdomain derivation, cleanup of stale environments. Uses deployer for the actual deploy (`deployer.Up`) — does not duplicate the pipeline. Previews get no secrets.

**`maintenance`** — The one maintenance pass behind `herald sync`, daemon startup and IaC pushes: pull, reload and validate config, ensure Caddy, reconcile webhooks, survey stacks. Reports everything; the only thing it acts on is a changed `auto_deploy` path stack.

### Supporting — enables core, swappable

**`compose`** — Override generation and Docker Compose types (`Override`, `ServiceOverride`, `SecretFileDef`). Knows the compose file format. Does not know about stacks or deploy policy. Swappable if herald ever supports another container runtime.

**`caddy`** — Reverse proxy lifecycle, in one of two modes chosen by `server.proxy`. `docker` (the default) runs caddy-docker-proxy, which routes compose stacks by container labels. `quadlet` runs a rootless Quadlet unit, `herald-caddy`, on the host network from a Caddyfile herald writes; it serves no compose stacks. The mode is a server setting, never derived from the stacks, because a switch starts Caddy with an empty certificate store. No Caddy runs when nothing has a domain. Swappable for Traefik or nginx without changing the deploy model.

**`secrets`** — Age-encrypted key-value store with auto-generation. Handles encrypt/decrypt, atomic writes, file locking. A `Store` is local (the helper's, or a pre-helper server's) or remote: every call then goes to the helper. Does not know about deploy pipelines.

**`helper`** — The root half. Serves the store with a per-caller policy, creates Quadlet stack users, checks and installs their units and Podman secrets, keeps their nftables egress table, installs native services with sealed credentials, and holds the pins. Takes values, never paths; writes every unit itself, a Quadlet unit only after parsing it against a key allow-list (`quadlet.go`). `Client` is the daemon's side of the runtime operations; the deployer sees it through its own `QuadletRuntime` and `NativeRuntime` interfaces.

**`github`** — GitHub API client for webhook CRUD and OAuth device flow. Isolated from core domain.

**`init`** — Bootstrap orchestration. Clones IaC repo, sets up secrets, starts caddy, registers webhooks. Procedural, runs once.

**`status`** / **`web`** — Read-side observability. Collects state from Docker, git, and config into a unified view. No write-side effects. `status` owns what "running" means for a compose project.

**`doctor`** — Live, read-only diagnosis for `herald doctor`, with a fix for every failing check.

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

     preview uses deployer (does not duplicate it)
     webhook dispatches to deployer and preview
     deployer reaches the helper (helper.Client, through sockhttp) for Quadlet and native stacks
     caddy reaches the herald user's systemd manager through systemd
```

One orchestrator. Supporting packages are leaves. No circular dependencies. Preview delegates to deployer instead of reimplementing the pipeline.

## Command Surface

Commands exist only when herald adds value beyond `docker compose`:

| Command | Value |
|---------|-------|
| `herald serve` | Webhook daemon — the core product |
| `herald deploy <stack>` | Full pipeline: source sync + secrets + override + compose up |
| `herald deploy --all` | Reproduce entire server from config |
| `herald down <stack>` | Resolve project name + teardown (convenience) |
| `herald status` | Cross-stack view impossible without herald's model |
| `herald secret set/list` | Encrypted store, held by the helper |
| `herald helper seal-key/pin/unpin/migrate` | Root-side administration of the helper |
| `herald preview list/remove/cleanup` | Ephemeral lifecycle management |
| `herald init/install/auth` | One-time setup |
| `herald sync` | Pull IaC repo + reconcile config + sync webhooks |

Not included: `logs`, `exec`, or anything that's just `docker compose <cmd>` with a project name lookup. Herald's naming convention (`herald-<name>`) is documented in `status` output.

## File Layout

```
/etc/herald/                  herald data (owner herald)
  herald.sock                 control socket (POST /sync from herald signal)
  server.git/                 bare server repo, when there is no GitHub
  repo/                       cloned IaC repo
    config.yml                server configuration
    stacks/<name>/            compose files, update scripts, config

/opt/deploy/<name>/           per-stack runtime state
  repo/                       cloned GitHub repo, or symlink to IaC path
  .env                        generated: config base merged with secrets
  secrets/<name>              docker secret files
  compose.override.yml        generated: caddy labels, networks, secret mounts
  deployed_ref                last deployed ref: <ref>@<commit>, or path@<IaC commit>
  deployed_config             config fingerprint of the last deploy (drift detection)
  quadlet/                    Quadlet stacks: staged units, checked before install

/opt/deploy/previews/
  <stack>-<branch>/           ephemeral preview environments (same structure)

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
