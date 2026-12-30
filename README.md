# Herald

Deploy apps on one Linux server with a Git push and one binary. An agent proposes changes to the server. You read the diff and approve it with your passkey or in a root terminal. Each app then follows its own release policy.

- **Infrastructure** is `stacks/`, one directory per stack, in a bare Git repository on the server. Nothing changes without your approval.
- **Apps** stay in their own GitHub repositories. They release on a push, on a version tag, by hand or after approval.
- **Runtimes** are Podman Quadlet, a sandboxed native binary, Docker Compose, or a [host-managed Podman service](docs/config.md#host-managed-podman).

## Prepare the host

Herald does not provision or harden Linux. Your infrastructure script does. It must provide:

- systemd, Git, sudo and `runuser`. Herald is tested on Debian 13.
- To approve with a passkey, native Caddy 2.11 or newer: `/usr/bin/caddy`, the `caddy` account and `caddy.service`. Herald takes over this service. Debian 13 ships 2.6, so use [Caddy's own apt repository](https://caddyserver.com/docs/install#debian-ubuntu-raspbian).
- OpenSSH that [accepts the herald account](docs/config.md#ssh-access).
- With Caddy, DNS for the approval domain and open ports 80 and 443.
- The runtimes you use: Podman and nftables for Quadlet, Docker with Compose for Compose. Native apps need only systemd.

## Verify a release

Use the [GitHub CLI](https://cli.github.com/manual/gh_attestation_verify) on your workstation. Choose a [v6 release](https://github.com/nogo/herald/releases) and the server architecture, `amd64` or `arm64`. In an empty directory, run the following commands. Stop if verification fails.

```sh
tag=v6.0.0
arch=amd64
archive="herald_linux_${arch}.tar.gz"
gh release download "$tag" --repo nogo/herald --pattern "$archive"
gh attestation verify "$archive" --repo nogo/herald \
  --signer-workflow nogo/herald/.github/workflows/release.yml \
  --source-ref "refs/tags/$tag" &&
  tar -xzf "$archive"
```

Copy `herald_linux_ARCH/herald` to the server, but not into `/usr/local/bin`. To build from source instead, run `mise run build` on Linux and copy `bin/herald`.

## Install

Herald needs a fresh host. If the server runs Herald 5, read the [migration guide](docs/migration.md) first. There is no uninstaller. To start again, rebuild the host.

Copy the agent's Ed25519 **public** SSH key to the server as `agent.pub`. In both commands, `lab` is the server ID. Choose your own.

### With a passkey

Run the installer in a private terminal, because it prints your enrollment code.

```sh
sudo ./herald install lab review.example.com agent.pub
```

Open https://review.example.com/ within ten minutes and create your passkey with the code. If the code expired, run `sudo herald enroll` for a new one.

Two options grant more access:

- `--with-docker` adds the worker to the docker group, for Compose stacks. **This access is equivalent to root.**
- `--webhook` starts the [GitHub webhook](docs/config.md#github-webhook) receiver, which releases apps on a push or tag. Create its credential first.

### Without Caddy

If the internet cannot reach the host, or another web server already uses its ports, approve in a root terminal instead. You need no Caddy and no approval domain.

```sh
sudo ./herald install lab --local-approval agent.pub
```

This mode has no routes and no GitHub webhook, so you release each app with `sudo herald deploy NAME`. `--with-docker` works here too. Keep your own login separate from the agent's key. [Review each push in a root terminal](docs/deploy.md#local-approval).

## Deploy

Copy the content of [examples/server](examples/server) into a new Git repository and commit it on `main`. For a first push without Docker or GitHub, keep only `stacks/cache`.

```sh
git remote add lab herald@review.example.com:/var/lib/herald-server/server.git
git push lab main
```

Before the first push, `sudo herald` on the server prints both commands with its own address. The push prints a link, or a command on a server without Caddy. Read the diff and approve it. Then check the result on the server:

```sh
sudo herald
```

## Upgrade Herald 6

[Verify the new release](#verify-a-release), then run `sudo ./herald upgrade` from its directory. The command updates the binary and managed units together. Read [upgrade and recovery](docs/deploy.md#upgrades) before replacing any files.

## Read next

| Guide | For |
| --- | --- |
| [Configuration](docs/config.md) | `stack.yml`, routes, runtimes, secrets, SSH, webhook |
| [Deploy flows](docs/deploy.md) | Approvals, releases, commands, recovery, upgrades |
| [Security](docs/security.md) | Who can do what, and what you must protect |
| [Architecture](docs/architecture.md) | Processes, accounts and packages |
| [Migration](docs/migration.md) | Moving from Herald 5 |
| [Decisions](docs/decisions.md) | Why Herald works this way, and what it leaves out |

To work on Herald, read [AGENTS.md](AGENTS.md) and run `mise run check`.
