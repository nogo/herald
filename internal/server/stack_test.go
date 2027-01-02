package server

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/approval"
	"github.com/nogo/herald/internal/config"
)

func TestParseStack_YAMLAndJSONMeanTheSame(t *testing.T) {
	want := stack{Runtime: "compose", Repo: "demo/app", Release: "tagged", Routes: map[string]string{"web.example.com": "4000"}, Secrets: config.Secrets{"APP_KEY": "hex"}}
	for _, text := range []string{
		"# why\nruntime: compose\nrepo: demo/app\nrelease: tagged\nroutes:\n  web.example.com: 4000 # port\nsecrets:\n  APP_KEY: hex\n",
		"{\n\t\"runtime\": \"compose\",\n\t\"repo\": \"demo/app\", \"release\": \"tagged\",\n\t\"routes\": {\"web.example.com\": 4000},\n\t\"secrets\": {\"APP_KEY\": \"hex\"}\n}\n",
	} {
		if got, err := parseStack(text); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s\ngot %+v, %v", text, got, err)
		}
	}
}

// What the operator approves is the text. None of these says what it means in
// the line where it takes effect.
func TestParseStack_RefusesWhatAReviewerCouldMisread(t *testing.T) {
	for name, tc := range map[string]struct{ text, want string }{
		"key twice":          {"runtime: compose\nrelease: approval\nrelease: continuous\n", "already defined"},
		"key twice in JSON":  {`{"runtime":"compose","release":"approval","release":"continuous"}`, "already defined"},
		"domain twice":       {"routes:\n  a.example.com: 4000\n  a.example.com: 4001\n", "already defined"},
		"domain, quoted too": {"routes:\n  a.example.com: 4000\n  \"a.example.com\": 4001\n", "already defined"},
		"unknown key":        {"runtime: compose\ndomain: a.example.com\n", "line 2: field domain is not a key"},
		"wrong case":         {"Runtime: compose\n", "is not a key"},
		"anchor":             {"runtime: &r compose\n", "anchors"},
		"alias":              {"routes: &r\n  a.example.com: 4000\nsecrets: *r\n", "anchors"},
		"merge":              {"runtime: compose\nroutes:\n  <<: {a.example.com: 4000}\n", "merges"},
		"tag":                {"runtime: !!str compose\n", "tags"},
		"own tag":            {"runtime: !x compose\n", "tags"},
		"second document":    {"runtime: compose\n---\nruntime: native\n", "one YAML document"},
		"no value":           {"runtime:\nroutes:\n  a.example.com: 4000\n", "no value"},
		"empty":              {"# nothing\n", "empty"},
		"text":               {"compose\n", "cannot unmarshal"},
		"list":               {"routes: [4000]\n", "cannot unmarshal"},
		"not YAML":           {"runtime: compose\n\trepo: x\n", "yaml"},
	} {
		if got, err := parseStack(tc.text); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %+v, %v, want %q", name, got, err, tc.want)
		}
	}
}

