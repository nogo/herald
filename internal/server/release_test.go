package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/approval"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/helper"
)

const composeReplies = `
 *'config --format json')
   image=$(grep -o 'localhost/herald-[a-z0-9-]*:[0-9a-f]*' "$5" | head -1)
   printf '{"services":{"app":{"image":"%s"}}}' "$image";;
 *' ps '*) echo 'app running 0';;
`

// fakeDocker logs each call and answers from the given case branches.
func fakeDocker(t *testing.T, branches string) (log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls")
	put(t, log, "")
	put(t, filepath.Join(dir, "docker"), "#!/bin/sh\necho \"$*\" >>'"+log+"'\ncase \"$*\" in\n"+branches+composeReplies+"esac\n")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return log
}

func contents(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCompose_CrashAfterStartFails(t *testing.T) {
	for state, ok := range map[string]bool{
		"web running 0":                   true,
		"web running 0\nmigrate exited 0": true,
		"web restarting 1":                false,
		"web running 0\nworker exited 3":  false,
		"web dead 0":                      false,
		"":                                false,
		"web exited 0":                    false,
	} {
		t.Run(state, func(t *testing.T) {
			fakeDocker(t, " *' ps '*) printf '"+strings.ReplaceAll(state, "\n", `\n`)+"';;")
			err := server{dir: t.TempDir()}.compose(t.Context(), "web", "services: {}", "", stack{tree: "v1"}, false)
			if (err == nil) != ok {
				t.Fatalf("err = %v, want success %v", err, ok)
			}
		})
	}
}

// proposeBuild proposes the stack web, whose image Docker builds from the app
// repository or from compose.yml.
func (f fixture) proposeBuild(fromApp bool) {
	f.t.Helper()
	if fromApp {
		f.propose("web", continuous)
		return
	}
	f.stack("web", "runtime: compose\n")
	put(f.t, filepath.Join(f.infra, "stacks/web/compose.yml"), "services:\n  app:\n    build: .\n")
	f.push(true)
}

// To ask a registry about a base image, Docker writes a token to its config
// directory. The worker's home belongs to root, so nothing may go there.
func TestDeploy_BuildsWithoutAWritableHome(t *testing.T) {
	for name, fromApp := range map[string]bool{"app repository": true, "compose build": false} {
		t.Run(name, func(t *testing.T) {
			fakeDocker(t, ` 'build '*|*' build') dir=${DOCKER_CONFIG:-$HOME/.docker}; mkdir -p "$dir" && : >"$dir/.token_seed" || exit 1;;`)
			f := newFixture(t)
			put(t, filepath.Join(os.Getenv("HOME"), ".docker"), "") // a file in the way stops root too
			f.proposeBuild(fromApp)
			f.decide("approve")
			if got := f.web(); got.Outcome != "deployed" {
				t.Fatalf("journal: %+v", got)
			}
		})
	}
}

// Docker lists the newest build first. An older one belongs to another deploy.
func TestDeploy_FailedBuildNamesItsLog(t *testing.T) {
	const show = "→ sudo docker buildx history logs "
	build := func(id, year string) string {
		return `'{"ref":"default/default/` + id + `","created_at":"` + year + `-01-01T00:00:00.5Z"}' `
	}
	for name, tc := range map[string]struct {
		fromApp             bool
		builds, cause, want string
	}{
		"app repository": {true, build("new", "2999") + build("old", "2000"), "docker build failed for ", "        failed to solve: denied\n        " + show + "new\n"},
		"compose build":  {false, build("new", "2999") + build("old", "2000"), "building an image of compose.yml failed\n", "        failed to solve: denied\n        " + show + "new\n"},
		"invalid ID":     {true, build("not an ID", "2999"), "docker build failed for ", ""},
		"only older":     {true, build("old", "2000"), "docker build failed for ", ""},
		"no builds":      {false, "", "building an image of compose.yml failed\n", ""},
	} {
		t.Run(name, func(t *testing.T) {
			fakeDocker(t, " 'build '*|*' build') echo 'ERROR: failed to solve: denied' >&2; exit 1;;\n 'buildx history ls '*) printf '%s\\n' "+tc.builds+";;")
			f := newFixture(t)
			f.proposeBuild(tc.fromApp)
			items, err := f.reviews.List()
			if err != nil || len(items) != 1 {
				t.Fatalf("pending: %v %+v", err, items)
			}
			if err := f.reviews.Decide(items[0], "approve"); err != nil {
				t.Fatal(err)
			}
			if err := f.locked(t.Context(), "drain", ""); err == nil {
				t.Fatal("failed build reported success")
			}
			out := f.out.(*bytes.Buffer).String()
			if !strings.Contains(out, tc.cause) || !strings.Contains(out, tc.want) {
				t.Errorf("want %q and %q in\n%s", tc.cause, tc.want, out)
			}
			if tc.want == "" && strings.Contains(out, show) {
				t.Errorf("names the log of another build:\n%s", out)
			}
		})
	}
}

// Docker's last line says what went wrong. It may quote a build argument, and
// the lines above it may be output of the app.
func TestCompose_FailureQuotesDockerWithoutSecrets(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "helper.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(helper.SecretValues{Env: map[string]string{"APP_KEY": "hush", "APP_TOKEN": "hush-more\nsecond line\n", "APP_EMPTY": ""}})
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	for step, cause := range map[string]string{
		"*' config '*": "checking approved compose.yml failed",
		"*' build'":    "building an image of compose.yml failed",
		"*' up '*":     "compose up failed",
	} {
		for said, want := range map[string]string{
			`app output\n\nERROR: "/hush-more": not found\n\n`: "\n\"/${APP_TOKEN}\": not found",
			`app output\nhush and second line`:                 "\n${APP_KEY} and ${APP_TOKEN}",
			`app output\n` + strings.Repeat("ü", 2000) + `end`: "üend",
			"": "",
		} {
			t.Run(cause+" "+said[:min(len(said), 30)], func(t *testing.T) {
				fakeDocker(t, " "+step+") printf '%b' '"+said+"' >&2; exit 1;;")
				err := server{dir: t.TempDir(), helperSocket: socket}.compose(t.Context(), "web", "services: {}", "", stack{tree: "v1", Secrets: config.Secrets{"APP_KEY": "manual"}}, true)
				if err == nil {
					t.Fatal("a failed step reported success")
				}
				got := err.Error()
				if !strings.HasPrefix(got, cause) || !strings.HasSuffix(got, want) || want == "" && got != cause {
					t.Errorf("got %q, want %q and %q", got, cause, want)
				}
				if strings.Contains(got, "hush") || strings.Contains(got, "app output") || len(got) > maxReason-200 {
					t.Errorf("too much in %d bytes: %q", len(got), got)
				}
			})
		}
	}
}

// Compose evaluates ${APP_TOKEN:?} in the file even to stop. The worker has no
// secrets then, so stopping must not read the file.
func TestStop_ComposeNeedsNoFileOrSecrets(t *testing.T) {
	log := fakeDocker(t, " *' -f '*) exit 1;;")
	if err := (server{dir: t.TempDir()}).stop(t.Context(), "web", "compose"); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, log); got != "compose -p herald-web down\n" {
		t.Fatalf("calls: %s", got)
	}
}

