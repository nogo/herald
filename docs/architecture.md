# Architecture

## Core Idea

Herald is a git-to-production bridge for self-hosters. You declare what runs on your server in one YAML file. Herald handles everything between a config change and a live site with TLS.

The user thinks in terms of "things with domains," not Docker projects, compose files, or container orchestration. A stack runs on one of two runtimes: a Docker Compose project (the default) or rootless Podman Quadlet units in the herald user's systemd manager (`runtime: quadlet`). One server repo may mix both, and a server needs only the runtimes its stacks use.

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
                                        ┌→ env + override → compose up          (compose)
resolve source → preflight → secrets ──┤
                                        └→ check + stage → install units → restart   (quadlet)
```

1. **Resolve source** — Clone/fetch from GitHub (`repo:`) or symlink from IaC repo (`path:`). The only stage that differs by source type.
2. **Preflight** — Verify required secrets exist. Fail fast with actionable error.
3. **Secrets** — Resolve secret refs from the age-encrypted store. Auto-generate any with `generate:` set. Split into env vars and Docker secret files.
4. **Env + Override** — Merge config file base with resolved secrets into `.env`. Generate `compose.override.yml` with caddy labels, network isolation, secret mounts, and env file references.
5. **Compose up** — `docker compose up -d --build --remove-orphans`. Herald's job ends here.

A Quadlet stack (path stacks only) forks after preflight. It writes no `.env` and no override:

1. **Check** — every Quadlet file is named `<stack>` or `<stack>-*`, every `.container`/`.pod`/`.kube` has an `[Install]` section, and Quadlet's own dry run over a staged copy accepts the files. A rejected file fails the deploy before the installed units change.
2. **Secrets** — each resolved secret becomes the Podman secret `<stack>.<target>`, created from stdin through `systemd-run --user`. The `.container` file's `Secret=` line picks env or mount.
3. **Install units** — units removed from the stack are stopped, then the staged files replace `~/.config/containers/systemd/herald/<stack>/`.
4. **Restart** — `systemctl --user daemon-reload`, a check that every service was generated, a rebuild of `.build`/`.image` units, then a restart of the stack's services. Herald's job ends here; systemd owns the runtime, including ordering on host units (`Requires=`, `BindsTo=`).

Herald runs Podman only through the user's systemd manager (`systemd-run --user`, `systemctl --user`). A direct `podman` call fails inside herald.service's sandbox (`RestrictNamespaces`, read-only `/run/user`).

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

**`secrets`** — Age-encrypted key-value store with auto-generation. Handles encrypt/decrypt, atomic writes, file locking. Does not know about deploy pipelines.

**`github`** — GitHub API client for webhook CRUD and OAuth device flow. Isolated from core domain.

**`init`** — Bootstrap orchestration. Clones IaC repo, sets up secrets, starts caddy, registers webhooks. Procedural, runs once.

**`status`** / **`web`** — Read-side observability. Collects state from Docker, git, and config into a unified view. No write-side effects. `status` owns what "running" means for a compose project.

**`doctor`** — Live, read-only diagnosis for `herald doctor`, with a fix for every failing check.

### Generic — could be libraries

**`runner`** — Command execution with stream capture.

**`systemd`** — Commands against the herald user's own systemd manager (`UserCommand` sets `XDG_RUNTIME_DIR`, which a system service lacks) and the user's Quadlet directory. Shared by `deployer`, `caddy`, `status` and `doctor`; it lives in a generic package because `caddy` cannot import `deployer`, which imports `caddy`.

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
     deployer and caddy reach the user's systemd manager through systemd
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
| `herald secret set/list` | Encrypted store |
| `herald secret seal-key` | Seal the master key to this machine with systemd-creds |
| `herald preview list/remove/cleanup` | Ephemeral lifecycle management |
| `herald init/install/auth` | One-time setup |
| `herald sync` | Pull IaC repo + reconcile config + sync webhooks |

Not included: `logs`, `exec`, or anything that's just `docker compose <cmd>` with a project name lookup. Herald's naming convention (`herald-<name>`) is documented in `status` output.

## File Layout

```
/etc/herald/                  herald data
  age.key                     master encryption key (back this up)
  age.key.cred                the key sealed with systemd-creds; read first when present
  secrets.age                 encrypted secrets store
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
  herald/<stack>/             installed Quadlet units, one directory per Quadlet stack
  herald-caddy/               Caddy's Quadlet unit with server.proxy: quadlet
```

Flat deploy directory. No `apps/` vs `services/` split — all stacks are peers.
