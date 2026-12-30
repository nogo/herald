# Herald

Deploy apps on one Linux server with a Git push and one binary. An agent proposes changes to the server. You read the diff and approve it with your passkey or in a local operator session. Each app then follows its own release policy.

- **Infrastructure** is `server.json` and `stacks/` in a bare Git repository on the server. Nothing changes without your approval.
- **Apps** stay in their own GitHub repositories. They release on push, on a version tag, by hand, or after approval.
- **Runtimes** are Podman Quadlet, a sandboxed native binary, Docker Compose, or a [host-managed Podman service](docs/config.md#host-managed-podman).

## Prepare the host

Herald does not provision or harden Linux. Your infrastructure script does. It must provide:

- systemd, Git, sudo and `runuser`. Herald is tested on Debian 13.
- Native Caddy 2.11 or newer: `/usr/bin/caddy`, the `caddy` account and `caddy.service`. Herald takes over this service. Debian 13 ships 2.6, so use [Caddy's own apt repository](https://caddyserver.com/docs/install#debian-ubuntu-raspbian).
- OpenSSH that [accepts the herald account](docs/config.md#ssh-access).
- DNS for the approval domain, and open ports 80 and 443.
- The runtimes you use: Podman and nftables for Quadlet, Docker with Compose for Compose. Native apps need only systemd.

## Install without Caddy

If the host already serves HTTPS, skip Caddy, the approval domain and the web installation below. After verifying the binary, run `./herald install lab --local-approval agent.pub` as root. Replace `lab` with the server ID.

This mode has no enrollment, HTTP listener, application routes or GitHub webhook. Keep the operator login separate from the Git key. [Review each proposal in a root terminal](docs/deploy.md#local-approval).

## Verify a release

Use the [GitHub CLI](https://cli.github.com/manual/gh_attestation_verify) on your workstation. Choose a published v6 tag and the server architecture, `amd64` or `arm64`. In an empty directory, run the following commands. Stop if verification fails.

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

Copy `herald_linux_ARCH/herald` to the server outside `/usr/local/bin`. For Herald 5, use the [migration guide](docs/migration.md).

## Upgrade Herald 6

From a verified new release, run `sudo ./herald upgrade`. The command updates the binary and managed units together. Read [upgrade and recovery](docs/deploy.md#upgrades) before replacing any files.

## Install

Build with `mise run build` on Linux, or verify a Linux release. Copy the binary and the agent's Ed25519 **public** key to the host. Run the installer in a private terminal, because it prints your enrollment code.

```sh
sudo ./herald install lab review.example.com agent.pub
```

Open https://review.example.com/ within ten minutes and create your passkey with the code. If the code expired, run `sudo herald enroll` for a new one.

Two options grant more access:

- `--with-docker` adds the worker to the docker group, for Compose stacks. **This access is equivalent to root.**
- `--webhook` starts the [GitHub webhook](docs/config.md#github-webhook) receiver. Create its credential first.

The installer accepts only a fresh host. There is no in-place conversion from Herald 5 and no uninstaller. To start again, rebuild the host.

## Deploy

Start from [examples/server](examples/server). For a first push without Docker or GitHub, keep only the `cache` stack. Set `server` to the ID from the install command.

```sh
git remote add lab herald@review.example.com:/var/lib/herald-server/server.git
git push lab main
```

The push prints a link. Sign in, read the diff and confirm with your passkey or in a local operator session. Then check the result on the server:

```sh
sudo herald
```

## Read next

| Guide | For |
| --- | --- |
| [Configuration](docs/config.md) | `server.json`, runtimes, secrets, SSH, webhook |
| [Deploy flows](docs/deploy.md) | Approvals, releases, commands, recovery, upgrades |
| [Security](docs/security.md) | Who can do what, and what you must protect |
| [Architecture](docs/architecture.md) | Processes, accounts and packages |
| [Migration](docs/migration.md) | Moving from Herald 5 |

To work on Herald, read [AGENTS.md](AGENTS.md) and run `mise run check`.