func TestStop_FailureQuotesDocker(t *testing.T) {
	fakeDocker(t, " *' down') printf 'Container web Stopping\\ncannot connect to Docker\\n' >&2; exit 1;;")
	err := (server{dir: t.TempDir()}).stop(t.Context(), "web", "compose")
	if err == nil || !strings.HasPrefix(err.Error(), "compose down failed\ncannot connect to Docker") {
		t.Fatalf("got %v", err)
	}
}

func TestPruneImages_KeepsCurrentAndPrevious(t *testing.T) {
	sha := func(c string) string { return strings.Repeat(c, 40) }
	log := fakeDocker(t, " 'image ls'*) printf '"+strings.Join([]string{sha("a"), sha("b"), sha("c"), "mine"}, `\n`)+"\\n';;")
	server{}.pruneImages(t.Context(), "web", sha("c"), sha("b"))
	calls := contents(t, log)
	if strings.Count(calls, "image rm") != 1 || !strings.Contains(calls, "image rm localhost/herald-web:"+sha("a")) {
		t.Fatalf("calls: %s", calls)
	}
}

// The operator approves what the page shows. Text that a parser reads
// differently from a browser never reaches the page.
func TestReviewable(t *testing.T) {
	for text, want := range map[string]bool{
		"services:\n\tweb: {}\n":                    true,
		"# Grüße · 日本\n":                            true,
		"# harmless\r    privileged: true\n":        false,
		"# harmless\u2028    privileged: true\n":    false,
		"# harmless\u0085    privileged: true\n":    false,
		"image: a # \u202eeurt :degelivirp\u202c\n": false,
		"image: exam\u200bple\n":                    false,
		"image: \x1b[31mred\n":                      false,
		"image: \xff\n":                             false,
		"nul: \x00\n":                               false,
		"command: serve\u00a0# --allow-anonymous\n": false, // YAML sees no comment
		"path /admin\ufe0f/*\n":                     false,
		"path /admin\u3164/*\n":                     false,
		"path /admin\u034f/*\n":                     false,
		"path /admin\u2800/*\n":                     false,
		"path /admin\U000e01ef/*\n":                 false,
		"wide\u3000space\n":                         false,
	} {
		if got := reviewable(text); got != want {
			t.Errorf("reviewable(%q) = %v, want %v", text, got, want)
		}
	}
}