func TestCheckPush_Stacks(t *testing.T) {
	const route = "routes:\n  web.example.com: 8080\n"
	image := "services:\n  app:\n    image: '@IMAGE@'\n"
	for name, tc := range map[string]struct {
		files map[string]string
		want  string // empty accepts the push
	}{
		"only a route":               {map[string]string{"stacks/nas/stack.yml": "routes:\n  nas.example.com: 192.0.2.7:7300\n"}, ""},
		"two domains, one port":      {map[string]string{"stacks/web/stack.yml": route + "  www.example.com: 8080\n"}, ""},
		"other files are free":       {map[string]string{"stacks/web/stack.yml": route, "stacks/web/docs/README.md": "x", "README.md": "x"}, ""},
		"old format":                 {map[string]string{"stacks/web/stack.yml": route, "server.json": "{}"}, "server.json is no longer used, move each stack into its own stacks/NAME/stack.yml"},
		"no stack at all":            {map[string]string{"README.md": "wrong repository"}, "this push has no stack"},
		"no definition":              {map[string]string{"stacks/web/stack.yml": route, "stacks/db/compose.yml": "services: {}\n"}, "stacks/db: add stack.yml"},
		"two definitions":            {map[string]string{"stacks/web/stack.yml": route, "stacks/web/stack.json": "{}"}, "stacks/web: keep stack.yml or stack.json"},
		"file beside the stacks":     {map[string]string{"stacks/web/stack.yml": route, "stacks/note.md": "x"}, "stacks/note.md: each stack is a directory"},
		"native with Herald's state": {map[string]string{"stacks/review/stack.yml": "runtime: native\n", "stacks/review/app": "x"}, "/var/lib/herald-review"},
		"other runtime, same name":   {map[string]string{"stacks/server/stack.yml": continuous, "stacks/server/compose.yml": image}, ""},
		"reserved name":              {map[string]string{"stacks/caddy/stack.yml": route}, `invalid stack name "caddy"`},
		"hidden characters":          {map[string]string{"stacks/web/stack.yml": route + "# \u202e\n"}, "invisible characters"},
		"domain of another stack":    {map[string]string{"stacks/web/stack.yml": route, "stacks/a/stack.yml": "routes:\n  web.example.com: 9000\n"}, "stacks/web: web.example.com already belongs to a"},
		"port of another stack":      {map[string]string{"stacks/web/stack.yml": route, "stacks/a/stack.yml": "routes:\n  a.example.com: 8080\n"}, "stacks/web: port 8080 already belongs to a"},
		"approval domain":            {map[string]string{"stacks/web/stack.yml": "routes:\n  review.example.com: 8080\n"}, "already belongs to the approval page"},
		"host name as target":        {map[string]string{"stacks/web/stack.yml": "routes:\n  web.example.com: nas.example.com:80\n"}, "no IP:PORT"},
		"route file is missing":      {map[string]string{"stacks/web/stack.yml": "routes:\n  web.example.com: route.caddy\n"}, "no .caddy file of this stack"},
		"route file unused":          {map[string]string{"stacks/web/stack.yml": route, "stacks/web/route.caddy": "respond hi\n"}, "no route uses route.caddy"},
		"route with a repo":          {map[string]string{"stacks/web/stack.yml": route + "repo: demo/app\nbranch: main\n"}, "add a runtime"},
		"route with a secret":        {map[string]string{"stacks/web/stack.yml": route + "secrets:\n  APP_X: hex\n"}, "add a runtime"},
		"nothing in it":              {map[string]string{"stacks/web/stack.yml": "{}\n"}, "add a runtime"},
		"forgotten runtime":          {map[string]string{"stacks/web/stack.yml": route, "stacks/web/compose.yml": "services: {}\n"}, "nothing would start compose.yml"},
		"compose secret":             {map[string]string{"stacks/web/stack.yml": continuous + "secrets:\n  APP_KEY: base64\n", "stacks/web/compose.yml": image}, ""},
		"compose secret name":        {map[string]string{"stacks/web/stack.yml": continuous + "secrets:\n  PATH: manual\n", "stacks/web/compose.yml": image}, "start with APP_"},
		"native secret name":         {map[string]string{"stacks/web/stack.yml": "runtime: native\nsecrets:\n  Api_Key: manual\n", "stacks/web/app": "x"}, ""},
		"secret as a path":           {map[string]string{"stacks/web/stack.yml": "runtime: native\nsecrets:\n  ../db/key: manual\n", "stacks/web/app": "x"}, "use the name of a variable"},
		"secret kind":                {map[string]string{"stacks/web/stack.yml": "runtime: native\nsecrets:\n  KEY: random\n", "stacks/web/app": "x"}, "manual, hex, base64 or alphanumeric"},
		"compose is not YAML":        {map[string]string{"stacks/web/stack.yml": continuous, "stacks/web/compose.yml": "@IMAGE@"}, "compose.yml: yaml"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			for path, content := range tc.files {
				put(t, filepath.Join(f.infra, path), content)
			}
			if got := f.push(tc.want == ""); !strings.Contains(got, tc.want) {
				t.Errorf("answer lacks %q:\n%s", tc.want, got)
			}
		})
	}
}

// The last stack may go. Only a first push without one is a mistake.
func TestCheckPush_LastStackCanBeRemoved(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	f.propose("web", continuous)
	f.decide("approve")
	if err := os.RemoveAll(filepath.Join(f.infra, "stacks")); err != nil {
		t.Fatal(err)
	}
	f.push(true)
	f.decide("approve")
}

// An early Herald 6 server approved a commit with server.json. That commit can no
// longer be read, and must not stand in the way of the first push without it.
func TestDecisions_ServerWithTheOldFormatTakesANewPush(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	put(t, filepath.Join(f.infra, "server.json"), "{}")
	old := f.commit(f.infra)
	git(t, f.infra, true, "--git-dir="+f.repo(), "fetch", f.infra, "main:main")
	if err := f.write(journal{Approved: old, Pending: map[string]approval.Request{}, Records: map[string]record{"web": {Runtime: "compose", Inputs: "old", Version: oldSHA, Outcome: "deployed"}}}); err != nil {
		t.Fatal(err)
	}
	if err := f.locked(t.Context(), "sync", ""); err == nil || !strings.Contains(err.Error(), "server.json is no longer used") {
		t.Fatalf("sync before the push: %v", err)
	}
	remove(t, filepath.Join(f.infra, "server.json"))
	f.propose("web", continuous)
	f.decide("approve")
	if got := f.web(); got.Outcome != "deployed" || got.Version == oldSHA {
		t.Fatalf("after the push: %+v", got)
	}
}

