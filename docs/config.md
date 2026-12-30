# Configuration

Push `server.json` and `stacks/` to `main` of `/var/lib/herald-server/server.git`. The worker reads both from the approved commit only.

```json
{
  "server": "lab",
  "stacks": {
    "cache": {"runtime": "quadlet"},
    "web": {
      "runtime": "compose",
      "repo": "example/web",
      "branch": "main",
      "release": "approval",
      "domain": "web.example.com",
      "port": 8080
    }
  }
}
```

| Key | Meaning |
| --- | --- |
| `server` | The server ID from the install command |
| `runtime` | `quadlet`, `native`, `compose` or `podman` |
| `repo`, `branch` | GitHub `owner/name` and branch of the app |
| `release` | When the app updates, see [app releases](#app-releases) |
| `domain`, `port` | Public name, and the app's port on 127.0.0.1 (1024–65535) |
| `secrets` | References to stored values, see [secrets](#secrets) |

Limits:

- A server has up to 256 stacks. A stack name has up to 25 lowercase letters, digits and hyphens, and starts with a letter.
- Herald reserves `herald`, `helper`, `caddy`, `events` and names that start with `herald-`.
- A stack cannot change its runtime. Use a new name.
- The review shows the complete diff, up to 192 KiB. Split a larger push.
- Definitions are UTF-8 text with LF line ends. Herald refuses control and invisible characters, because the review page could show them differently from how a parser reads them. In other files under `stacks/`, the review spells them out, such as `<U+000D>`.
- One stack may take 15 minutes. Then it counts as failed, and the next stack starts.

## Runtimes

| Runtime | File in `stacks/NAME/` | Runs as | With `repo` |
| --- | --- | --- | --- |
| `podman` | `image` | host-managed systemd unit | infrastructure commit only |
| `quadlet` | `app.container` | its own user, without capabilities | pulls `ghcr.io/OWNER/REPO:COMMIT` |
| `native` | `app`, one executable | a systemd dynamic user in a sandbox | not possible |
| `compose` | `compose.yml` | Docker | builds the `Dockerfile` in the repository root |

With `repo`, write `@IMAGE@` where the image belongs. Herald replaces it with the image of the released commit.

Herald reads only the files in the table. Each stack gets 5 seconds after its start. If it stops or restarts in that time, the deploy fails.

**quadlet.** Use `Network=NAME.network` for the generated network, or `Network=none`. To keep data, mount a host directory that the user `herald-NAME` may write. The first deploy creates this user. Every directory above the source must belong to root. For a private registry, log in root's Podman. Publish the image before the release.

**native.** The app takes no arguments. It keeps data in its working directory, `/var/lib/herald-NAME`. Each new binary is a new infrastructure revision.

**compose.** Bind published ports to 127.0.0.1. For relative paths, Compose finds only `compose.yml`, so use inline `configs` instead of extra files. Do not `include` remote files: their content is outside your review.

Quadlet and native stacks follow the same fixed rules:

- They reach the internet and the host's DNS servers, but no private address: not your LAN, not your VPN. Native apps also reach localhost. Authenticate sensitive local endpoints. Prefer Quadlet when an app must stay off the host loopback network.
- They may use up to 2 GB of memory and 1024 tasks.

An app that needs more, or a private address, must use Compose. Set its limits in `compose.yml`.

## Secrets

Set a value on the server. The prompt hides it.

```sh
sudo herald secret set web/token
```

Reference it in `server.json`. A key is `STACK/NAME`. `NAME` has up to 128 letters, digits, `_`, `-` and `.`, and does not start with `-` or `.`.

```json
"secrets": [{"key": "web/token", "type": "env", "target": "APP_TOKEN"}]
```

| Runtime | `type` | How the app gets it |
| --- | --- | --- |
| `compose` | `env` | `${APP_TOKEN}` in `compose.yml`. Targets start with `APP_` |
| `native` | `env` or `credential` | An environment variable, or a file in `$CREDENTIALS_DIRECTORY` |
| `quadlet` | `env` | Add `Secret=NAME.TARGET,type=env,target=VARIABLE` to `app.container` |

Herald can create a missing value: add `"generate": "base64"`, `"hex"` or `"alphanumeric"`, and an optional `"length"` from 16 to 512.

After you change a value, run `deploy NAME`. A native app reads its secrets at each start, so do not delete one that it still uses.

## App releases

| `release` | Follows | Releases |
| --- | --- | --- |
| `continuous` (default) | `branch` | on each push |
| `tagged` | the highest `vMAJOR.MINOR.PATCH` tag, omit `branch` | on each new version tag |
| `manual` | `branch` | when you run `deploy NAME` |
| `approval` | `branch` | when you approve the exact commit |

Automatic releases need the [webhook](#github-webhook). Without `repo`, omit `branch` and `release`. You may set `manual` to require a local deploy after the infrastructure approval.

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

For commit statuses, add a drop-in to `herald.drain.service` with `LoadCredentialEncrypted=github:PATH`. The token needs permission to write commit statuses.

## Host-managed Podman

Choose `{"runtime":"podman"}` for a service that needs host-specific settings. Omit domains, app repositories and secrets. Put one full reference in `stacks/NAME/image`, such as `registry.example.com/team/app@sha256:DIGEST`. Replace DIGEST with 64 lowercase hexadecimal digits.

Provision these root-owned files outside Git. Only root may write them.

- `/var/lib/herald/images/NAME.env` contains only `HERALD_IMAGE=` followed by the initial full reference.
- `/etc/systemd/system/herald.image-NAME.service` uses `EnvironmentFile=/var/lib/herald/images/NAME.env` and runs Podman with `--pull=never` and `${HERALD_IMAGE}`. Include an install target and host-specific readiness checks.

Run `systemctl daemon-reload`. Herald accepts digest changes within that repository. It fetches the image before restart. A failed start leaves the requested digest in place. Check the service journal before retrying. After a successful start, Herald removes older untagged images of that repository. It keeps the image before the update, every image in `/var/lib/herald/images/` and all tagged images. The `down` command stops and disables the unit.