// fixture is one server with a bare repository, one app repository and an
// infrastructure checkout.
type fixture struct {
	server
	t          *testing.T
	app, infra string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HOME", base)
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(base, ".gitconfig"))
	put(t, filepath.Join(base, ".gitconfig"), fmt.Sprintf("[user]\n name = Operator\n email = operator@example.invalid\n[url \"file://%s/app\"]\n insteadOf = git@github.com:demo/app.git\n", base))
	f := fixture{t: t, app: filepath.Join(base, "app"), infra: filepath.Join(base, "infra")}
	f.server = server{
		dir: filepath.Join(base, "data"), id: "test", origin: "https://review.example.com", out: new(bytes.Buffer),
		limit: time.Minute, queue: time.Minute, caddyfile: filepath.Join(base, "Caddyfile"),
		routes: filepath.Join(base, "sites.caddy"), inbox: filepath.Join(base, "inbox"),
		reviews: approval.Paths{Inbox: filepath.Join(base, "pending.json"), Decisions: filepath.Join(base, "decisions")},
	}
	put(t, f.caddyfile, "import "+f.routes+"\n")
	put(t, filepath.Join(base, "bin", "caddy"), "#!/bin/sh\ncat >/dev/null\n")
	t.Setenv("PATH", filepath.Join(base, "bin")+":"+os.Getenv("PATH"))
	for _, dir := range []string{f.inbox, f.reviews.Decisions} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.init(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{f.app, f.infra} {
		git(t, base, true, "init", "-b", "main", dir)
	}
	put(t, filepath.Join(f.app, "Dockerfile"), "FROM scratch\n")
	f.commit(f.app)
	return f
}

func (f fixture) commit(dir string) string {
	f.t.Helper()
	git(f.t, dir, true, "add", ".")
	git(f.t, dir, true, "commit", "--allow-empty", "-m", "change")
	return git(f.t, dir, true, "rev-parse", "HEAD")
}

// stack writes a stack.yml and the compose.yml that most tests need.
func (f fixture) stack(name, definition string) {
	f.t.Helper()
	dir := filepath.Join(f.infra, "stacks", name)
	put(f.t, filepath.Join(dir, "stack.yml"), definition)
	if strings.Contains(definition, "compose") {
		put(f.t, filepath.Join(dir, "compose.yml"), "services:\n  app:\n    image: '@IMAGE@'\n")
	}
}

// push commits the infrastructure and returns what the server answers.
func (f fixture) push(ok bool) string {
	f.t.Helper()
	f.commit(f.infra)
	return git(f.t, f.infra, ok, "push", "--force", f.repo(), "HEAD:main")
}

func (f fixture) propose(name, definition string) {
	f.t.Helper()
	f.stack(name, definition)
	f.push(true)
}

func (f fixture) run(operation, stack string) {
	f.t.Helper()
	if err := f.locked(f.t.Context(), operation, stack); err != nil {
		f.t.Fatalf("%s %s: %v", operation, stack, err)
	}
}

func (f fixture) decide(action string) {
	f.t.Helper()
	items, err := f.reviews.List()
	if err != nil || len(items) != 1 {
		f.t.Fatalf("pending: %v %+v", err, items)
	}
	if err := f.reviews.Decide(items[0], action); err != nil {
		f.t.Fatal(err)
	}
	f.run("drain", "")
}

const (
	continuous = "runtime: compose\nrepo: demo/app\nbranch: main\n"
	protected  = continuous + "release: approval\nroutes:\n  web.example.com: 8080\n"
)

