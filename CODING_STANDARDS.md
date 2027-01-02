# Coding standards

Base: [Effective Go](https://go.dev/doc/effective_go) and [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments). Where this file is silent, they apply.

What herald is, its package map and its invariants live in [docs/architecture.md](docs/architecture.md) and [docs/project.md](docs/project.md). This file covers how the Go is written.

## Check

`mise run check` — vet, gofmt check, `go mod tidy` diff, `go test -race -count=1 ./...`, staticcheck, the package boundary check and a build for macOS. CI runs the same command before a release, but skips staticcheck because it is not installed there. Run the check on a machine that has it. Must pass before a change is done.

## Measure

Tools run through `go run` at a pinned version, so nothing needs installing.

- Cognitive complexity: `go run github.com/uudashr/gocognit/cmd/gocognit@v1.2.2 -top 20 ./internal/<pkg>/`
- Duplication: `go run github.com/mibk/dupl@v1.1.0 -t 100 ./internal ./cmd`
- Mutation score for one package: `go run github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0 unleash ./internal/<pkg>`
- Flakiness: `go test -race -count=20 -shuffle=on ./internal/<pkg>/`
- Hotspots: `git log --since=3.months --name-only --format= -- '*.go' | sort | uniq -c | sort -rn | head -20`

## Go

### Structure
- Keep each package within the boundary in docs/architecture.md. The approval service can verify identities and submit decisions. Only the worker reconciles state.
- Keep the deploy pipeline in internal/server. Git hooks, webhook deliveries and local commands share the same journal and policy checks.
- Resolve repository paths in server.repo and the service settings in server.Run. Read stack files from the exact approved Git object.
- `cmd/` parses flags, wires dependencies and prints output. Rules about stacks, routes or secrets go in `internal/`.
- Prefer concrete types. Define interfaces in their consumer when a second implementation exists.
- Pass dependencies explicitly. Resolve process settings at the command boundary. Keep manifest validation independent of shell expansion.

### Naming
- Packages: one short lowercase word, named for what they provide (`secrets`, `approval`), never `util` or `common`.
- Name the domain, not the mechanism: a stack is a stack in every package. Herald dropped app/service once; don't bring back synonyms.
- Test names: `TestThing` or `TestThing_Condition` for one behaviour (`TestDeploy_HeldStackStaysHeldUntilApproval`). The name says what must hold.

### Errors
- Wrap with `%w` and a lowercase gerund for the step that failed: `fmt.Errorf("loading config: %w", err)`. Never `%v` on an error.
- Errors the operator sees say what to do next (`"add stack.yml, every directory below stacks/ is a stack"`). Config validation errors name the key.
- A failure that would leave state inconsistent is returned, not logged. A step that may fail without harm is logged at Warn, with a comment saying why it is best-effort.
- An async API reports "submitted", not "succeeded". Keep unobserved results pending.
- Sentinel errors (`ErrNoHelper`) only when a caller branches on them. Compare with `errors.Is` / `errors.As`.
- No `panic` except for programmer errors at init, such as a bad `regexp.MustCompile`.

### Concurrency and state
- Serialize worker operations with the journal lock. Keep authentication challenges bounded and short lived. A mutex field carries a comment saying what it guards.
- Publish state with `atomicfile.Write`. Code that streams or publishes differently keeps its order: write a temporary file, set the mode, sync, close, rename, then sync the directory. Without the syncs, a power cut can leave an empty file.
- Pass a context to external commands. Bound captured output and keep app logs out of the worker.

### Tests
- Tests check behaviour through the package's interface. `package x` internal tests are fine for unexported pure helpers; don't assert on struct internals a caller can't see.
- Table-driven with `t.Run` once there are several input cases; one test function per behaviour otherwise.
- Filesystem state uses `t.TempDir()`; env uses `t.Setenv`. No writes outside the temp dir, no network.
- External binaries such as Docker are faked by putting a script on `PATH` or using local Git repositories, not by putting a Go interface in front of `exec`.
- Fixtures live in `testdata/` next to the test when needed.
- stdlib `testing` only: `t.Errorf` / `t.Fatalf` with got/want messages. No testify, no mock generators.
- A bug fix starts with a test that fails for that bug's reason.
- Never a fixed `time.Sleep` as the wait. Wait on a channel or `WaitGroup`, or poll a condition until a deadline and fail with a message.

### Dependencies
- The stdlib first. Current direct dependencies: cobra, x/term, x/sys for `renameat2`, go-webauthn for passkey verification and go.yaml.in/yaml for `stack.yml`. A new one needs a reason the stdlib can't meet, and `go mod tidy` must leave go.mod clean.
- Pure Go, no CGO: herald ships as one static binary.
- Logging is `log/slog`. Use an explicit writer for worker progress.

## Overrides

- **Comments carry the why, not just the what.** This repo comments more than Go usually does: exported fields and non-obvious branches explain the operational reason (which account runs it, why best-effort). Keep that density, and update the comment in the same edit as its code. Herald runs unattended on real servers, and the next reader is usually debugging from a log line.
- **Two-adapter test, applied to `exec`:** a fake binary on `PATH` counts as the second adapter for `docker`/`git`. Don't add a Go interface around command execution to make it testable.
