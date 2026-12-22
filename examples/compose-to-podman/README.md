# Move one app from Compose to Podman

Vaultwarden moves to Podman and runs as its own user, without root and behind a firewall. The other stack, `hello`, stays on Compose and keeps running. Data, domain and secret stay the same.

`1-compose/` is the server repo before the move, `2-podman/` after it. This is the whole difference:

| | Before | After |
|---|---|---|
| `config.yml` | `type: env` on the secret | `runtime: quadlet` and `upstream: host:8222`; the secret's `target` names a Podman secret |
| `vaultwarden/` | `compose.yml` | `vaultwarden.container` and `vaultwarden.network` |

## Before you start

- Install Podman 5 or later and nftables, then run Herald's installer again.
- Check that Docker's bridge has the address the unit publishes on: `docker network inspect bridge -f '{{(index .IPAM.Config 0).Gateway}}'` prints `172.17.0.1`. If not, change `PublishPort=`.
- Know that the image can run without root. This one can, once it listens on a port above 1024.

## 1. On the server: stop the app and hand over its data

```sh
sudo -iu herald herald down vaultwarden
sudo cp -a /srv/vaultwarden /srv/vaultwarden.bak
sudo useradd --system --no-create-home --home-dir /nonexistent \
  --shell /usr/sbin/nologin --user-group herald-vaultwarden
sudo chown -R herald-vaultwarden: /srv/vaultwarden
```

Herald creates the user `herald-<stack>` on the first deploy. Here it must exist earlier, because it has to own the data before the app starts.

## 2. On your laptop: change the repo and push

Replace `vaultwarden/compose.yml` with the two files from `2-podman/vaultwarden/`, and change the stack in `config.yml` as shown there. Then push:

```text
$ git push
remote: herald: success a2073a2
remote:   vaultwarden: needs deploy: stopped with herald down; on the server, sudo -iu herald herald deploy vaultwarden
remote: herald-receipt: {"commit":"a2073a2…","outcome":"success",…}
```

You stopped the app, so no push starts it again. Do that on the server:

```sh
sudo -iu herald herald deploy vaultwarden
```

If it says `blocked` or `failed`, it also says why. Fix it and push again, or go back. From here on, pushes deploy the app.

## 3. Check, then clean up

```sh
curl -sI https://vault.example.com | head -1
sudo podman ps
```

When you are sure, delete what the Compose deploy left on the server. The `.env` holds the admin token in plain text.

```sh
sudo rm -r /srv/vaultwarden.bak
sudo rm /opt/deploy/vaultwarden/.env /opt/deploy/vaultwarden/compose.override.yml
```

## Go back

Stop the Podman version, revert, and start the Compose one:

```sh
sudo -iu herald herald down vaultwarden     # on the server
git revert HEAD && git push                 # on your laptop
sudo -iu herald herald deploy vaultwarden   # on the server
```

The Compose container runs as root, so it can read the data whoever owns it.

Every rule for the unit files is in the [config reference](../../docs/config.md#runtime-quadlet--stacks-as-podman-units).