// Asking for a release of a stopped stack is not the release itself. Caddy
// must not route to its port until the operator approves.
func TestDeploy_HeldStackStaysHeldUntilApproval(t *testing.T) {
	log := fakeDocker(t, "")
	f := newFixture(t)
	f.propose("web", protected)
	f.decide("approve") // infrastructure
	f.decide("approve") // first release
	if !strings.Contains(contents(t, f.routes), "web.example.com") {
		t.Fatal("deployed stack has no route")
	}

	f.run("down", "web")
	f.run("deploy", "web")
	put(t, log, "")
	f.run("sync", "")
	j, err := f.load()
	if err != nil || !j.Records["web"].Held {
		t.Fatalf("a request released the hold: %v %+v", err, j.Records)
	}
	if got := contents(t, f.routes); strings.Contains(got, "reverse_proxy") {
		t.Fatalf("route to a stopped stack: %s", got)
	}
	if got := contents(t, log); got != "" {
		t.Fatalf("runtime calls without approval: %s", got)
	}

	f.decide("reject")
	if j, err = f.load(); err != nil || !j.Records["web"].Held {
		t.Fatalf("a rejection released the hold: %v %+v", err, j.Records)
	}
	f.run("deploy", "web")
	f.decide("approve")
	if j, err = f.load(); err != nil || j.Records["web"].Held || j.Records["web"].Outcome != "deployed" {
		t.Fatalf("approval did not resume the stack: %v %+v", err, j.Records)
	}
	if !strings.Contains(contents(t, f.routes), "web.example.com") {
		t.Fatal("resumed stack has no route")
	}
}

