# Migration

## Moving a server to Podman

A server can move to Podman one stack at a time. [examples/compose-to-podman](../examples/compose-to-podman/) shows one stack before and after, with every command. Compose, Quadlet and native stacks run side by side until the last compose stack is gone. Repo stacks run on compose only, so a server that needs them keeps Docker; a single-binary app can move to `runtime: native` instead.

### Prepare the server

1. Install Podman (5 or later) and nftables, then run the installer again. With Podman present it adds subuid/subgid ranges for the `herald` user (for the Quadlet Caddy) and enables linger. Each Quadlet stack gets its own system user on its first deploy. Quadlet stacks run under rootful Podman and need no user namespaces; only the Quadlet Caddy does.
2. `sudo -iu herald herald status` checks Podman and linger.

### Move a stack

1. Write the stack's Quadlet files into its `path:` directory: `<stack>.container`, `<stack>-*.volume`, and so on, each `.container` with `[Install] WantedBy=default.target`. See [runtime: quadlet](config.md#runtime-quadlet--stacks-as-podman-units).
2. Deploy the stack once with no data to create its user `herald-<stack>`, then copy the data from its Docker volumes or bind mounts to where the Quadlet units expect it, and give it to that user: `sudo chown -R herald-<stack>: /srv/<stack>/data`. Every container runs with that user's uid, whatever user the image names. The directories above a bind mount must belong to root and not be group- or world-writable. Test on a copy and keep a backup.
3. Run `herald down <stack>`. It stops the compose stack, and no push starts it again until you deploy it in the next step.
4. In `config.yml`, add `runtime: quadlet`, drop `type:` from the stack's secrets (the `.container` file's `Secret=` lines pick env or mount), make sure every secret key starts with `<stack>/`, drop compose-only keys, give a stack with a domain an `upstream:`, and list in `allow_private` any LAN or VPN address it must reach. Push, then `herald deploy <stack>`.

### Move Caddy

Once no compose stack remains, set `server.proxy: quadlet` and push, then run the installer again right after it: it lets every local user bind ports from 80, which the rootless Caddy needs. Until then the Quadlet Caddy does not start, and `herald status` says so. The next sync stops the Docker Caddy with its restart policy turned off and keeps its container and volumes, then starts Caddy as the rootless Quadlet unit `herald-caddy`.

The Quadlet Caddy starts with an empty certificate store. The sync restores the ACME account from its backup in the secrets store, so the account stays the same, but Caddy issues every certificate again. On a server with many domains, mind the Let's Encrypt rate limits. Setting `server.proxy` back to `docker` starts the old container with its certificates.

When Docker is no longer needed, uninstall it and run the installer again: the unit then drops `docker.service` and the Docker socket.

## 5.1 to 6.0

**Preview environments are gone.** Delete `preview:` from `config.yml`; until then Herald ignores it and logs a warning. If previews are running, remove them **before** the upgrade with `herald preview remove <id>`. After it, `herald status` reports a leftover one as the orphan `preview-<id>`; remove that with `herald down preview-<id> --volumes` and delete `<services_dir>/previews/`.

**The first deploy is manual for every trigger.** A push to an app repo used to deploy a stack that nobody had deployed on the server. Now it answers `needs deploy`. An upgrade stops nothing: every stack that Herald has deployed counts as approved. That includes a stack you took down on purpose with 5.x, so run `herald down <stack>` for it once more after the upgrade.

**`herald down` holds.** No push starts the stack again; `herald deploy <stack>` does. It also removes an orphan now.

**Everything that can be checked is checked before the app changes.** Images are pulled and built first. A deploy that stops there is `blocked` and the old version runs on; only `failed` means that the app may be down. An app repo is built from a clean checkout of the commit, so a build can no longer use a file that somebody put into the clone on the server.

