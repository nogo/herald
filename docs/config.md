# Herald Configuration Reference

Herald is configured by a single `config.yml` file, typically at `/etc/herald/repo/config.yml` (inside the cloned IaC repo). All paths below are relative to the IaC repo root unless stated otherwise.

---

## Top-level structure

```yaml
server:    # required — server identity and global settings
  ...

stacks:    # optional — everything herald deploys
  name: ...

routes:    # optional — domains served for services on other machines
  name: ...
```

---

## `server`

| Field | Required | Default | Description |
|---|---|---|---|
| `name` | yes | — | Short identifier for this server. Used in logs and status output. |
| `deploy_domain` | with `github_token` | — | Domain where herald's webhook listener is reachable (e.g. `deploy.example.com`). Required when `github_token` is set, because GitHub webhooks need it. Without it Caddy starts without a Herald site; the server repo is then deployed by `git push` to the bare repo that `herald init` creates. |
| `services_dir` | yes | — | Base directory for all deployments (e.g. `/opt/deploy`). All stacks land directly under `<name>/` (flat, no subdirectories). |
| `port` | no | `9483` | Port herald listens on. |
| `bind` | no | all interfaces | Listen address. Empty binds all interfaces (`:port`). Set `127.0.0.1` to bind loopback-only when Caddy runs on the same host. |
| `acme_email` | yes | — | Email for ACME/Let's Encrypt registration via Caddy. Required, never derived: Caddy keys its ACME account by contact email, so a derived value silently registers a **new account** whenever the value it was derived from changes — invalidating any CAA `accounturi` pin and orphaning the old account. |
| `acme_ca` | no | Caddy's default chain | ACME directory URL. Empty leaves Caddy's default issuers (Let's Encrypt, then ZeroSSL). Pin a single CA here, or point at `https://acme-staging-v02.api.letsencrypt.org/directory` to bring up a server without spending production rate limit. |
| `proxy` | no | `docker` | How Caddy runs: `docker` (caddy-docker-proxy, routes compose stacks by labels) or `quadlet` (a rootless Quadlet unit with a Caddyfile herald writes; no Docker). `quadlet` refuses compose stacks. Herald never switches this on its own; see [runtime: quadlet](#runtime-quadlet--stacks-as-podman-units). |
| `tls` | no | stock Caddy | Optional Hetzner DNS-01 and wildcard certificates. See [server.tls](#servertls). |
| `github_token` | no | — | GitHub personal access token. Supports `${ENV_VAR}` expansion. Prefer `herald auth login` instead. |

```yaml
server:
  name: srv1
  deploy_domain: deploy.example.com
  services_dir: /opt/deploy
  port: 9483
  acme_email: ops@example.com
```

---

## `server.tls`

Optional DNS-01 certificate issuance for servers reachable only on a LAN or VPN:

```yaml
server:
  tls:
    dns: hetzner
    wildcard: "*.home.example.com"
    resolvers: [1.1.1.1, 9.9.9.9]
    propagation_delay: 30s
```

`dns` must be `hetzner`. `wildcard` is optional and must be a wildcard domain.
With a wildcard, Caddy prefers its certificate for matching stack domains;
stack routing labels remain unchanged. A wildcard covers one subdomain level,
not the parent domain or deeper names. Covered stack names need no individual
certificate and therefore do not appear individually in Certificate Transparency.

`resolvers` is optional: IP addresses, or `IP:port`, that Caddy asks while it waits for the challenge record to appear. Set it when the server's own resolver answers the zone locally — split-horizon DNS, such as Unbound serving `home.example.com` — because that resolver never shows the record Hetzner published, and the certificate is never issued. Public resolvers like `1.1.1.1` and `9.9.9.9` see the real zone.

`propagation_delay` is optional: how long Caddy waits after publishing the challenge record before it asks the CA to check it, as a duration such as `30s`. Set it when issuance fails with `NXDOMAIN looking up TXT for _acme-challenge…` although the record was published: the CA asks a secondary nameserver that has not caught up yet.

With DNS-01, Caddy uses one ACME issuer: `acme_ca`, or Let's Encrypt when it is empty. There is no ZeroSSL fallback.

Store a Hetzner Cloud API token with `herald secret set herald/hetzner_token`.
Herald passes it only to the Caddy container through an environment variable,
without putting it in the generated Compose file or Dockerfile. Zones must live
in the Hetzner Cloud Console. Tokens cover a whole project: keep DNS zones in a
project with no servers and grant the token write access for DNS challenges.
Herald does not create application DNS records.

With the token available, Herald builds a local Caddy image using the embedded
Dockerfile, pinned to Caddy 2.11.4, caddy-docker-proxy v2.13.1, and Hetzner v2.0.0.
The first start needs network access to build it. Run `herald sync` or
`herald caddy start` after configuring TLS or changing the token.

Without a readable, nonempty `herald/hetzner_token`, Herald keeps the stock Caddy
setup and deploys normally. `herald sync` and `herald doctor` warn that DNS-01 is
inactive; certificate provisioning is then the operator's responsibility.
Omitting `server.tls` preserves the existing Caddy setup.

---

## `stacks`

Each stack has a domain, secrets, and a source — a GitHub repo (`repo:`), a directory in the IaC repo (`path:`), or, for `runtime: native`, a released binary (`native:`). The runtime decides how it runs: a compose project (the default), [Quadlet units under its own user](#runtime-quadlet--stacks-as-podman-units), or [a sandboxed system service](#runtime-native--a-released-binary-as-a-sandboxed-service).

Each key under `stacks:` is the stack name used in CLI commands (`herald deploy <name>`). The names `caddy`, `helper` and `herald`, and names starting with `herald-` or `preview-`, are reserved: they would collide with Caddy's compose project or Quadlet unit, the helper's service, or preview projects.

| Field | Applies to | Required | Default | Description |
|---|---|---|---|---|
| `repo` | repo stacks | yes* | — | GitHub repo in `owner/name` format. Mutually exclusive with `path`. |
| `path` | path stacks | yes* | — | Path to directory within the IaC repo (e.g. `stacks/nextcloud`). Must contain a `compose.yml`. Mutually exclusive with `repo`. |
| `domain` | both | yes | — | Primary domain. Herald configures Caddy to route traffic here. |
| `service` | both | no | detected | Compose service Caddy routes `domain` to. Must exist in the compose file. See [Routing](#routing-service-and-port). |
| `port` | both | no | detected | Container port of that service (1–65535). See [Routing](#routing-service-and-port). |
| `branch` | repo stacks | no | `main` | Branch to track. Mutually exclusive with `tag`. |
| `tag` | repo stacks | no | — | Deploy a specific tag instead of tracking a branch. Mutually exclusive with `branch`. |
| `tag_pattern` | repo stacks | no | — | Glob pattern (e.g. `v[0-9]*`). When a matching tag is pushed to GitHub, herald deploys it automatically. Requires `branch`. |
| `compose` | repo stacks | no | `compose.yml` | Path to the compose file. Relative paths resolve from the IaC repo root; absolute paths are used as-is. |
| `config` | both | no | — | Path to a non-secret env file, relative to the IaC repo root. Values are loaded as a base layer; secrets overlay on top. |
| `env_file` | both | no | — | Additional env file to include in the compose override, relative to the stack deploy directory. |
| `override` | both | no | — | Inline YAML merged into the compose override. Use to add labels, extra env_file entries, or any compose key for services that herald doesn't manage directly. |
| `auto_deploy` | path stacks | no | `false` | Whether to redeploy automatically when the IaC repo is updated via `herald sync`. |
| `update` | path stacks | no | — | Path to a shell script run as a post-deploy hook, relative to the IaC repo root. Receives `STACK_NAME` and `STACK_DIR` as environment variables. |
| `secrets` | both | no | — | List of secrets to inject. See [Secrets](#secrets). |
| `preview` | repo stacks | no | — | Preview deployment config. See [Preview deployments](#preview-deployments). |
| `runtime` | all | no | `compose` | `compose`, `quadlet` or `native`. |
| `allow_private` | quadlet stacks | no | — | Private addresses the stack's containers may reach. See [runtime: quadlet](#runtime-quadlet--stacks-as-podman-units). |
| `limits` | quadlet, native | no | `memory: 2G`, `tasks: 1024` | Caps the stack's memory (`512M`, `2G`, at least `16M`; no swap) and its processes and threads (16–65536). A Quadlet stack's limit covers its whole user: every container together. Compose stacks set limits in their compose file. |
| `native` | native stacks | yes | — | The release and sandbox. See [runtime: native](#runtime-native--a-released-binary-as-a-sandboxed-service). |
| `availability.public` | both | no | `false` | When `true`, the stack appears by name on the public status page with its up/degraded/down state. Default keeps it private — the public page exposes nothing about a stack unless it opts in. |

### Minimal examples

```yaml
stacks:
  myapp:                         # repo-sourced stack
    repo: myorg/myapp
    branch: main
    domain: myapp.example.com

  nextcloud:                     # path-sourced stack
    path: stacks/nextcloud
    domain: cloud.example.com
```

### Full example

```yaml
stacks:
  myapp:
    repo: myorg/myapp
    branch: main
    domain: myapp.example.com
    compose: /etc/herald/repo/stacks/myapp/compose.yml
    config: stacks/myapp/config.prod.env
    secrets:
      - key: myapp/db_password
        target: db_password
        type: docker-secret
        generate: alphanumeric
        length: 32
      - key: myapp/auth_secret
        target: AUTH_SECRET
        type: env
        generate: base64
    override: |
      services:
        worker:
          env_file:
            - /opt/deploy/myapp/.env
```

### Routing: `service` and `port`

Caddy routes `domain` to one service in the compose file, on one container port. Name them when the compose file has more than one candidate:

```yaml
stacks:
  shop:
    repo: acme/shop
    domain: shop.example.com
    service: web   # compose service that receives traffic
    port: 8080     # container port (not the published host port)
```

Without `service`, herald routes to the only service. With several — say `web` and `db` — the deploy fails and asks for `service`. No service name is special: a service called `app` or named after the stack still needs `service` when it has company.

Without `port`, herald uses the service's `expose` / `ports` container port. If the service declares none, or several distinct ones, the deploy fails and asks for `port`; herald assumes no port. Port entries that are ranges or use `${VAR}` are not read; set `port` for those.

A compose file herald cannot read or parse fails the deploy with the file's name; it is never replaced with a guessed `app` service. Previews use the same `service` and `port` as their stack.

**Migrating:** earlier versions guessed: they preferred a service named `app` or named after the stack, picked the alphabetically first service when nothing matched, fell back to `app` on a bad compose file, and assumed port 3000 (`repo` stacks) or 80 (`path` stacks) when the service declared none. If a deploy now fails with "set `service:`" or "set `port:`", add that field to the stack.

### `upstream` — services on the host network

A service with `network_mode: host` cannot join the `caddy` network, so herald cannot reach it by container. Name a fixed upstream instead and herald adds no networks to the service:

```yaml
stacks:
  homeassistant:
    path: stacks/homeassistant
    domain: ha.example.com
    upstream: host:8123
```

`host:<port>` routes to the Docker gateway IP (the address containers use to reach the host); `<ip>:<port>` routes to that address. Anything else fails config validation, naming the stack. `service` still picks the compose service that carries the labels. A host firewall that blocks container-to-host traffic also blocks Caddy, so allow the Docker bridge to reach the port.

Labels from `override:` are merged on top. For a backend that serves HTTPS with a self-signed certificate, such as Omada, switch the transport and skip verification:

```yaml
stacks:
  omada:
    path: stacks/omada
    domain: omada.example.com
    upstream: host:8043
    override: |
      services:
        omada:
          labels:
            caddy.reverse_proxy.transport: http
            caddy.reverse_proxy.transport.tls: ""
            caddy.reverse_proxy.transport.tls_insecure_skip_verify: ""
```

### `config` — non-secret base layer

Points to a committed env file in your IaC repo containing non-secret configuration: hostnames, feature flags, log levels, etc.

```
# stacks/myapp/config.prod.env
DATABASE_HOST=database
LOG_LEVEL=info
SMTP_HOST=smtp.example.com
```

At deploy time herald reads this file, then overlays all `type: env` secrets on top. The merged result is written to `<services_dir>/<name>/.env`. **Secrets always win on key collision.**

### `override` — inline compose YAML

Raw YAML merged into the generated compose override. Use this to reach services that herald doesn't inject automatically (workers, migration runners, etc.).

This is also the only place to grant host access. Herald refuses a repo stack or preview whose own compose file reaches the host: `privileged`, `cap_add`, `devices`, host `network_mode` or `pid`, or a bind mount or `env_file` outside the repo. Whoever can push to the app repo controls that file. Put such keys here instead, in the IaC repo. See [security.md](security.md).

```yaml
override: |
  services:
    worker:
      env_file:
        - /opt/deploy/myapp/.env
    migrate:
      env_file:
        - /opt/deploy/myapp/.env
```

### `!override` — replacing lists in compose

Docker Compose merges lists by appending. Herald uses the `!override` YAML tag on `env_file` lists so they **replace** the base compose file's value instead of appending to it. This ensures the generated `.env` file is the single source of environment variables.

The tag is applied automatically by herald on the main service's `env_file`. If you need the same behavior in your `override:` YAML (e.g., to replace a list rather than append), use the tag explicitly:

```yaml
override: |
  services:
    worker:
      env_file: !override
        - /opt/deploy/myapp/.env
```

Without `!override`, the worker's `env_file` list would be appended to whatever the base compose file defines. With it, the list is replaced entirely.

---

## `routes`

A route sends a domain through this server's Caddy to a service that runs on another machine of the network. A route deploys nothing: no container starts, and it has no secrets, previews or webhooks. Use a stack when herald should run the service.

```yaml
routes:
  sidenote:
    domain: note.home.example.com
    upstream: 192.168.42.12:7300
```

- `domain` is required and must differ from every stack and route domain.
- `upstream` is required: `<ip>:<port>`, over plain HTTP. `host:<port>` is not valid, because a route leaves this machine.
- A name under `server.tls.wildcard` is served from the wildcard certificate, as a stack is.

`herald sync` writes each route as a `caddy_N` label on the `herald-caddy` container and applies it. Removing a route removes its label. `herald doctor` lists each route and whether its upstream accepts a TCP connection. Routes do not appear on the public status page.

---

## `runtime: quadlet` — stacks as Podman units

A path stack with `runtime: quadlet` runs as Podman Quadlet units under rootful Podman, as **its own system user**, `herald-<stack>`: every container runs with that user's uid and gid, no capabilities and no user namespace, so it works on servers that turn user namespaces off. Use it when a stack must start after a host unit (a FUSE mount, a VPN) or when it should not need Docker. One server repo may mix compose, Quadlet and native stacks.

```yaml
stacks:
  stalwart:
    path: stacks/stalwart        # holds stalwart.container, stalwart-data.volume, …
    runtime: quadlet
    secrets:
      - key: stalwart/admin_password
        target: admin_password   # podman secret "stalwart.admin_password"
        generate: alphanumeric
    allow_private: [192.168.42.20]  # the LAN address it may reach

  wiki:
    path: stacks/wiki
    runtime: quadlet
    domain: wiki.example.com     # optional; needs upstream
    upstream: host:8080
```

The stack directory holds `.container`, `.network` and `.volume` files. Herald reads the top level only and ignores other files. `.pod`, `.build`, `.image` and `.kube` are refused: a rootful `.build` runs its steps as root, and the others have no checks yet. Use `Image=` from a registry.

Rootful Podman runs whatever a unit says as root, so the helper accepts only keys it can check, and refuses the rest with the key's name:

- Every file name is the stack name or starts with `<stack>-`, and no other stack, Quadlet file or system unit uses the name.
- Every `.container` has an `[Install]` section (`WantedBy=default.target`), or it does not start at boot.
- Every `.container` sets `Network=` to one of the stack's own `.network` files, or `none`. Podman's shared default network is refused. `NetworkAlias=` gives a container a name other containers of the network can use; `ContainerName=` must be `<stack>` or start with `<stack>-`.
- `Volume=` takes one of the stack's own `.volume` files, an anonymous volume (`/data`), or an absolute host path. A host path must exist, be free of symlinks, and sit below directories that belong to root, are not group- or world-writable and that other users can search. Give the directory itself to the stack user: `sudo chown -R herald-<stack>: /srv/<stack>`. Options are `ro`, `rw`, `noexec`, `nosuid` and `nodev`; `U`, `z`, `Z` and `idmap` would have root change host files.
- `PublishPort=` names a loopback or private host address and a host port of 1024 or above: `127.0.0.1:8080:80`.
- Order on host units with plain systemd keys in `[Unit]`: `After=storagebox.service`. `Requires=`, `Wants=`, `BindsTo=` and `PartOf=` may name the stack's own units only. `[Service]` takes `Restart`, `RestartSec`, `TimeoutStartSec` and `TimeoutStopSec`.
- `.network` files take `DisableDNS`, `DNS`, `Driver=bridge`, `Internal`, `IPv6` and `Label`; Podman picks the subnet. `.volume` files take `Copy` and `Label`.
- Values may not use systemd specifiers: in a system unit `%h` is root's home. Write `%%` for a literal `%`.
- Every secret key starts with `<stack>/`: the helper hands a stack only its own secrets. Each becomes the Podman secret `<stack>.<target>` in root's Podman store, and a `.container` may name only its own stack's: `Secret=stalwart.admin_password,type=env,target=ADMIN_PASSWORD`. `type` is not used.
- `allow_private` lists private addresses (IP or CIDR) the stack's containers may reach. Without it they reach the public internet, the host's DNS servers and their network's own resolver, and nothing in `10.0.0.0/8`, `100.64.0.0/10` (NetBird, Tailscale), `169.254.0.0/16`, `172.16.0.0/12`, `192.168.0.0/16`, `fc00::/7` or `fe80::/10`, the host's private addresses included. Replies to connections others open, such as Caddy or a LAN client on a published port, stay allowed.
- `domain` is optional. Without it, Caddy is not involved. With it, `upstream` is required (`host:<port>` or `<ip>:<port>`), and the port must be published where Caddy reaches it. With `server.proxy: docker`, `host:` is the gateway of Docker's default bridge, usually `172.17.0.1`: publish there, `PublishPort=172.17.0.1:2368:2368`. With `server.proxy: quadlet`, `host:` is `127.0.0.1`.
- `limits` caps the stack's slice, all its containers together: 2 GB of memory and 1024 tasks unless set.
- The stack name has at most 25 characters, so `herald-<stack>` fits a Unix user name.
- `service`, `port`, `compose`, `override`, `env_file`, `config`, `update` and `preview` are not valid.

`herald deploy` checks the files, runs Quadlet's dry run on them and applies the helper's checks, so a refused key fails the deploy before anything changes. Then the [root helper](security.md#the-root-helper-highest-trust) checks every unit again and installs its own rendering of it, with `User=`, `Group=`, `UserNS=host`, `DropCapability=all`, `NoNewPrivileges=true`, the stack's slice and `RestrictNamespaces=~user` added. It creates the user on first deploy (a system user without home), applies the stack's egress firewall, caps the stack's slice, stores the secrets, installs the units root-owned in `/etc/containers/systemd/herald/<stack>/`, reloads systemd and restarts the stack's services. Units removed from the directory are stopped first. `herald down` stops the services and uninstalls the units. It never deletes the user, volumes or secrets.

Inspect a stack with `systemctl status <stack>.service` and `sudo podman ps`.

Quadlet stacks need Podman 5 or later and nftables; they are tested on Podman 6.2 and systemd 262. A container reaches only what its user may read: the IaC repo under `/etc/herald` is not readable to it.

A server without compose stacks needs no Docker when it sets `server.proxy: quadlet`. Caddy then runs as the rootless Quadlet unit `herald-caddy` in the herald user's manager, from a Caddyfile herald writes, and only when something has a domain. It needs linger for the herald user (`sudo loginctl enable-linger herald`; `herald doctor` checks it). Without any domain, the server runs no Caddy at all. Rootless Caddy binds ports 80 and 443 only when `net.ipv4.ip_unprivileged_port_start` is 80 or lower; `install.sh` sets that when Podman is installed. Switching an existing server to `proxy: quadlet` stops the Docker Caddy and keeps its container and volumes, but the Quadlet Caddy starts with an empty certificate store: the ACME account is restored from its backup, and Caddy issues every certificate again, so watch the Let's Encrypt rate limits.

## `runtime: native` — a released binary as a sandboxed service

A stack with `runtime: native` runs one released binary as the system service `herald-<stack>.service`, with no container. Use it for your own single-binary apps (Go, Rust, a Bun-compiled bundle). systemd gives it a fresh user on every start and a sandbox the helper writes: no writable file outside its state directory, no capabilities, a system-call filter, and no network but localhost and the addresses in `native.allow`.

```yaml
stacks:
  anvil:
    runtime: native
    domain: anvil.example.com
    upstream: host:8640              # the port it listens on
    auto_deploy: true                # redeploy when the pin below changes
    native:
      url: https://github.com/me/anvil/releases/download/v1.4.0/anvil_linux_{arch}.tar.gz
      sha256: 4f2c…                  # of the downloaded file
      binary: anvil                  # inside the archive; omit when the file is the binary
      args: [--listen, "127.0.0.1:8640", --origin, https://anvil.example.com]
      env: {LOG_LEVEL: info}
      allow: [100.90.177.10, 203.0.113.7]   # forge over NetBird, the OIDC server
      interfaces: [eth0, wt0]        # lo is always allowed
    secrets:
      - key: anvil/session_secret
        type: env                    # becomes the environment variable ANVIL_SESSION_SECRET
        target: ANVIL_SESSION_SECRET
        generate: hex
      - key: anvil/token
        type: credential             # stays the file $CREDENTIALS_DIRECTORY/ANVIL_TOKEN
        target: ANVIL_TOKEN
```

| Field | Required | Description |
|---|---|---|
| `native.url` | yes | https URL of the release file. `{arch}` becomes `amd64` or `arm64`. |
| `native.sha256` | yes | SHA-256 of that file, 64 lowercase hex digits. Herald refuses a download that differs. Changing it is how you release. |
| `native.binary` | no | Path of the executable inside a `.tar.gz`. Without it, the file itself is the executable. |
| `native.args` | no | Arguments after the binary. |
| `native.env` | no | Plain environment variables. Secrets go in `secrets:`. |
| `native.allow` | no | IP addresses or CIDR ranges the service may reach, both ways, besides localhost. Everything else is blocked. Hostnames are not supported: allow the address, and the DNS server if it is not on localhost. |
| `native.interfaces` | no | Network interfaces the service may use; `lo` is always added. |

- Secrets: keys start with `<stack>/`. `type: env` sets the environment variable named by `target`; `type: credential` leaves the value as a file in `$CREDENTIALS_DIRECTORY`, which is the safer choice when the app supports it. The helper seals each value with `systemd-creds` for this machine; it never appears in the unit file, on a command line or in the daemon.
- State: the service writes only to `/var/lib/herald-<stack>` (its `StateDirectory`), which is also its working directory and its `HOME` and `XDG_*_HOME`.
- Routing: with `domain`, `upstream: host:<port>` names the port it listens on. Caddy reaches it over loopback (Quadlet Caddy) or from the Docker `caddy` network, whose range herald adds to `allow` for you, so the app must listen on `0.0.0.0` with the Docker Caddy.
- `limits` sets the service's `MemoryMax` and `TasksMax`: 2 GB and 1024 unless set.
- `auto_deploy: true` redeploys when `config.yml` changes the stack, a new `sha256` above all.
- `repo`, `path`, `service`, `port`, `compose`, `override`, `env_file`, `config`, `update`, `preview`, `branch`, `tag` and `tag_pattern` are not valid.

`herald deploy` downloads the release into the stack's deploy directory, checks the SHA-256, takes the binary out of the archive and hands it to the helper, which stores it root-owned under `/usr/local/lib/herald/native/<stack>/` (the current and the previous one), writes the unit, seals the credentials and restarts the service. `herald down` stops and disables the service; state, credentials and binaries stay. Logs: `journalctl -u herald-<stack>`.

---

## Secrets

All stacks share the same `secrets:` list format.

| Field | Required | Description |
|---|---|---|
| `key` | yes | Identifier in the herald secret store, `<stack>/secret_name`. Quadlet and native stacks must use their own prefix. |
| `type` | yes | Compose: `env` or `docker-secret`. Native: `env` or `credential`. Quadlet: not used. |
| `target` | yes | For `type: env`: the environment variable name. For `type: docker-secret`: the Docker secret name. |
| `generate` | no | Auto-generate if absent: `base64`, `alphanumeric`, or `hex`. Uses `SetIfAbsent` semantics — generated once, stable across deploys. |
| `length` | no | Length for generated secrets. For `base64`/`hex`: number of random bytes before encoding. For `alphanumeric`: number of characters. Range: 16–512. Defaults to 32. |

### `type: env`

The secret value is written into `<services_dir>/<name>/.env` as `TARGET=value`. Herald injects this file via the compose override's `env_file`.

```yaml
- key: myapp/smtp_password
  target: SMTP_PASSWORD
  type: env
```

### `type: docker-secret`

The secret value is written to a file at `<services_dir>/<name>/secrets/<target>`. Herald adds the secret definition to the compose override:

```yaml
secrets:
  <target>:
    file: /opt/deploy/<name>/secrets/<target>
```

Your compose file must reference the secret by name. Give it a placeholder `file:` so Docker Compose validates the base file; herald's override replaces the path at deploy time:

```yaml
services:
  app:
    secrets:
      - db_password

secrets:
  db_password:
    file: ./secrets/db_password  # placeholder — herald overrides with the real path
```

### Auto-generation

Secrets with `generate` set are created the first time they're needed and never overwritten:

```yaml
secrets:
  - key: myapp/db_password
    target: db_password
    type: docker-secret
    generate: alphanumeric   # [a-zA-Z0-9], safe for most DB password fields
    length: 32

  - key: myapp/session_secret
    target: SESSION_SECRET
    type: env
    generate: base64         # url-safe base64, good for HMAC/signing keys
    length: 48               # 48 random bytes → ~64 char base64 string

  - key: myapp/api_key
    target: API_KEY
    type: env
    generate: hex            # lowercase hex, good for fixed-length keys
```

Required secrets (no `generate`) that are missing cause `herald deploy` to fail with a list of all missing keys before any side effects.

---

## Tag deployments

### Pinned tag

Deploy a specific release tag. No auto-deploy — `herald deploy` only. `branch` must not be set.

```yaml
stacks:
  myapp:
    repo: myorg/myapp
    tag: v1.2.3
    domain: myapp.example.com
```

To upgrade, change `tag:` in config, run `herald sync` then `herald deploy myapp`.

### Auto-deploy on tag pattern

Continue tracking a branch for normal auto-deploy, and also deploy automatically when a matching tag is pushed.

```yaml
stacks:
  myapp:
    repo: myorg/myapp
    branch: main
    tag_pattern: "v[0-9]*"   # deploy when a tag like v1.2.3 is pushed
    domain: myapp.example.com
```

Pattern syntax is stdlib glob (`path.Match`): `v*`, `v[0-9]*`, `release-*`. A matching tag push triggers an immediate deploy of that exact tag. The next branch push deploys the branch tip again — no lasting pin.

**Rules:**
- `tag` and `branch` are mutually exclusive
- `tag_pattern` requires `branch` (not compatible with `tag`)

---

## Preview deployments

Preview deployments create an ephemeral environment for every feature branch or pull request, each at its own subdomain. No config change required per branch.

### Setup

```yaml
stacks:
  myapp:
    repo: myorg/myapp
    branch: main
    domain: myapp.example.com
    preview:
      enabled: true
      domain: "*.preview.myapp.example.com"  # wildcard — must contain *
```

**DNS requirement:** add a wildcard record pointing to the server IP:
```
*.preview.myapp.example.com → <server-ip>
```
Caddy provisions TLS per subdomain automatically.

### Triggers

| Event | Action |
|---|---|
| Push to any branch other than `branch` | Deploy preview for that branch |
| Pull request `opened` or `synchronize` (same-repo only) | Deploy preview for PR head branch |
| Push with branch deletion | Tear down preview |
| Pull request `closed` | Tear down preview |

Pull requests from **forks do not trigger previews** — only same-repo branches and PRs do.
Preview environments also receive **no secrets**: only the non-secret `config`/`env_file`
values are injected, never resolved `secrets`. An app that requires secrets at runtime may
not come up fully in a preview.

Branch names are slugified into DNS labels with a short hash suffix for uniqueness:
`feature/auth-v2` → `feature-auth-v2-1a2b3c4d.preview.myapp.example.com`.

### Managing previews

```sh
herald preview list           # show active previews (ID, domain, branch, age)
herald preview remove <id>    # tear down a specific preview
herald preview cleanup        # remove previews whose branches no longer exist on remote
```

`herald preview cleanup` checks each branch via `git ls-remote`. Run it periodically or after `herald sync`.

### Limits and caveats

- **Max 10 previews per stack.** Pushing to an existing preview branch updates it (no new slot used).
- **Secrets are shared with production.** Previews resolve secrets from the same store using the same `secrets:` list. There is no per-preview secret isolation.
- **No per-preview database.** Unless your compose file or `override:` provisions a separate database per environment, previews share state with whatever the compose file points to. Previews work best for stateless frontends or stacks that tolerate shared data.
- **Volumes are wiped on teardown.** Preview `compose down` always passes `--volumes`.

### `preview` fields

| Field | Required | Default | Description |
|---|---|---|---|
| `enabled` | yes | — | Must be `true` to activate previews. |
| `domain` | yes | — | Wildcard domain pattern. Must contain `*`. The `*` is replaced with the branch slug. |

---

## Multiple environments on one server

Run dev and demo side-by-side by defining separate stack entries pointing to the same repo with different branches and config files:

```yaml
stacks:
  myapp-dev:
    repo: myorg/myapp
    branch: main
    domain: dev.example.com
    config: stacks/myapp/config.dev.env
    secrets:
      - key: myapp-dev/db_password
        target: db_password
        type: docker-secret
        generate: alphanumeric

  myapp-demo:
    repo: myorg/myapp
    branch: demo
    domain: demo.example.com
    config: stacks/myapp/config.demo.env
    secrets:
      - key: myapp-demo/db_password
        target: db_password
        type: docker-secret
        generate: alphanumeric
```

Each entry gets its own deploy directory, Docker Compose project (`herald-<name>`), secret namespace, and isolated Docker network.

---

## Networking

Every stack and preview gets its own isolated Docker network. The main service (the one Caddy routes to) joins both the shared `caddy` network and the stack-specific internal network. All other services in the compose file (databases, caches, workers) only see the internal network.

| Type | Network name | Cleaned up by |
|---|---|---|
| Stack | `herald-<name>-internal` | `herald down <name>` |
| Preview | `herald-preview-<id>-internal` | `herald preview remove` / `herald preview cleanup` |

The `caddy` network is a shared external network created once by herald. Stack-internal networks are project-scoped and removed automatically by `docker compose down`.

This means:
- Containers from different stacks cannot reach each other directly
- A database in `myapp`'s compose file is unreachable from `otherapp`
- Only the front service is exposed to Caddy for reverse proxying

If your compose file defines additional services (workers, migrations), use the `override` field to attach them to the internal network or pass the generated `.env` file. Herald only injects the routed service (see [Routing](#routing-service-and-port)) automatically.

---

## Filesystem layout

After deployment the directory structure under `services_dir` looks like:

```
/opt/deploy/
  myapp/
    repo/                  # git clone of the stack repo (repo-sourced stacks)
    .env                   # generated: merged config + type:env secrets
    deployed_ref           # last deployed ref, e.g. "main@abc1234"; path stacks record "path@<IaC commit>"
    secrets/
      db_password          # written by herald for type:docker-secret entries
    compose.override.yml   # generated by herald (Caddy labels, env_file, secret defs)
  nextcloud/               # path-sourced stack: deploy dir with symlink to IaC path
    .env                   # generated (if secrets defined)
    secrets/
      admin_password
    compose.override.yml
  previews/
    myapp-feature-auth/    # one directory per active preview (id = stackname-branchslug)
      repo/
      .env
      compose.override.yml
```

`<data_dir>/availability/<stack>.jsonl` holds the public availability history of each `availability.public` stack: one line per state change and one heartbeat line per day. These files are the one Herald record that cannot be rebuilt from git or Docker, so back them up if the history matters. Deleting them loses history only: the status page then shows today's state and "no data" for the past.