// The path unit restarts the worker while a marker exists. A marker that stays
// would block every later decision.
func TestDrain_InvalidMarkerNeverApprovesOrBlocks(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	f.propose("web", protected)
	items, err := f.reviews.List()
	if err != nil || len(items) != 1 {
		t.Fatalf("pending: %v %+v", err, items)
	}
	put(t, filepath.Join(f.reviews.Decisions, items[0].ID+".approve"), "damaged")
	for _, name := range []string{"noaction", items[0].ID + ".other", items[0].ID, ".approve"} {
		if err := os.Mkdir(filepath.Join(f.reviews.Decisions, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	f.run("drain", "")
	if j, err := f.load(); err != nil || j.Approved != "" || len(j.Pending) != 1 {
		t.Fatalf("invalid marker changed the request: %v %+v", err, j)
	}
	if left, _ := os.ReadDir(f.reviews.Decisions); len(left) != 1 || !strings.HasPrefix(left[0].Name(), invalidMarker) {
		t.Fatalf("markers left: %v", left)
	}
	f.decide("approve")
	if j, err := f.load(); err != nil || j.Approved == "" {
		t.Fatalf("valid decision ignored: %v", err)
	}
}

// The helper runs as root, so the worker must hand it the exact approved image.
func TestDeploy_HelperGetsTheApprovedImage(t *testing.T) {
	f := newFixture(t)
	f.helperSocket = filepath.Join(t.TempDir(), "helper.sock")
	ln, err := net.Listen("unix", f.helperSocket)
	if err != nil {
		t.Fatal(err)
	}
	calls := make(chan string, 8)
	srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls <- r.URL.Path + " " + string(body)
		fmt.Fprint(w, "{}")
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })

	digest := "registry.example.com/org/app@sha256:" + strings.Repeat("a", 64)
	f.stack("mail", "runtime: podman\n")
	f.stack("web", "runtime: quadlet\nrepo: demo/app\nbranch: main\n")
	put(t, filepath.Join(f.infra, "stacks/web/app.container"), "[Container]\nImage=@IMAGE@\nNetwork=none\n")
	image := filepath.Join(f.infra, "stacks/mail/image")
	for name, content := range map[string]string{
		"tag":         "registry.example.com/org/app:latest\n",
		"no registry": "org/app@sha256:" + strings.Repeat("a", 64) + "\n",
		"two lines":   digest + "\n" + digest + "\n",
		"empty":       "",
		"too long":    strings.Repeat("a", 400),
	} {
		put(t, image, content)
		f.commit(f.infra)
		if got := git(t, f.infra, false, "push", f.repo(), "main"); !strings.Contains(got, "stacks/mail: image needs") {
			t.Errorf("%s: %s", name, got)
		}
	}
	put(t, image, digest+"\n")
	f.commit(f.infra)
	git(t, f.infra, true, "push", f.repo(), "main")
	f.decide("approve")
	close(calls)
	var got []string
	for call := range calls {
		got = append(got, call)
	}
	head := git(t, f.app, true, "rev-parse", "HEAD")
	all := strings.Join(got, "\n")
	if !strings.Contains(all, helper.OpImageApply+` {"stack":"mail","image":"`+digest+`"}`) {
		t.Errorf("podman image missing in:\n%s", all)
	}
	if !strings.Contains(all, helper.OpQuadletApply+" ") || strings.Count(all, "Image=ghcr.io/demo/app:"+head) != 2 {
		t.Errorf("published image missing in:\n%s", all)
	}
	j, err := f.load()
	if err != nil || j.Records["mail"].Version != digest || j.Records["web"].Version != head {
		t.Errorf("journal: %v %+v", err, j.Records)
	}
}

func (f fixture) web() record {
	f.t.Helper()
	j, err := f.load()
	if err != nil {
		f.t.Fatal(err)
	}
	return j.Records["web"]
}

// offline runs fn while the app repository cannot be reached.
func (f fixture) offline(fn func()) {
	f.t.Helper()
	for _, move := range [][2]string{{f.app, f.app + ".away"}, {f.app + ".away", f.app}} {
		if err := os.Rename(move[0], move[1]); err != nil {
			f.t.Fatal(err)
		}
		if move[0] == f.app {
			fn()
		}
	}
}

func (f fixture) event(ref string) {
	f.t.Helper()
	if err := os.Mkdir(filepath.Join(f.inbox, eventKey("demo/app", ref)), 0700); err != nil {
		f.t.Fatal(err)
	}
}

// The worker consumes an event or a decision before it asks GitHub. If GitHub
// does not answer, status must say so and sync must recover.
func TestDrain_UnreachableSourceFailsAndSyncRecovers(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	drainOffline := func() {
		t.Helper()
		f.offline(func() {
			if err := f.locked(t.Context(), "drain", ""); err == nil {
				t.Fatal("unreachable source reported success")
			}
		})
	}
	f.propose("web", protected)
	f.decide("approve") // infrastructure
	items, err := f.reviews.List()
	if err != nil || len(items) != 1 {
		t.Fatalf("pending: %v %+v", err, items)
	}
	if err := f.reviews.Decide(items[0], "approve"); err != nil {
		t.Fatal(err)
	}
	drainOffline()
	if got := f.web(); got.Outcome != "failed" {
		t.Fatalf("lost approval shows %+v", got)
	}
	f.run("sync", "")
	f.decide("approve")
	first := f.web()
	if first.Outcome != "deployed" {
		t.Fatalf("release after recovery: %+v", first)
	}

	second := f.commit(f.app)
	f.event("main")
	drainOffline()
	if got := f.web(); got.Outcome != "failed" || got.Version != first.Version {
		t.Fatalf("lost push shows %+v", got)
	}
	if !strings.Contains(contents(t, f.routes), "web.example.com") {
		t.Fatal("the running version lost its route")
	}
	f.run("sync", "")
	f.decide("approve")
	if got := f.web(); got.Outcome != "deployed" || got.Version != second {
		t.Fatalf("sync did not recover the push: %+v", got)
	}
}

// A failed lookup starts nothing, so a stopped stack stays held without a route.
func TestDeploy_UnreachableSourceKeepsHold(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	f.propose("web", strings.Replace(protected, "release: approval\n", "", 1))
	f.decide("approve")
	f.run("down", "web")
	f.offline(func() {
		if err := f.locked(t.Context(), "deploy", "web"); err == nil {
			t.Fatal("unreachable source reported success")
		}
	})
	if !f.web().Held || strings.Contains(contents(t, f.routes), "reverse_proxy") {
		t.Fatalf("a failed lookup released the hold: %+v", f.web())
	}
}

// The commit is fixed before the build. A push during the build waits.
func TestFetch_ExactCommitAfterBranchMoved(t *testing.T) {
	f := newFixture(t)
	put(t, filepath.Join(f.app, "version"), "approved")
	approved := f.commit(f.app)
	put(t, filepath.Join(f.app, "version"), "newer")
	f.commit(f.app)
	src := t.TempDir()
	if err := (stack{Repo: "demo/app"}).fetch(t.Context(), approved, src); err != nil {
		t.Fatal(err)
	}
	if got := contents(t, filepath.Join(src, "version")); got != "approved" {
		t.Fatalf("fetched %q", got)
	}
	if _, err := os.Stat(filepath.Join(src, ".git")); !os.IsNotExist(err) {
		t.Fatal("the build context contains .git")
	}
}

func TestCommit_NewestTagNamesItsCommit(t *testing.T) {
	f := newFixture(t)
	spec := stack{Repo: "demo/app", Release: "tagged"}
	if _, err := spec.commit(t.Context()); err == nil {
		t.Fatal("found a version without tags")
	}
	git(t, f.app, true, "tag", "-a", "v1.9.0", "-m", "old")
	for _, tag := range [][]string{{"v1.10.0", "-a", "-m", "annotated"}, {"v1.11.0"}} {
		want := f.commit(f.app)
		git(t, f.app, true, append([]string{"tag"}, tag...)...)
		f.commit(f.app)
		git(t, f.app, true, "tag", "-f", "v2.0.0-rc1")
		git(t, f.app, true, "branch", tag[0])
		if got, err := spec.commit(t.Context()); err != nil || got != want {
			t.Fatalf("%v: got %s, %v, want %s", tag, got, err, want)
		}
	}
}

func TestDeploy_CommentDoesNotSelectAnImage(t *testing.T) {
	f := newFixture(t)
	f.stack("web", continuous)
	put(t, filepath.Join(f.infra, "stacks/web/compose.yml"), "services:\n  app:\n    image: example:fixed # @IMAGE@\n")
	if got := f.push(false); !strings.Contains(got, "@IMAGE@") {
		t.Fatal(got)
	}
}

func TestDeploy_ResolvedProjectMustUseBuiltImage(t *testing.T) {
	log := resolving(t, `{"services":{"db":{"image":"example:fixed"}}}`)
	f := newFixture(t)
	f.propose("web", continuous+"release: manual\n")
	f.decide("approve")
	if err := f.locked(t.Context(), "deploy", "web"); err == nil || !strings.Contains(err.Error(), "@IMAGE@") || strings.Contains(contents(t, log), " up ") {
		t.Fatalf("wrong image: %v", err)
	}
}

func TestStatus_DockerCannotSupplyCommands(t *testing.T) {
	r := record{Runtime: "compose"}
	r.result("failed", composeError("compose up failed"+reply(helper.OutputHint+"example").reason(nil), "web"))
	got := recordNews("web", r, false, false)
	if len(got.next) != 2 || got.next[0] != "sudo docker compose -p herald-web logs" || !strings.Contains(strings.Join(got.more, " "), "example") {
		t.Fatalf("news: %+v", got)
	}
}

func TestStatus_HelperLogCommand(t *testing.T) {
	const command = "sudo journalctl -u web.service -u web-db.service"
	r := record{}
	r.result("failed", helperError(fmt.Errorf("restart failed\n%s%s", helper.OutputHint, command)))
	if got := recordNews("web", r, false, false); len(got.next) != 2 || got.next[0] != command {
		t.Fatalf("missing journal command: %+v", got)
	}
	r.result("deployed", nil)
	if r.LogCommand != "" {
		t.Fatal("stale log command after recovery")
	}
}

func TestCompose_ReleaseImageMustStayRunning(t *testing.T) {
	for state, ok := range map[string]bool{
		"api exited 0\ndb running 0":      false,
		"db running 0":                    false,
		"api running 0\nmigrate exited 0": true,
		"api exited 0\nworker running 0":  true,
	} {
		t.Run(state, func(t *testing.T) {
			fakeDocker(t, ` *'config --format json') echo '{"services":{"api":{"image":"release"},"worker":{"image":"release"},"db":{"image":"db"}}}';;
 *' ps '*) printf '`+strings.ReplaceAll(state, "\n", `\n`)+`';;`)
			err := server{dir: t.TempDir()}.compose(t.Context(), "web", "services: {}", "release", stack{tree: "v1"}, false)
			if (err == nil) != ok {
				t.Fatalf("err = %v, want success %v", err, ok)
			}
		})
	}
}

func TestDrain_DamagedMarkersDoNotBlockValidWork(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	f.propose("web", continuous)
	for _, dir := range []string{f.inbox, f.reviews.Decisions} {
		put(t, filepath.Join(dir, "leftover", "data"), "preserve")
	}
	f.decide("approve")
	first := f.web().Version
	if first == "" {
		t.Fatal("lost approval")
	}
	next := f.commit(f.app)
	f.event("main")
	f.run("drain", "")
	if f.web().Version != next {
		t.Fatal("lost push")
	}
	f.run("drain", "")
	if err := f.follow(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{f.inbox, f.reviews.Decisions} {
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".invalid-") {
			t.Fatalf("markers in %s: %v, %v", dir, entries, err)
		}
		if contents(t, filepath.Join(dir, entries[0].Name(), "data")) != "preserve" {
			t.Fatal("damaged marker contents changed")
		}
	}
}
