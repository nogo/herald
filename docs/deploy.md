# Deploying: terms and flows

What happens between a push and a running app, and the words Herald uses for it. Docs, code, command output and commit messages use these words and no others.

## Four rules

1. **Every stack is a unit.** What is wrong with one stack never stops another.
2. **The first deploy needs a human.** No push starts an app that nobody has started on this server before.
3. **Check first, then deploy.** Everything that can stop a deploy is checked while the old version still runs.
4. **Every failure answers.** It goes back to whoever pushed, and `herald status` shows it until a deploy succeeds.

## Glossary

### Things

| Term | Meaning | Not |
|---|---|---|
| **server repo** | The git repo with `config.yml` that describes one server. | IaC repo, config repo |
| **app repo** | A GitHub repo with the code of one app. | |
| **stack** | One app as Herald deploys it: a source, a runtime, secrets and usually a domain. The unit of everything below. | app, service, project |
| **entry** | A stack's part of `config.yml`. | stack config |
| **route** | A domain on this server for a service on another machine. It deploys nothing. | |
| **source** | Where a stack's files come from: `repo:`, `path:` or `native:`. | |
| **runtime** | What runs the stack: Compose, Quadlet or native. | |
| **version** | What exactly is deployed: a commit, a tag or a SHA-256. | pin, ref |
| **record** | The file in which Herald keeps what it did with one stack. | stamp, state file |
| **receipt** | The answer to a push: what became of each stack it concerns. | report |
| **orphan** | A stack that runs on the server but has no entry any more. | leftover |
| **daemon** | `herald serve`, user `herald`. Receives pushes and decides. | |
| **helper** | `herald helper serve`, root. Holds the secrets and does what needs root. | |

### Actions

| Term | Meaning | Not |
|---|---|---|
| **trigger** | What starts Herald: a server push, an app push, a daemon start or a command. | event |
| **server push**, **app push** | A push to the server repo, or to an app repo. | config push, IaC push |
| **sync** | Read the server repo and compare every stack with its record. Follows a server push and a daemon start. | maintenance pass, reconcile |
| **deploy** | Bring one stack to a version. The first one and every later one use the same word. | redeploy, rollout |
| **check** | The first phase of a deploy. It leaves the running app alone. | preflight, guard |
| **step** | One named part of a deploy, such as `Compose up`. | stage |
| **approve** | A human runs `herald deploy <stack>` on the server. From then on, pushes may deploy the stack. | |
| **pin** | `sudo herald helper pin <stack>`: only root may deploy the stack. Never used for a version. | |

### How a stack compares with its record

| Term | Meaning |
|---|---|
| **new** | It has an entry, and no human has approved it. |
| **changed** | Its entry or its directory differs from the last version that was deployed, or the app may not run that version: a deploy `failed`, and none has worked since. A failed app push does not count, because only an app push may deploy an app repo's code. |
| **same** | Nothing to do. |
| **orphan** | It has no entry any more. |

### How a deploy ends

| Outcome | Ended in | The app | Push | What to do |
|---|---|---|---|---|
| **deployed** | — | The new version runs. | ✓ | Nothing. |
| **needs deploy** | check | Untouched. | ✓ | A human runs the command in the receipt. Nothing is wrong. |
| **blocked** | check | Untouched: the old version runs. | ✗ | Fix every reason in the receipt. |
| **failed** | deploy | **May be down.** | ✗ | Act now. |
| **deploying** | — | Not known yet. | pending | Wait. |

✓ on a push means that nothing went wrong, not that every stack was deployed.

**State** is something else: what the runtime says about the app right now, `running`, `degraded` or `stopped`. Herald always asks Docker or systemd for it and never stores it.

## One deploy

Every trigger ends in this one flow, for all three runtimes.

```
 trigger
   │
   ▼
 CHECK ─ the running app is not touched
   │
   │  may it?     approved by a human?
   │              may this trigger deploy it?          no ──► needs deploy
   │
   │  can it?     entry valid?
   │              every secret set?
   │              not pinned?                          no ──► blocked, with every reason
   │
   │  is it all   source fetched, files allowed?
   │  here?       image pulled or built?               no ──► blocked, with the reason
   ▼
 DEPLOY ─ the running app changes
   │
   │              place files and secrets
   │              start
   │              still running 10 seconds later?      no ──► failed at <step>
   ▼
 deployed
```

The quick checks all run before Herald reports, so one push shows every reason at once. The slow ones, which use the network, run only when the quick ones pass.

Only a real start shows a crash, a port in use or a broken migration. Everything else belongs in the check.

A stack has at most one deploy at a time, whoever started it. In the daemon, the newest request waits and replaces an older one that waits. A sync does not replace an app push: it waits for that deploy, which uses the new entry too. A command waits for the daemon and the other way round: they share a lock file in the stack's directory.

A stack with a `tag_pattern` stays on its tag. When a server push or a person deploys it, it gets the last tag that a push asked for, not the head of its branch.

### What each runtime checks

| Check | Compose | Quadlet | Native |
|---|---|---|---|
| Source | `repo:` fetched beside the running one; `path:` exists | `path:` exists | release downloaded, SHA-256 matches |
| Files allowed | an app repo's compose file does not reach the host | the helper accepts every unit, bind-mount paths are safe | |
| Image | pulled if it is not here, or built | pulled if it is not here | |
| Pin | cannot be pinned | asked | asked |

## Flows

### First deploy

