# Configuration

Push `stacks/` to `main` of `/var/lib/herald-server/server.git`. Each directory in it is one stack, and its name is the name of the stack. The worker reads the approved commit only. To move a stack to another server, move its directory and its data.

```text
stacks/web/
  stack.yml      what Herald needs, see below
  compose.yml    or the file of another runtime
  route.caddy    only for a route that needs more than an address
```

```yaml
runtime: compose
repo: example/web
branch: main
release: approval
routes:
  web.example.com: 8080
secrets:
  APP_SESSION: hex
```

| Key | Meaning |
| --- | --- |
| `runtime` | `quadlet`, `native`, `compose` or `podman`. Without it, the stack is only a route |
| `repo`, `branch` | GitHub `owner/name` and branch of the app |
| `release` | When the app updates, see [app releases](#app-releases) |
| `routes` | Each public domain and where it goes, see [routes](#routes) |
| `secrets` | Each secret and who creates it, see [secrets](#secrets) |

`stack.json` works too, never both. Herald refuses unknown and duplicate keys, keys without a value, anchors, aliases, merges, tags and a second document, because a reviewer could misread them.

Limits:

- A server has up to 256 stacks. A stack name has up to 25 lowercase letters, digits and hyphens, and starts with a letter.
- Herald reserves `herald`, `helper`, `caddy`, `events` and names that start with `herald-`. A native stack also cannot have the name `server`, `review`, `requests`, `decisions` or `routes`, because Herald keeps its own data in `/var/lib/herald-server` and so on.
- A stack cannot change its runtime. Use a new name.
- A stack holds regular files only, no symbolic links and no submodules.
- The review shows the complete diff, up to 192 KiB. Split a larger push. A binary file shows its name and Git hash.
- Files that Herald reads itself are UTF-8 text with LF line ends. Herald refuses control and invisible characters in them, because the review page could show them differently from how a parser reads them. In other files, the review spells them out, such as `<U+000D>`. No-break and other special spaces count as invisible. So does the character U+FE0F, which many emoji carry.
- One stack may take 15 minutes. Then it counts as failed, and the next stack starts.

## Routes

| Target | Goes to |
| --- | --- |
| `8080` | this port on 127.0.0.1, from 1024 to 65535 |
| `192.0.2.7:7300` | another machine. Write its address, not a name |
| `route.caddy` | this file of the stack, in Caddy's language |

Each domain and each local port belongs to one stack. Before you reuse a port, deploy the change that releases it or stop the previous stack. Herald checks the routes that stacks still serve, including manual stacks. If a stop fails or stops halfway, retry `down NAME` before reusing the port. A route goes live after the deploy succeeded, and `down` removes it. `sudo herald` lists all live routes.

A stack without `runtime` has routes and nothing else. Use it for a service that Herald does not run.

A `.caddy` file holds only what goes between the brackets of the site. Herald writes the domain and the brackets.

```caddy
basic_auth {
	operator BCRYPT_HASH
}
reverse_proxy 127.0.0.1:8080
```

- `import`, Unix sockets and placeholders that read files or the environment are refused. An upstream, a proxy, a `dynamic` lookup and a log address take no placeholder at all. A local port in one of the first three belongs to the stack, like the port of a plain route.
- `tls internal` works, for a domain that no public authority can check. Caddy then signs the certificate itself, and your devices must trust its root certificate. Its log says `failed to install root certificate`, because Caddy may not change the trusted certificates of the server. That is harmless.
- Before a route goes live, Herald loads the complete routes with `caddy validate`, as the user `herald`. A route file cannot use a certificate or a log file that only Caddy may open. If the check fails, the old routes stay.

## Runtimes

| Runtime | Files in `stacks/NAME/` | Runs as | With `repo` |
| --- | --- | --- | --- |
| `podman` | `image` | host-managed systemd unit | infrastructure commit only |
| `quadlet` | `app.container`, more units if needed | its own user, without capabilities | pulls `ghcr.io/OWNER/REPO:COMMIT` |
| `native` | `app`, one executable | a systemd dynamic user in a sandbox | not possible |
| `compose` | `compose.yml` and every file it needs | Docker | builds the `Dockerfile` in the repository root |

With `repo`, write `@IMAGE@` where the image belongs. Herald replaces it with the image of the released commit. Use `image: '@IMAGE@'` on an active Compose service or `Image=@IMAGE@` in the Quadlet container. Herald also checks the image after Compose resolves the project.

An app release restarts only what it changes, so a database in the same stack runs on. A Quadlet container that is down or came back from a crash less than a minute ago restarts too. After a change below `stacks/NAME/`, and with `deploy NAME`, all containers of the stack start anew.

Each stack gets 5 seconds after its start. Compose must report at least one running service. With `repo`, at least one service using `@IMAGE@` must still run. A failed or restarting service fails the deploy.

**quadlet.** Herald reads every `.container`, `.network` and `.volume` file. Name them `NAME.EXT` or `NAME-PART.EXT`. `app.container` is short for `NAME.container`. Without a `.network` file, Herald creates `NAME.network`. Two files must not generate the same service, also in different stacks: `mail.network` and `mail-network.container` are both `mail-network.service`. Each container needs `Network=` with a network of the stack, or `Network=none`. To keep data, add a `NAME.volume` file and mount it, such as `Volume=NAME.volume:/data`. The volume belongs to the stack's own user. To mount a host directory instead, create it before the first deploy. That deploy creates the user `herald-NAME`. Then give the directory to this user and run `deploy NAME`. Every directory above it must belong to root. For a private registry, log in root's Podman. Publish the image before the release. After a change to a `.network` file, the next deploy creates the network anew. A change to a `.volume` file has no effect on a volume that exists, because Herald never deletes data.

**native.** The app takes no arguments. It keeps data in its working directory, `/var/lib/herald-NAME`. Each new binary is a new infrastructure revision.

**compose.** All files of the stack stand next to `compose.yml`, so relative mounts, `build: ./dir` and `env_file` work.

- Mount a file or directory of the stack read-only, such as `./Caddyfile:/etc/caddy/Caddyfile:ro`. The next version of the stack replaces it.
- Keep data in a volume or below `/srv`. Herald refuses a mount such as `./data` that is not in the commit. Docker would create it for root, and the next version would start without the data.
- A container that ends by itself, such as a migration, fails the deploy, even with exit code 0. Let the app wait for it with `depends_on` and `condition: service_completed_successfully`. Then Compose expects the end.
- Bind published ports to 127.0.0.1.
- Do not `include` remote files: their content is outside your review.

Quadlet and native stacks follow the same fixed rules:

- They reach the internet and the host's DNS servers, but no other private address: not your LAN, not your VPN. Quadlet stacks reach these DNS servers on port 53 only. Native apps also reach localhost. Authenticate sensitive local endpoints. Prefer Quadlet when an app must stay off the host loopback network.
- They may use up to 2 GB of memory and 1024 tasks.

An app that needs more, or a private address, must use Compose. Set its limits in `compose.yml`.

## Secrets

Set a value on the server. The prompt hides it.

```sh
sudo herald secret set web/APP_TOKEN
```

Name it in `stack.yml` and say who creates it. `manual` is you. With `hex`, `base64` or `alphanumeric`, Herald creates the value on the first deploy.

```yaml
secrets:
  APP_TOKEN: manual
  APP_SESSION: hex
```

The store keeps it as `STACK/NAME`. `NAME` is also the name of the variable.

| Runtime | How the app gets it |
| --- | --- |
| `compose` | `${APP_TOKEN}` in `compose.yml`. Names start with `APP_` and use capital letters |
| `native` | An environment variable |
| `quadlet` | Add `Secret=STACK.NAME,type=env,target=VARIABLE` to a `.container` file |

For a secret as a file, Compose reads it from the variable:

```yaml
secrets:
  db_password:
    environment: APP_DB_PASSWORD
```

**When you move data to a new server, set its old key or password first.** Otherwise Herald creates a new value that does not fit the data.

`sudo herald secret` lists the commands to generate, import, list and delete values. For hex and base64, `--length` counts random bytes before encoding. For alphanumeric, it counts characters. Herald reports the final character count. After you change a value, run `deploy NAME`. A native app reads its secrets at each start, so do not delete one that it still uses.

## App releases

| `release` | Follows | Releases |
| --- | --- | --- |
| `continuous` (default) | `branch` | on each push |
| `tagged` | the highest `vMAJOR.MINOR.PATCH` tag, omit `branch` | on each new version tag |
| `manual` | `branch` | when you run `deploy NAME` |
| `approval` | `branch` | when you approve the exact commit |

`continuous` and `tagged` need the [webhook](#github-webhook). Without it, a new commit waits for `deploy NAME`. Without `repo`, omit `branch` and `release`. You may set `manual` to require a local deploy after the infrastructure approval.

Herald fetches `git@github.com:OWNER/REPO.git` as the user `herald`. Give this user a read-only deploy key and GitHub's host key in `/home/herald/.ssh`. Root owns the directory. The key must be readable by the group `herald`, mode 0640.

## SSH access

The installer writes the agent's key to `/home/herald/.ssh/authorized_keys` with a forced command. The key can fetch and push one repository and nothing else. The installer does not change sshd. It warns when it finds one of these settings:

- `AllowUsers` must include `herald`.
- `AuthorizedKeysFile` must include `.ssh/authorized_keys`. If your host keeps keys elsewhere, copy the complete line there.

## GitHub webhook

1. Create a random secret of at least 32 characters. Store it on the server as an encrypted credential:

   ```sh
   sudo install -d -m 700 /etc/credstore.encrypted
   sudo systemd-creds encrypt --name=webhook - /etc/credstore.encrypted/herald-webhook
   ```

2. Install with `--webhook`, or on an installed server run `sudo systemctl enable --now herald.webhook.socket`.
3. In GitHub, send push events as JSON to `https://review.example.com/webhook` with the same secret.

The receiver checks the signature, stores a marker and exits. It accepts up to 1 MiB. A marker only wakes the worker, which fetches the current branch or tag itself. Markers live in `/run`, so a reboot loses them. After a missed event, run `deploy NAME`. If the worker cannot reach GitHub, the stack shows `failed` and `sync` retries it.

For commit statuses, add a drop-in to `herald.drain.service` with `LoadCredentialEncrypted=github:PATH`. The token needs permission to write commit statuses. If a newer request replaces a release, Herald reports `failure` for the previous commit in its original repository. GitHub errors do not block deployment.

## Host-managed Podman

Choose `runtime: podman` for a service that needs host-specific settings. Omit routes, app repositories and secrets. To give it a domain, add a second stack without a runtime. Put one full reference in `stacks/NAME/image`, such as `registry.example.com/team/app@sha256:DIGEST`. Replace DIGEST with 64 lowercase hexadecimal digits.

Provision these root-owned files outside Git. Only root may write them.

- `/var/lib/herald/images/NAME.env` contains only `HERALD_IMAGE=` followed by the initial full reference.
- `/etc/systemd/system/herald.image-NAME.service` uses `EnvironmentFile=/var/lib/herald/images/NAME.env` and runs Podman with `--pull=never` and `${HERALD_IMAGE}`. Include an install target and host-specific readiness checks.

Run `systemctl daemon-reload`. Herald accepts digest changes within that repository. It fetches the image before restart. A failed start leaves the requested digest in place. Check the service journal before retrying. After a successful start, Herald removes older untagged images of that repository. It keeps the image before the update, every image in `/var/lib/herald/images/` and all tagged images. The `down` command stops and disables the unit.
