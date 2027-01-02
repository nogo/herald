# Deploy flows

A stack is one named workload. Infrastructure is `stacks/`, with one directory per stack. A release is one commit of an app repository.

## Local approval

On a host installed with `--local-approval`, a push prints a command with twelve digits. Sign in yourself, not as the agent, and run it in an interactive terminal, such as `sudo herald approve abc1234def56`. At least seven digits must name exactly one commit, and this commit must have an open request.

Read the full revision and diff. Type `yes` to submit or press Enter to cancel. Herald then waits for the worker and shows the result. Ctrl-C stops only the waiting. Use `sudo herald review [ID]` to reject a proposal or decide an app release. Local hosts have no webhook, so apps never release by themselves. Run `sudo herald deploy NAME` to release the current commit of an app. With the `approval` policy, this opens a request for `review`.

## Infrastructure

On web hosts, follow these steps.

1. The agent pushes to `main`. Git refuses a push that is not a fast-forward, does not parse, changes the runtime of a stack, or breaks a rule for units, mounts or routes.
2. The push prints a link. Nothing runs yet.
3. You sign in with your passkey and read the diff against the last approved commit.
4. You approve or reject. Each decision needs your passkey again.
5. The worker checks that the request is current and has not expired. Then it deploys the stacks that changed.

A newer push replaces the open request. Until you approve, app releases use the last approved infrastructure.

## App releases