1. You add the entry and push. The receipt says `needs deploy`. If a secret is missing, it names the secret too.
2. On the server, you set the secrets and run `sudo -iu herald herald deploy <stack>`. This approves the stack.
3. Check and deploy run in your terminal.

You approve the stack, not its version. If this deploy is `blocked` or `failed`, fix the cause and push: that push may deploy it.

A rebuilt server starts with no records, so every stack waits for you there. Restore the data first, then run `herald deploy --all`.

### Server push

1. The daemon pulls the server repo and reads `config.yml`.
2. It starts Caddy if something has a domain, and updates the webhooks on GitHub.
3. It compares every stack with its record.
4. It deploys each `changed` stack with `auto_deploy: true`. The others are `needs deploy`.
5. The receipt answers when the last deploy has ended.

The pull is fast-forward only. After a force-push it fails: the push is `blocked` as a whole, and the server keeps the previous config until you repair its clone.

### App push

1. GitHub calls the webhook. The daemon finds the stacks that follow this repo and branch, or whose `tag_pattern` matches the tag.
2. It deploys each of them. `auto_deploy` does not matter here: it is about server pushes.
3. The answer is the commit status `herald/<server>/<stack>`. An app repo can be public, so the status names the step and not the error.

GitHub does not repeat a webhook that found no daemon. That push deploys nothing, and `herald status` shows that the stack is behind its branch. It cannot tell for a stack with a `tag_pattern`: push the tag again under a new name, or deploy by hand.

### Daemon start

A sync, the same as after a server push. A deploy that the last stop interrupted counts as `failed`, and its commit on GitHub gets its ✗. If it came from the server repo, the sync deploys it again and its result replaces the ✗.

### Stop

`herald down <stack>` stops the app and takes the approval back. No push starts it again; `herald deploy <stack>` does. It stops what runs, even if `config.yml` already names another runtime for the stack.

### Rename and remove

Herald never stops or deletes an app because its entry is gone. It becomes an orphan, keeps running, and `herald status` names the command that removes it.

A rename is a removal and a new stack. The new one waits for its first deploy, so you can move the data before it starts.

### New secret value

Secrets are not in git, so a new value triggers nothing. It takes effect with the next deploy.

## When `config.yml` is wrong

| What is wrong | What stops | What goes on |
|---|---|---|
| The file is not YAML, or `server:` is invalid | every deploy | Every app runs. The previous config stays. |
| One entry is invalid | this stack: `blocked` | This app runs as its record says, and keeps its domain. Every other stack deploys. |
| Two stacks claim one domain | the one that does not have it yet; both, if neither has it | The app that has the domain keeps it. |
| `server.proxy` does not fit a stack's runtime | every deploy | A new proxy would cut that app off, so this counts as an error in `server:`. |

A broken entry is never treated as a missing one: that would make the app an orphan and take its domain away.

A route has no record. Its last working version is in `<data_dir>/routes.json`, so a broken route keeps its domain too.

The hook of a bare server repo rejects a push only in the cases that stop every deploy. Any other push lands, and its receipt says what is blocked. GitHub and a bare repo then behave the same.

## The record

One file per stack, `<services_dir>/<stack>/record.json`. No database.

```json
{
  "approved": "2026-12-01T09:12:00Z",
  "deployed": {
    "version": "main@abc1234",
    "entry": {"repo": "me/shop", "branch": "main", "domain": "shop.example.com"},
    "at": "2026-12-20T18:02:11Z"
  },
  "attempt": {
    "trigger": "app push",
    "version": "main@def5678",
    "commit": "def5678…",
    "step": "Compose up",
    "outcome": "failed",
    "message": "no such image",
    "started": "2026-12-22T10:00:00Z",
    "ended": "2026-12-22T10:00:41Z"
  },
  "broken": "app push"
}
```

- **`approved`**: when a human approved the stack. Missing after `herald down`.
- **`deployed`**: the last version that worked, with the entry it used. The entry names secrets and never holds a value.
- **`attempt`**: the last try. Herald writes it before each step, so an attempt without `ended` runs or was interrupted. `commit` is the pushed commit that waits for the answer.
- **`broken`**: the trigger of a deploy that `failed`, until one works. The app may still run the failed version, also after a later attempt was `blocked`.

It holds one attempt and no history, so it never grows. Only the herald user can read it, because an error can contain output of the app. If the file is lost, the app keeps running and the stack waits for a human again.

## Where the answer goes

| Trigger | Answer |
|---|---|
| server push, bare repo | the receipt, in the output of `git push` |
| server push, GitHub | commit status `herald/<server>` |
| app push | commit status `herald/<server>/<stack>` |
| command | the terminal, and exit code 1 for `blocked` and `failed` |
| daemon start | `herald status`; the commit status, if the start brought a new commit or ended an interrupted deploy |

In every case the record keeps the outcome, and `herald status` lists `failed` and `blocked` stacks first, each with the command that fixes it. It exits 1 while something needs action. A version that was `blocked` and then reverted in the server repo needs none: the app never left the old one.

## Open

- **Files of a path stack.** Its directory is a link into the server's clone, so the pull changes files that a container mounts from there, even if the stack is then `blocked`. A copy would fix that and break stacks that keep data beside their compose file.
- **The domain of a Quadlet or native stack.** Caddy follows `config.yml` at once, even if the stack is then `blocked` or waits for a person. A Compose stack's domain moves with its deploy.
- **A missed tag push.** Nothing reports it, see [App push](#app-push).
