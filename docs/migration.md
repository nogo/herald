# Moving from Herald 5

The [upgrade command](deploy.md#upgrades) accepts existing Herald 6 installations only. Moving from Herald 5 needs a fresh host. There is no in-place conversion. Keep the v5 server running until the new one works.

1. Prepare the new host and [install Herald](../README.md#install).
2. Translate `config.yml` into [server.json and stacks/](config.md).
3. Set the secrets again with `sudo herald secret set`.
4. Copy the app data.
5. Push, approve, and test each route before you move DNS.

| Herald 5 | Now |
| --- | --- |
| `config.yml` | `server.json` |
| `auto_deploy`, `tag_pattern` | `release` |
| Compose file in the app repository, plus `override` | One `compose.yml` in the infrastructure repository |
| Caddy labels | `domain` and `port` |
| `limits`, `allow_private`, `native.allow`, `native.args`, `native.env` | Not available. [Fixed rules](config.md#runtimes) apply |
| Several units or `.volume` files per Quadlet stack | One `app.container`, with bind mounts for data |
| Status page, preview, `update_script` | Not available |

The Herald 5 guides are in Git under [v5.1.0](https://github.com/nogo/herald/tree/v5.1.0).

## Approval mode on Herald 6

Upgrades preserve the installed mode. Existing web hosts keep passkey enforcement. Choose `--local-approval` during a fresh installation. Omit domains and webhooks in this mode. Provision [host-managed Podman units](config.md#host-managed-podman) separately before the first push.
