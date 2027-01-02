# Architecture

One static binary, started in different roles by systemd and Git. No process polls, and no database exists.

```text
agent --ssh--> git hooks --> request -----+
github --> caddy --> webhook --> marker   |
you -----> caddy --> approvals --> decision
                                  |       |
                       systemd path unit starts the worker
                                  |
              +-------------------+-------------------+
              v                   v                   v
        docker compose       root helper         caddy routes
                         quadlet and native
```

| Unit | Account | Role |
| --- | --- | --- |
| Git hooks | `herald` | Check a push and create the request |
| `herald.approvals.service` | `hreview` | Passkey login, review page, decisions |
| `herald.webhook@.service` | `hhook` | Verify one signed event, then exit |
| `herald.drain.service` | `herald` | The worker: apply decisions and events, then exit |
| `herald.routes.service` | `caddy` | Reload routes, again when they change meanwhile |
| `herald-helper.service` | root | Secrets, stack users, units, firewall |

## Rules between the parts

- The parts exchange files, not calls. The worker publishes open requests. The approval service creates a directory `ID.approve` or `ID.reject`. Both use atomic operations.
- The journal is the only authority. The worker writes it before runtime work and again with the result. A file lock serializes all worker processes.
- A push or decision enters the journal before its marker goes, and leaves it when a pass over all stacks ends. A worker that dies in between loses nothing.
- The worker consumes every marker, valid or not. The worker moves unexpected files and nonempty directories to hidden `.invalid-*` names in the same directory. The path unit ignores those names and starts the worker while active markers remain.
- Each stack has 15 minutes, a pass has no limit. When the time is over, the worker stops its command and hangs up on the helper, and the helper drops that work. Otherwise the next stack would wait for its lock.
- `herald.drain.service` waits 2 seconds to collect a burst. The service disables its start limit so bursts can drain. The path unit has a separate trigger limit. If setup repeatedly fails before the delay, systemd can disable the path. See [worker recovery](deploy.md#worker-recovery).
- Caddy routes come from successful deploys in the journal, not from `stack.yml`. When a domain moves, it follows the stack that was deployed last. Caddy checks the complete file before it replaces the live one. A running Caddy survives a bad file, but after a reboot the approval page would be gone.
- Compose gets the stack directory below `compose/NAME/TREE` in the worker's data. Each version has a directory of its own, named by its Git tree, so a running container keeps the files it started with.
- The helper identifies callers by their kernel user ID. It parses each Quadlet unit and installs its own version of it.

## Operator commands

Each account owns its own files, so a command has to run as the right one. When root calls Herald, it starts itself again as `herald` or `hreview`. The `herald` process gets a pipe and a session of its own, never root's terminal. A compromised worker could otherwise read what root types, or type into root's shell. Keep this for every new command.

`status` reads the journal, the worker lock and the infrastructure repository. It does not ask the runtimes.

## Packages

| Package | Owns |
| --- | --- |
| `install` | Install and upgrade commands, embedded systemd units |
| `cmd` | Helper, secret, credential launcher and version commands |
| `internal/server` | Stack definitions, routes, journal, release policy, worker and webhook |
| `internal/approval` | WebAuthn, review page and decision files |
| `internal/helper` | Privileged operations and their policy |
| `internal/secrets` | Encrypted store |
| `internal/config` | Types and rules shared by worker and helper |
| `internal/atomicfile` | File writes that survive a power cut |
| `internal/sockhttp` | JSON calls over a Unix socket |

`internal/approval` must not import the worker, the helper or the secret store. `mise run boundaries` checks this.

## Local approval

The installer omits the HTTP sockets and Caddy integration. The operator runs `sudo herald approve SHA`. Git resolves the prefix as `herald`. The process switches to `hreview` to display the request and record the decision. This one keeps the terminal, because it reads the answer there. Then it follows the journal as `herald` until the worker is done. Both modes use the same journal checks and worker.

For host-managed Podman, the helper checks the root-owned unit and environment file, fetches the approved digest, updates the file and restarts the unit.
