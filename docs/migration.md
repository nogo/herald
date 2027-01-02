# Moving from Herald 5

The [upgrade command](deploy.md#upgrades) accepts existing Herald 6 installations only. Moving from Herald 5 needs a fresh host. There is no in-place conversion. Keep the v5 server running until the new one works.

1. Prepare the new host and [install Herald](../README.md#install).
2. Translate each stack of `config.yml` into [one directory below stacks/](config.md).
3. Set the secrets again with `sudo herald secret set`. On the v5 server, `sudo herald secret get KEY` prints an old value. **Do this before the first deploy.** Herald creates a missing secret, and a new key or password does not fit the old data.
4. Copy the app data.
5. Push, approve, and test each route before you move DNS.

Before moving a local port to another stack, confirm that `sudo herald down NAME` succeeded or deploy the old stack on another port.

For a Compose stack with an app repository, put `image: '@IMAGE@'` on a service that stays up. If only the database stays up and every service using the release image exits, Herald reports a failed start. If a migration runs in its own container, the app [must wait for it](config.md#runtimes).

| Herald 5 | Now |
| --- | --- |
| `config.yml` | `stacks/NAME/stack.yml`, one per stack. The ACME email and other global options go into `/etc/herald/Caddyfile` |
| `auto_deploy`, `tag_pattern` | `release` |
| Compose file in the app repository, plus `override` | One `compose.yml` in the stack directory, with every file it needs |
| `key`, `target`, `type`, `generate` and `length` of a secret | `NAME: manual`, or an encoding. The name is the variable |
| `/opt/deploy/NAME` | `docker compose -p herald-NAME exec` works without any file |
| Caddy labels | `routes`, with a `.caddy` file for more than an address |
| `limits`, `allow_private`, `native.allow`, `native.args`, `native.env` | Not available. [Fixed rules](config.md#runtimes) apply |
| Status page, preview, `update_script` | Not available |

The Herald 5 guides are in Git under [v5.1.0](https://github.com/nogo/herald/tree/v5.1.0).

## Approval mode on Herald 6

Upgrades preserve the installed mode. Existing web hosts keep passkey enforcement. Choose `--local-approval` during a fresh installation. Omit domains and webhooks in this mode. Provision [host-managed Podman units](config.md#host-managed-podman) separately before the first push.