**An app repo's compose file may do less.** The check now refuses every key it does not know, and these mounts: the repo itself (`.:/app`), because it contains `.git`; one that goes through a symbolic link; and one below another directory that a container can write to. Such a stack is `blocked` at its next deploy, and its running version stays. Mount a directory below the repo instead, or grant the access in the stack's `override:` in `config.yml`. If the running version mounts the whole repo, run `herald down <stack>` before you deploy the fixed one. [security.md](security.md#app-repos-moderate-trust) has the rules. Path stacks are not affected.

**Each deploy of an app repo clones it anew** (one commit deep), where it used to fetch into the running clone.

**`native.allow` and `allow_private` take no address with a zone** (`fe80::1%eth0`), and a Quadlet `Secret=` line names one secret, without spaces or quotes.

**Secrets reach a compose stack unchanged.** Compose used to replace `$name` in a value, drop what follows ` #`, and strip quotes. If you wrote a secret with a workaround, such as `$$` for `$`, set it again without. Values in a `config:` file still work as before, `${NAME}` included. A `$` in `native.env` is no longer doubled.

**Deploy each Quadlet stack once after the upgrade.** Its containers then wait at boot for their egress firewall, and do not start without it. A stack that you have not deployed since can start before the firewall is back.

**`sudo herald deploy`, `down` and `status` work as the herald user,** and are root only towards the helper. An `update:` script that relied on root under `sudo` no longer has it.

**`uninstall.sh --purge` stops Quadlet and native stacks.** It used to leave them running without their firewall.

**A deploy looks at the app again** 10 seconds after the start, and fails if it does not run. Every deploy takes that much longer.

**One invalid entry blocks its own stack,** and no longer the whole `config.yml`. The `pre-receive` hook of a bare server repo lets such a push land.

**A failed pull deploys nothing.** After a force-push to the server repo, Herald used to deploy from the old checkout.

**`record.json` replaces `deployed_ref` and `deployed_config`.** The next sync converts them. After a downgrade to 5.x, every path stack counts as changed.

**`herald status` runs every check of `herald doctor`** and shows problems first. It exits 1 when something needs action, so a script that only reads its output must allow that. **`herald sync` goes through the daemon** and prints the receipt, as `herald signal` did. `doctor` and `signal` still work and are hidden.

**The installer lowers the port limit only for `server.proxy: quadlet`.** It used to let every local user bind ports from 80 as soon as Podman was installed. An existing limit stays. To undo it on a server without the Quadlet Caddy, and without anything else that needs it: `sudo rm /etc/sysctl.d/50-herald.conf && sudo sysctl -w net.ipv4.ip_unprivileged_port_start=1024`.

**`herald status --json` says `server_repo_commit`** where it said `iac_commit`.

**The receipt says `step`** where it said `stage`, and it has `version` and `routes`.

**A push waits for its deploys.** `git push` to a bare server repo now takes as long as the deploy and prints the [result](../README.md#what-a-push-answers); it used to end at once with `sync submitted`. Existing hooks need no change. On GitHub the commit status stays pending until the deploys end. A script that calls `herald sync` gets exit code 1 when a deploy is blocked or failed.

**The installer asks before it grants access.** This concerns new servers; an upgrade keeps the HTTP setting, the SSH keys and the Docker membership. HTTP is off unless you choose GitHub or ask for it, Docker access is a question of its own, and SSH mode authorizes the one public key you name. The installer no longer copies the operator's `authorized_keys`. A script that installs Herald needs `--yes` and the [options](../README.md#unattended-setup) for its setup. `sudo herald permissions` shows what is granted.

**The license is Apache-2.0.** Releases up to 5.1 are under BSD-3-Clause. Each archive now holds `LICENSE` and `THIRD_PARTY_LICENSES`.

**`auto_deploy: true` works on repo stacks.** It used to be accepted and ignored. Now a push that changes such a stack's entry in `config.yml`, a new `tag:` above all, deploys it.

### Give the `caddy` network IPv6

Herald creates the `caddy` network with IPv6 now, and leaves an existing one as it is. Without IPv6, every IPv6 visitor reaches the apps with the address of Docker's gateway, so a rate limit per address counts them as one. If the server has a public IPv6 address, `herald status` warns about it. This needs Docker 27 or later and cuts off every compose stack for some seconds. Run it as root in `sh` or `bash`:

```sh
subnet=$(docker network inspect caddy -f '{{(index .IPAM.Config 0).Subnet}}')
apps=$(docker network inspect caddy -f '{{range .Containers}}{{.Name}} {{end}}')
for app in $apps; do docker network disconnect caddy "$app"; done
docker network rm caddy
docker network create --ipv6 --subnet "$subnet" caddy
for app in $apps; do docker network connect caddy "$app"; done
docker restart herald-caddy
```

It keeps the IPv4 subnet, because native stacks let Caddy in by that range. A stack that was stopped at the time needs a `herald deploy`. Docker still runs a `docker-proxy` for `::`, but visitors no longer pass through it.

## 5.0 to 5.1

**Quadlet stacks run under rootful Podman.** 5.0 ran them rootless in each stack user's own systemd manager, which needs unprivileged user namespaces; hardened servers turn those off. Now root's Podman runs them as the stack user's uid and gid, with no capabilities and no user namespace. The helper accepts only checked keys: see [runtime: quadlet](config.md#runtime-quadlet--stacks-as-podman-units). For a stack deployed under 5.0:

1. Stop it as its user before the upgrade: `sudo systemctl --user -M herald-<stack>@ stop <stack>.service`, then `sudo rm -r /etc/containers/systemd/users/<uid>`.
2. Fix its files: every `.container` needs `Network=` (its own `.network` or `none`); drop `.pod`, `.build` and `.image` files, `UserNS=` and `User=`; bind-mount sources must belong to the stack user.
3. Move volumes out of `/var/lib/herald-stacks/<stack>/` if they hold data, then `herald deploy <stack>`. The helper stores the secrets again in root's Podman store.
4. When the stack runs, remove the user's old setup: `sudo loginctl disable-linger herald-<stack>`, its lines in `/etc/subuid` and `/etc/subgid`, and `/var/lib/herald-stacks/<stack>`.

## 4.1 to 5.0

### What changed

**A root helper holds the secrets.** The secret store moves from `/etc/herald` (readable by the herald user) to `/var/lib/herald`, held by `herald-helper`, which runs as root. The daemon reads its own `herald/*` secrets through the helper. On a server with Docker it still gets stack secrets for compose deploys; on a server without Docker it never sees them. `install.sh` installs the helper and moves the store (`herald helper migrate`): it copies every secret, verifies the copy, and parks the old files in a root-only `/var/lib/herald/retired-<time>/`. Nothing is deleted.

**Stack secrets are set as root:** `sudo herald secret set <stack>/<key>`. `sudo -iu herald herald secret set` still works for `herald/*` keys and is refused for a stack's.

**Quadlet stacks run as their own user**, `herald-<stack>`, behind an egress firewall, and their secret keys must start with `<stack>/`. **Native stacks** are new: see [runtime: native](config.md#runtime-native--a-released-binary-as-a-sandboxed-service).

**App repo compose files may not publish ports on all interfaces.** `ports: ["3000:3000"]`, `"0.0.0.0:…"` and a bare `"3000"` are refused: they let anyone reach the app past Caddy and whatever it enforces, such as `basic_auth`. Caddy reaches the container over the `caddy` network without them. Replace them with `expose: ["3000"]`, or bind to `127.0.0.1:` for local access. A stack's `override` may still publish ports.

**Quadlet and native stacks have limits**: 2 GB of memory, no swap and 1024 tasks unless `limits` sets more.

**Webhook replays are ignored**: a signed body seen among the last 1024 deploys nothing. A manual redelivery from GitHub's settings page counts as a replay; push again instead.

**Pushes to a bare server repo go as the herald user.** The hooks belong to herald; a push as the operator ran them as the operator, so a compromised herald user could take the operator over on the next push. Your SSH key needs an entry for the herald user, [see below](#after-the-upgrade-on-a-bare-repo-server). The installer removes the system-wide `safe.directory` entry that let other users push. A push as any other user, root included, now fails with git's "dubious ownership" error.

**`/sync` left HTTP.** `herald signal` posts to the control socket `<data_dir>/herald.sock`. Existing `post-receive` hooks keep working: they call `herald signal --data-dir`, which now finds the socket. `herald signal --port` is gone.

**App repo compose files are checked for more.** Besides the earlier list, a deploy is refused for `use_api_socket`, `volumes_from` another project's container, a privileged lifecycle hook, a build with host network, `ssh`, `entitlements` or `privileged`, a dockerfile outside the repo, and an external or foreign-named volume or network. `security_opt: no-new-privileges` is now allowed. See [docs/security.md](security.md#app-repos-moderate-trust).

### Upgrade

```sh
curl -fsSL https://raw.githubusercontent.com/nogo/herald/main/scripts/install.sh | sudo sh
```

It installs and starts `herald-helper.socket` and `herald-helper.service`, moves the secret store into the helper, and restarts the daemon.

Check that the move worked:

```sh
sudo herald secret list                     # every key, now from the helper
sudo -iu herald herald status --verbose     # "secrets store (held by root helper)"
sudo ls /var/lib/herald/retired-*/          # the old store: back it up, then delete it
```

### After the upgrade, on a bare-repo server

The installer of 5.x copied your SSH keys to the herald user. The one of 6.0 does not. If `~herald/.ssh/authorized_keys` does not hold your key, add it on the server. The prefix limits the key to git:

```sh
sudo install -d -o herald -g herald -m 700 ~herald/.ssh
printf '%s\n' 'restrict,command="git-shell -c \"$SSH_ORIGINAL_COMMAND\"" ssh-ed25519 AAAA… you@laptop' |
  sudo tee -a ~herald/.ssh/authorized_keys
sudo usermod -p '*' herald     # sshd without PAM refuses keys of a locked account; '*' allows no password
```

On your laptop, point the remote at the herald user:

```sh
git remote set-url <remote> ssh://herald@<host>/etc/herald/server.git
git push <remote> HEAD:main
```

The push prints the `pre-receive` check and ends with the result of the deploys. If SSH refuses the login, check that sshd allows the herald user (`AllowUsers`, `AllowGroups`) and that `~herald/.ssh/authorized_keys` holds your key.

### After the upgrade, with repo stacks

Redeploy each repo stack once (`sudo -iu herald herald deploy <stack>`). A refused compose file names the key; move that setting into the stack's `override:` in `config.yml`, where it is allowed.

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

`herald` on its own shows where setup stands; `herald status` checks the rest.
