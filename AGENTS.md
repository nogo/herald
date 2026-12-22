# Herald — agent instructions

A deploy daemon for one server: `git push` runs apps on Docker Compose, Podman Quadlet or as sandboxed binaries. One Go binary, no database, no dashboard.

This file is for work on Herald itself. To use Herald on a server, read `site/llms.txt`.

## Read first

- `docs/project.md`: the goal and the non-goals. If a change doesn't serve it, it doesn't belong.
- `docs/next.md`: open ideas, what automation may and must not do, and what is decided against. Don't reopen a decision in code; propose it.
- `docs/deploy.md`: the glossary and every deploy flow. Use its terms in code, output, docs and commits.
- `docs/architecture.md`: the packages and which may import which.
- `docs/security.md`: who is trusted with what. Read it before any change to `internal/helper`, webhooks or secrets.
- `CODING_STANDARDS.md`: how the Go is written and tested.

## Stack

- Go, pinned in `mise.toml`, one static binary. Four direct dependencies; a new one needs a reason the standard library can't meet.
- `mise run check` runs everything CI runs. It must pass before a change is done.
- `git`, `docker` and `systemctl` are faked by scripts on `PATH` in tests. A change to `internal/helper` also needs a run on a real systemd: use a throwaway container, never the machine you work on.

## Rules

- **The daemon never sees a stack's secret or an app's output**, except on a server with Docker. The helper decides, and its errors reach the daemon and the pusher.
- **Say what is known.** Submitted is not deployed. A result that nobody has seen yet is `pending`.
- **Three runtimes, one promise.** What works on one works on all, or the docs say why not.
- **Docs change with behaviour**: `docs/config.md` for a field, `docs/migration.md` for anything an upgrade changes, `site/llms.txt` for what an agent on a server must know. The examples are tested.
- **No secrets and no real server names** in files, commits or fixtures.
- Commits: `area: imperative summary`, never `feat:` or `fix:`. Commit, push and tag only when Danilo says so: a push to `main` publishes the site, a tag publishes a release.
