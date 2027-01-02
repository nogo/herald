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

## Before a version tag

- Review the diff against the last tag, including new files. Confirm that `README.md` downloads the new version and that the [upgrade notes](deploy.md#upgrades) say what the operator must do.
- Confirm that the infrastructure bootstrap provides Caddy 2.11 or newer and allows the restricted SSH key.
- GitHub runs the workflow on Ubuntu, not on Debian. Run the rehearsal there too. If the workflow fails after the push, a security fix is public without a release.
- Install on a fresh Debian 13 host. Use a public test domain and a disposable GitHub repository. Check the certificate from another machine.
- Enroll a passkey. Push the example over SSH. Check that the link shows no changes before login. Reject the first proposal. Approve a newer commit and confirm the result after startup.
- Send a real GitHub push. Check automatic deployment, then switch to approval. Confirm that a newer commit needs its own decision. Check that a stopped stack stays stopped.
- Restart the host. Check the app, routes, approval page and webhook. Upgrade from an earlier v6 build and confirm that the passkey, approved commit, holds and app data remain intact.
- Exercise the chosen runtimes on their target architectures. Emulation checks command startup only.

## Publish

A push to main publishes site changes. A pushed version tag starts the release workflow. Obtain permission for each. Use a clean, reviewed commit. Push main and the tag in one step, because the README downloads that release.

```sh
git push --atomic origin main vMAJOR.MINOR.PATCH
```

Use an annotated tag. Its text opens the release notes. Start with what the operator must do.

The workflow checks the project, packages both architectures, tests the amd64 CLI, attests the archives and publishes those same files. After publication, follow the [download verification steps](../README.md#verify-a-release) for each architecture.