// Compose gets every file of the directory, so none may point out of it.
func TestCheckPush_FilesStayInTheirStack(t *testing.T) {
	f := newFixture(t)
	f.stack("web", continuous)
	link := filepath.Join(f.infra, "stacks/web/link")
	if err := os.Symlink("/etc/passwd", link); err != nil {
		t.Fatal(err)
	}
	if got := f.push(false); !strings.Contains(got, "stacks/web/link: a stack holds regular files only") {
		t.Errorf("symbolic link: %s", got)
	}
	remove(t, link)
	head := f.commit(f.infra)
	git(t, f.infra, true, "update-index", "--add", "--cacheinfo", "160000,"+head+",stacks/web/module")
	git(t, f.infra, true, "commit", "-m", "module")
	if got := git(t, f.infra, false, "push", f.repo(), "HEAD:main"); !strings.Contains(got, "stacks/web/module: a stack holds regular files only") {
		t.Errorf("submodule: %s", got)
	}

	// Git's own commands write no such tree, but Git accepts it on a push.
	script := `set -e
object() { git hash-object -t "$1" -w --stdin --literally; }
bin() { for i in $(seq 1 2 39); do printf "\\$(printf %03o "0x$(echo "$1" | cut -c$i-$((i+1)))")"; done; }
blob=$(echo evil | object blob)
yml=$(printf 'routes:\n  web.example.com: 8080\n' | object blob)
web=$( { printf '100644 ../../../journal.json\0'; bin "$blob"; printf '100644 stack.yml\0'; bin "$yml"; } | object tree)
stacks=$( { printf '40000 web\0'; bin "$web"; } | object tree)
root=$( { printf '40000 stacks\0'; bin "$stacks"; } | object tree)
git commit-tree "$root" -m evil`
	path := filepath.Join(t.TempDir(), "evil")
	put(t, path, script)
	out := gitTool(t, f.infra, "sh", path)
	if got := git(t, f.infra, false, "push", "--force", f.repo(), out+":refs/heads/main"); !strings.Contains(got, "leaves the directory of its stack") {
		t.Errorf("path out of the directory: %s", got)
	}
}

// A push may bring attributes that tell Git to hide a change. An existing server
// also has the file that an earlier Herald wrote.
func TestReview_ShowsEveryFile(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	git(t, f.infra, true, "--git-dir="+f.repo(), "config", "attr.tree", "refs/heads/main")
	put(t, filepath.Join(f.repo(), "info/attributes"), "stacks/*/compose.yml diff\nstacks/*/app -diff\n")
	put(t, filepath.Join(f.infra, ".gitattributes"), "* -diff\n")
	put(t, filepath.Join(f.infra, "stacks/web/.gitattributes"), "* binary\n")
	f.stack("web", continuous)
	f.push(true)
	f.decide("approve")
	put(t, filepath.Join(f.infra, "stacks/web/app"), "#!/bin/sh\necho start\n")
	put(t, filepath.Join(f.infra, "stacks/web/conf/Caddyfile"), "respond hidden\n")
	put(t, filepath.Join(f.infra, "stacks/web/logo.png"), "\x89PNG\x00\x01")
	f.stack("web", continuous+"release: approval\n")
	f.push(true)
	items, err := f.reviews.List()
	if err != nil || len(items) != 1 {
		t.Fatalf("pending: %v %+v", err, items)
	}
	for _, want := range []string{"+release: approval", "+echo start", "+respond hidden", "new file mode 100755", "Binary files /dev/null and b/stacks/web/logo.png differ"} {
		if !strings.Contains(items[0].Detail, want) {
			t.Errorf("review lacks %q:\n%s", want, items[0].Detail)
		}
	}
}

func TestStatus_ListsRoutesOfRunningStacks(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	f.stack("web", continuous+"routes:\n  web.example.com: 8080\n")
	f.propose("nas", "routes:\n  nas.example.com: 192.0.2.7:7300\n")
	f.decide("approve")
	out := f.out.(*bytes.Buffer)
	show := func() string {
		t.Helper()
		out.Reset()
		if err := f.status(t.Context(), false); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	for _, want := range []string{"https://web.example.com to port 8080\n", "https://nas.example.com to 192.0.2.7:7300\n"} {
		if got := show(); !strings.Contains(got, want) {
			t.Errorf("status lacks %q:\n%s", want, got)
		}
	}
	if got := contents(t, f.routes); !strings.Contains(got, "nas.example.com {\n\treverse_proxy 192.0.2.7:7300\n}\n") || !strings.Contains(got, "web.example.com {\n\treverse_proxy 127.0.0.1:8080\n}\n") {
		t.Errorf("routes:\n%s", got)
	}
	// The last good version serves on while a new one waits for approval.
	f.propose("web", continuous+"release: approval\nroutes:\n  web.example.com: 8080\n")
	f.decide("approve")
	if got := show(); !strings.Contains(got, "waits for approval") || !strings.Contains(got, "https://web.example.com to port 8080\n") {
		t.Errorf("status with an open request:\n%s", got)
	}
	f.run("down", "nas")
	if got := contents(t, f.routes); strings.Contains(got, "nas.example.com") || !strings.Contains(got, "web.example.com") {
		t.Errorf("routes after down:\n%s", got)
	}
	if got := show(); strings.Contains(got, "nas.example.com") {
		t.Errorf("status shows the route of a stopped stack:\n%s", got)
	}
}

// gitTool runs a script in a repository and returns its output.
func gitTool(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := command(t.Context(), args[0], args[1:]...)
	c.Dir = dir
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := read(c, 1<<10)
	if err != nil {
		t.Fatal(fmt.Errorf("%v: %w: %s", args, err, &stderr))
	}
	return strings.TrimSpace(out)
}