With the [webhook](config.md#github-webhook), a push or tag on GitHub wakes the worker. It releases the stacks that follow this branch or tag, by their [release policy](config.md#app-releases).

Without the webhook, run `deploy NAME`. `sync` does not look for new commits of a stack that is already deployed.

For `approval`, open the approval page yourself. Herald sends no notification. The request names the commit and links to GitHub, where you read the change. If the branch moves before the release, the new commit needs its own approval.

## Commands

Run `sudo herald` on the server. It shows first what needs you, each with the reason and the next command, and then every other stack. Use `sudo herald COMMAND` for the rest. Herald changes to the right account itself. A caller without root can use `sudo -u herald herald COMMAND`.

| Command | Effect |
| --- | --- |
| `status` | The same news as `herald` alone |
| `sync` | Applies approved infrastructure, retries failed stacks and renews an expired request. Skips unchanged stacks |
| `deploy NAME` | Releases the current commit, or requests approval. Resumes a stopped stack |
| `down NAME` | Stops the stack and holds it across pushes |

`sudo herald help` lists the other commands, such as `secret`, `enroll` and `helper pin`.

One stack may take 15 minutes. If a build hangs, that stack fails and the next one starts. An operation waits up to 30 minutes for another one to end.

`deploy`, `down` and `sync` wait for the result. Ctrl-C stops the operation, and `sudo herald` shows what is unfinished. The exit code is 1 after a failure or an interrupted operation. An open request is not a failure.

In a pipe or a log, the output has no drawing and no colors. `NO_COLOR=1` turns off the colors in a terminal.

A held stack with the `approval` policy stays stopped until you approve its release. If a resume fails, the hold stays in place. Retry with `deploy NAME`.

To remove a stack, run `down NAME` first. Then delete it from the repository. Herald never stops a stack because its definition is gone.

## Results

| `sudo herald` says | Meaning |
| --- | --- |
| `approved, but never deployed` | A `manual` stack waits for its first `deploy NAME` |
| `an approved change waits` | You approved a change of a `manual` stack. The old version runs until `deploy NAME` |
| `deploying` | A worker is busy with it now |
| `deploy was interrupted` | The worker stopped before it had a result. Run `deploy NAME` |
| `the worker stopped before it reached every stack` | Approvals and pushes are kept. Run `sync` |
| `was pushed, but has no request` | Git took the push, but the hook ended before it opened the request. Run `sync` |
| `deployed` | The runtime confirmed the start, and the app still ran 5 seconds later |
| `failed` | Herald could not read the app repository, or the new version did not start. The line says why and when. `last good` names the version before it. `not done after 15 min` means that the time ran out. Fix the cause and run `sync`, or `deploy NAME` for a `manual` stack |
| `waits for approval`, `rejected` | The current commit has no approval |
| `stopped`, `could not be stopped` | The result of `down` |
| `no longer in the infrastructure` | You deleted the stack from the repository. If it still runs, `down NAME` stops it |

Below each stack, `sudo herald` lists its live routes. Commits show their first 7 digits. `deployed` does not prove that the app still runs or that the public URL works. Herald does not roll back. Push a fix, or revert and push.

Where to look when something fails:

- Worker: `journalctl -u herald.drain.service`
- Caddy routes: `journalctl -u herald.routes.service`
- Webhook: `journalctl -u 'herald.webhook@*'`. systemd forgets a failed receiver, so `systemctl --failed` does not list it
- Image build: the `docker buildx history logs ID` that `sudo herald` shows below the failed stack
- App output: `journalctl -u NAME` for Quadlet, `journalctl -u herald-NAME` for native, `docker compose -p herald-NAME logs` for Compose

Herald keeps app output out of its own log. It may contain secrets. When Docker fails, Herald quotes only the last line, which says why, and writes the name of a secret instead of its value.

## Recovery

- **GitHub was unreachable.** The stack shows `failed`, and the old version keeps running. Run `sync`, or `deploy NAME` for a `manual` stack. For `approval` stacks, `sync` opens a new request.
- **Request expired.** Requests live for 24 hours. Run `sync` for infrastructure or `deploy NAME` for an app.
- **Rejected by mistake.** For infrastructure, push a new commit. For an app, run `deploy NAME`.
- **Reboot.** Stacks start again by themselves. A Quadlet unit needs `WantedBy=default.target`, a Compose service needs `restart`. The helper restores the firewall before Quadlet stacks start.
- **Lost passkey.** On the server, as root: remove `/var/lib/herald-review/operator.json`, restart `herald.approvals.service`, then run `sudo herald enroll`. Root access is the only way back in, so keep it separate from the passkey.
- **Herald cannot write the routes.** The new process can still be running. Herald records a failure and keeps the previous successful revision. Fix the write error and retry the deployment. If `down` could not remove a route, retry `down NAME`.
- **Caddy refuses the routes.** The stack shows `failed`, or the worker says `kept the old routes`. The live routes did not change. Fix the `.caddy` file or `/etc/herald/Caddyfile`, then run `sync`.
- **Herald's data belongs to an app.** In v6.0.0, a native stack named `server`, `review`, `requests`, `decisions` or `routes` took over Herald's directory of that name. Move it back as root. This example is for `server`. For `review`, the owner is `hreview`.

  ```sh
  sudo systemctl disable --now herald-server.service
  sudo rm /var/lib/herald-server /etc/systemd/system/herald-server.service
  sudo mv /var/lib/private/herald-server /var/lib/herald-server
  sudo chown -R herald:herald /var/lib/herald-server
  sudo systemctl daemon-reload
  ```

  The app could change these files. Check them, then give the stack another name.
- **Lost journal.** Without `/var/lib/herald-server/journal.json`, nothing is approved. Running apps continue. Run `sync` and approve again.

Back up these paths, encrypted:

| Path | Holds |
| --- | --- |
| `/var/lib/herald-server` | Repository and journal |
| `/var/lib/herald-review/operator.json` | The public part of your passkey |
| `/var/lib/herald` | Encrypted secrets |
| `/var/lib/systemd/credential.secret` | The key of these secrets |
| App data | Volumes and `/var/lib/private/herald-NAME` |

**Without the key, nobody can read the secrets.** Keep it apart from the other paths, or a thief of one backup has both. On a new machine, restore the key before you use a secret. It replaces the key of that machine, so encrypt its other credentials again, such as the webhook secret.

### Worker recovery

If a decision stays queued or the terminal reports that the worker did not start, check both units.

```sh
sudo systemctl status herald.drain.path herald.drain.service
sudo journalctl -b -u herald.drain.path -u herald.drain.service
```

If the path shows `trigger-limit-hit`, find the first service error. For example, systemd can fail to start the worker as `herald` before the retry delay. Fix the cause first. If you changed a unit, run `sudo systemctl daemon-reload`. Keep the trigger limit in place.

```sh
sudo systemctl reset-failed herald.drain.service herald.drain.path
sudo systemctl start herald.drain.path
sudo systemctl status herald.drain.path
sudo herald status
```

The path starts the worker for queued decisions and pushes. Let it finish before you retry. Check the revision and result with `sudo herald status`. If a request expired, follow the renewal instructions above. Leave the queue files in place.

## Upgrades

On a Herald 6 host, verify the new release and unpack it outside `/usr/local/bin`. Run the new binary from that directory.

```sh
sudo ./herald upgrade
```

A web host needs Caddy 2.11 or newer. Upgrade its package first and check that `caddy.service` restarted. While the old process still runs, new routes cannot load.

Herald validates the Caddy configuration and packaged units. If a deployment holds the worker lock, wait for it to finish and retry.

Herald replaces the executable, managed systemd units, Caddy service override and tmpfiles rules. Use separate systemd drop-ins for local settings. The command keeps your Caddyfile, SSH key, passkey registration, repository, secrets and app data. It preserves the optional webhook socket's active state.

The helper and approval service restart. Sign in again to review pending changes. Running apps keep their current units. To apply new native sandbox rules to an existing app, run `sudo herald deploy NAME` when you can restart it. Do the same for a Quadlet stack whose `.network` file changed under v6.0.0, because that version never applied such a change.

Versions after v6.0.0 refuse more in files that Herald reads: no-break spaces, emoji with U+FE0F, and placeholders in the upstream, proxy or `dynamic` lookup of a `.caddy` file. This also counts for the revision that you approved before. After the upgrade, run `sudo herald sync`, and then push an empty commit from your infrastructure repository:

```sh
git commit --allow-empty -m "Check all files"
git push lab main
```

`sync` skips the files of unchanged stacks, but a push checks all of them. If Herald names a file, correct it, push again and approve. If it accepts the empty commit, your files are fine, and you can reject that request. **A live route with such a placeholder stays open until you replace it.** If a `stack.yml` has a refused character, no stack deploys until then. Running apps and the other routes stay as they are.

They also refuse two Quadlet files that generate the same service, such as `mail.network` and `mail-network.container`. If two running stacks have such files, the next deploy of either one fails and names both. Rename one of them.

If activation fails, Herald restores the previous files and tries to restart the services. Check `systemctl --failed` and the journal if recovery fails. After a power loss, inspect any adjacent `.herald-old` backups and `.herald-new` files before retrying. Herald refuses to overwrite these files. The upgrade never reverts app releases.
