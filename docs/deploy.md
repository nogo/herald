# Deploy flows

A stack is one named workload. Infrastructure is `server.json` and `stacks/`. A release is one commit of an app repository.

## Infrastructure

1. The agent pushes to `main`. Git refuses a push that is not a fast-forward, does not parse, or breaks a rule for units.
2. The push prints a link. Nothing runs yet.
3. You sign in with your passkey and read the diff against the last approved commit.
4. You approve or reject. Each decision needs your passkey again.
5. The worker checks that the request is current and has not expired. Then it deploys the stacks that changed.

A newer push replaces the open request. Until you approve, app releases use the last approved infrastructure.

## App releases

A push or tag on GitHub wakes the worker. It releases the stacks that follow this branch or tag, by their [release policy](config.md#app-releases).

For `approval`, open the approval page yourself. Herald sends no notification. The request names the commit and links to GitHub, where you read the change. If the branch moves before the release, the new commit needs its own approval.

## Commands

Run them on the server as the worker: `sudo -u herald herald COMMAND`.

| Command | Effect |
| --- | --- |
| `status` | Shows the approved commit, open requests, results and holds |
| `sync` | Applies approved infrastructure, retries failed stacks and renews an expired request. Skips unchanged stacks |
| `deploy NAME` | Releases the current commit, or requests approval. Resumes a stopped stack |
| `down NAME` | Stops the stack and holds it across pushes |

A held stack with the `approval` policy stays stopped until you approve its release.

To remove a stack, run `down NAME` first. Then delete it from the repository. Herald never stops a stack because its definition is gone.

## Results

| Outcome | Meaning |
| --- | --- |
| `pending` | Work started and has no result. After a crash, run `sync` |
| `deployed` | The runtime confirmed the start, and the app still ran 5 seconds later |
| `failed` | The new version did not start. `last-success` names the version before it |
| `awaiting approval`, `rejected` | The current commit has no approval |
| `stopped`, `stop failed` | The result of `down` |

`deployed` does not prove that the public URL works. Herald does not roll back. Push a fix, or revert and push.

Where to look when something fails:

- Worker: `journalctl -u herald.drain.service`
- Caddy routes: `journalctl -u herald.routes.service`
- App output: `journalctl -u NAME` for Quadlet, `journalctl -u herald-NAME` for native, `docker compose -p herald-NAME logs` for Compose

Herald keeps app output out of its own log. It may contain secrets.

## Recovery

- **Request expired.** Requests live for 24 hours. Run `sync` for infrastructure or `deploy NAME` for an app.
- **Rejected by mistake.** For infrastructure, push a new commit. For an app, run `deploy NAME`.
- **Reboot.** Stacks start again by themselves. A Quadlet unit needs `WantedBy=default.target`, a Compose service needs `restart`. The helper restores the firewall before Quadlet stacks start.
- **Lost passkey.** On the server, as root: remove `/var/lib/herald-review/operator.json`, restart `herald.approvals.service`, then run `sudo -u hreview herald enroll`. Root access is the only way back in, so keep it separate from the passkey.
- **Lost journal.** Without `/var/lib/herald-server/journal.json`, nothing is approved. Running apps continue. Run `sync` and approve again.

Back up these paths, encrypted:

| Path | Holds |
| --- | --- |
| `/var/lib/herald-server` | Repository and journal |
| `/var/lib/herald-review/operator.json` | The public part of your passkey |
| `/var/lib/herald` | Secret store and its key |
| App data | Volumes and `/var/lib/private/herald-NAME` |

`sudo herald helper seal-key` binds the store key to this machine. Save the plain key offline first, or a new machine cannot read the backup.

## Upgrades

Replace the binary, then restart the two long-running services. Apps keep running.

```sh
sudo install -m 755 herald /usr/local/bin/herald
sudo systemctl restart herald-helper.service herald.approvals.service
```

This does not update unit files. If release notes mention a unit change, copy the unit from `install/units`.
