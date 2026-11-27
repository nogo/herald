# Migration

## Moving a server to Podman

A server can move to rootless Podman one stack at a time. Compose and Quadlet stacks run side by side until the last compose stack is gone. Repo stacks and previews run on compose only, so a server that needs them keeps Docker.

### Prepare the server

1. Install Podman, then run the installer again. With Podman present it adds subuid/subgid ranges for the `herald` user, enables linger, and lowers `net.ipv4.ip_unprivileged_port_start` to 80 when it is higher.
2. `sudo -iu herald herald doctor` checks Podman and linger.

### Move a stack

1. Write the stack's Quadlet files into its `path:` directory: `<stack>.container`, `<stack>-*.volume`, and so on, each `.container` with `[Install] WantedBy=default.target`. See [runtime: quadlet](config.md#runtime-quadlet--stacks-as-podman-units).
2. Copy the stack's data from its Docker volumes or bind mounts to where the Quadlet units expect it. Files inside a rootless container belong to the herald user's subordinate IDs: set their owner with `podman unshare chown`. Test on a copy and keep a backup.
3. Run `herald down <stack>` while `config.yml` still describes the compose stack. After the next step, `herald down` acts on the Quadlet units instead.
4. In `config.yml`, add `runtime: quadlet`, drop `type:` from the stack's secrets (the `.container` file's `Secret=` lines pick env or mount), drop compose-only keys, and give a stack with a domain an `upstream:`. Push, then `herald deploy <stack>`.

### Move Caddy

Once no compose stack remains, set `server.proxy: quadlet` and push. The next maintenance pass, or `herald sync`, stops the Docker Caddy with its restart policy turned off and keeps its container and volumes, then starts Caddy as the rootless Quadlet unit `herald-caddy`.

The Quadlet Caddy starts with an empty certificate store. The maintenance pass restores the ACME account from its backup in the secrets store, so the account stays the same, but Caddy issues every certificate again. On a server with many domains, mind the Let's Encrypt rate limits. Setting `server.proxy` back to `docker` starts the old container with its certificates.

When Docker is no longer needed, uninstall it and run the installer again: the unit then drops `docker.service` and the Docker socket.

## 3.x to 4.0

Herald 4.0 stops guessing how to route a stack and refuses configs that would leave a stack without a route. A 3.x config that relied on the guesses needs one or two fields added. Nothing else in `config.yml`, the secrets store or the data dir changes.

### What changed

**Routing is explicit.** 3.x preferred a service named `app` or named after the stack, took the alphabetically first service when none matched, fell back to `app` when the compose file did not parse, and assumed port 3000 (repo stacks) or 80 (path stacks) when the service declared none. 4.0 routes to:

- the only service in the compose file, or the one named in `service:`
- the one container port the service declares in `expose`/`ports`, or the one in `port:`

Anything else fails with a message that names the field to set. See [Routing](config.md#routing-service-and-port).

**A config that leaves a path stack without a route is refused as a whole.** The daemon keeps the previous config and deploys nothing until it is fixed. In bare-repo mode the push itself is rejected.

**A GitHub token needs `server.deploy_domain`,** also when the token comes from `herald auth login` rather than the config. GitHub webhooks need a public Herald site to reach.

### Before you upgrade

For each stack, open its compose file:

1. More than one service? Add `service:` with the one Caddy should route to.
2. Does that service declare no container port in `expose` or `ports`, or more than one? Add `port:`. The 3.x default was 3000 for repo stacks and 80 for path stacks.
3. Range ports (`8000-8010`) and `${VAR}` ports are not read. Set `port:` for those.

If the server uses a GitHub token, check that `server.deploy_domain` is set.

Push the changed `config.yml` before upgrading. 3.x does not know `service:` and `port:` on a stack and ignores them, so the push is safe.

### Upgrade

```sh
curl -fsSL https://raw.githubusercontent.com/nogo/herald/main/scripts/install.sh | sudo sh
sudo -iu herald herald sync
```

The installer restarts a running daemon on the new binary.

`herald sync` runs the same pass the daemon runs. A path stack without a route shows up as a config error naming the stack and the field.

### If something still fails

- **The daemon does not start** and the journal says `server.deploy_domain is required`: add `deploy_domain` to `server:`, push, then `sudo systemctl restart herald`.
- **A repo stack's deploy fails** with "set `service:`" or "set `port:`": add the field and push. The failed deploy changed nothing; the running containers keep running.
- **The server repo's config is refused:** `herald sync` and `sudo journalctl -u herald` name the stack. Fix it and push; the daemon applies the next valid config.

`herald` on its own shows where setup stands; `herald doctor` checks the rest.
