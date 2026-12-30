# Release checks

## Rehearse locally

Run as an ordinary user on Linux with GNU tar and coreutils.

```sh
mise run check
mise run build
mise run package
(cd dist && sha256sum -c checksums.txt)
```

Packaging creates both Linux archives without publishing. A modified worktree produces a development build. An untagged commit also produces a development build. Test the binaries extracted from the archives, including their version, installer and upgrade commands.

## Before the first v6 tag

- Review the diff against v5.1.0, including new files. Confirm the infrastructure bootstrap provides Caddy 2.11 or newer, allows the restricted SSH key and no longer calls the retired installer.
- Install on a fresh Debian 13 host. Use a public test domain and a disposable GitHub repository. Check the certificate from another machine.
- Enroll a passkey. Push the example over SSH. Check that the link shows no changes before login. Reject the first proposal. Approve a newer commit and confirm the result after startup.
- Send a real GitHub push. Check automatic deployment, then switch to approval. Confirm that a newer commit needs its own decision. Check that a stopped stack stays stopped.
- Restart the host. Check the app, routes, approval page and webhook. Upgrade from an earlier v6 build and confirm that the passkey, approved commit, holds and app data remain intact.
- On GitHub, turn on private vulnerability reporting, because [SECURITY.md](../SECURITY.md) links to its form. Check that the repository description and topics fit version 6.
- Exercise the chosen runtimes on their target architectures. Emulation checks command startup only.

## Publish

A push to main publishes site changes. A pushed version tag starts the release workflow. Obtain permission for each. Use a clean, reviewed commit. Push the v6.0.0 tag together with main, because the README downloads that release. Include this warning in the annotated v6.0.0 tag.

> **Herald 6 requires a fresh host.** Keep Herald 5 running while you migrate. The old installer URL is retired. The new installer takes over a dedicated native Caddy service. Follow the [migration guide](https://github.com/nogo/herald/blob/v6.0.0/docs/migration.md). The upgrade command applies only to existing Herald 6 installations.

The workflow checks the project, packages both architectures, tests the amd64 CLI, attests the archives and publishes those same files. After publication, follow the [download verification steps](../README.md#verify-a-release) for each architecture.
