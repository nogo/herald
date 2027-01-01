package server

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// resolving fakes a Compose that finds this model. DIR stands for the directory
// of compose.yml.
func resolving(t *testing.T, model string) (log string) {
	t.Helper()
	return fakeDocker(t, ` *'config --format json') printf '%s' '`+model+`' | sed "s|DIR|$(dirname "$5")|g";;`)
}

func versions(t *testing.T, s server, name string) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(s.dir, "compose", name, "*"))
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}

func TestCompose_GetsTheWholeDirectory(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	put(t, filepath.Join(f.infra, "stacks/web/conf/Caddyfile"), "respond one\n")
	put(t, filepath.Join(f.infra, "stacks/web/start.sh"), "#!/bin/sh\n")
	if err := os.Chmod(filepath.Join(f.infra, "stacks/web/conf/Caddyfile"), 0600); err != nil {
		t.Fatal(err)
	}
	f.propose("web", continuous)
	f.decide("approve")
	first := versions(t, f.server, "web")
	if len(first) != 1 {
		t.Fatalf("versions: %v", first)
	}
	// Containers run as other users, whatever the worker's umask is.
	for path, mode := range map[string]os.FileMode{"": 0755, "conf": 0755, "conf/Caddyfile": 0644, "start.sh": 0755, "compose.yml": 0644} {
		info, err := os.Stat(filepath.Join(first[0], path))
		if err != nil || info.Mode().Perm() != mode {
			t.Errorf("%q: %v, %v, want mode %v", path, err, info, mode)
		}
	}
	if got := contents(t, filepath.Join(first[0], "conf/Caddyfile")); got != "respond one\n" {
		t.Errorf("Caddyfile: %q", got)
	}
	if got := contents(t, filepath.Join(first[0], "compose.yml")); !strings.Contains(got, "localhost/herald-web:"+f.web().Version) {
		t.Errorf("compose.yml: %s", got)
	}

	// A database that an app release leaves running keeps its mounted directory.
	before, err := os.Stat(filepath.Join(first[0], "conf"))
	if err != nil {
		t.Fatal(err)
	}
	f.commit(f.app)
	f.event("main")
	f.run("drain", "")
	if after, err := os.Stat(filepath.Join(first[0], "conf")); err != nil || !os.SameFile(before, after) {
		t.Errorf("an app release replaced the mounted directory: %v", err)
	}

	put(t, filepath.Join(f.infra, "stacks/web/conf/Caddyfile"), "respond two\n")
	f.push(true)
	f.decide("approve")
	second := versions(t, f.server, "web")
	if len(second) != 1 || second[0] == first[0] || contents(t, filepath.Join(second[0], "conf/Caddyfile")) != "respond two\n" {
		t.Errorf("versions after a change: %v, before %v", second, first)
	}
}

// Containers of the last good version may still use their files.
func TestCompose_FailureKeepsTheFilesOfTheLastGoodVersion(t *testing.T) {
	fakeDocker(t, " *' up '*) test ! -f \"$HOME/fail\" || exit 1;;")
	f := newFixture(t)
	f.propose("web", continuous)
	f.decide("approve")
	good := versions(t, f.server, "web")[0]
	marker := filepath.Join(filepath.Dir(f.app), "fail")
	put(t, marker, "")
	put(t, filepath.Join(f.infra, "stacks/web/conf"), "new\n")
	f.push(true)
	items, err := f.reviews.List()
	if err != nil || len(items) != 1 || f.reviews.Decide(items[0], "approve") != nil {
		t.Fatalf("pending: %v %+v", err, items)
	}
	if err := f.locked(t.Context(), "drain", ""); err == nil {
		t.Fatal("a failed start reported success")
	}
	if _, err := os.Stat(filepath.Join(good, "compose.yml")); err != nil || len(versions(t, f.server, "web")) != 2 {
		t.Fatalf("files after a failure: %v %v", versions(t, f.server, "web"), err)
	}
	remove(t, marker)
	f.run("sync", "")
	if got := versions(t, f.server, "web"); len(got) != 1 || got[0] == good {
		t.Fatalf("files after the fix: %v", got)
	}
}

func TestCheckCompose_Mounts(t *testing.T) {
	files := map[string]file{"compose.yml": {}, "conf/Caddyfile": {}, "init.sql": {}}
	for mount, want := range map[string]string{
		"./init.sql:/init.sql:ro": "",
		"./conf:/etc/caddy:ro,z":  "",
		".:/stack:ro":             "",
		"data:/data":              "",
		"/srv/web/data:/data":     "",
		"/cache":                  "",
		"{type: bind, source: ./conf, target: /etc/caddy, read_only: true}": "",
		"{type: volume, source: data, target: /data}":                       "",
		"{type: tmpfs, target: /tmp}":                                       "",
		"./data:/data":                                                      "./data, which is not in the commit",
		"./data:/data:ro":                                                   "./data, which is not in the commit",
		"./con:/etc/caddy:ro":                                               "./con, which is not in the commit",
		"../db/init.sql:/init.sql:ro":                                       "not in the commit",
		"{type: bind, source: ./data, target: /data}":                       "./data, which is not in the commit",
		"./conf:/etc/caddy":                                                 "mount ./conf read-only",
		"./conf:/etc/caddy:rw":                                              "mount ./conf read-only",
		"{type: bind, source: ./conf, target: /etc/caddy}":                  "mount ./conf read-only",
	} {
		if !strings.HasPrefix(mount, "{") {
			mount = `"` + mount + `"`
		}
		err := checkCompose(fmt.Sprintf("services:\n  app:\n    volumes:\n      - %s\n", mount), files, false)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", mount, err, want)
		}
	}
}

// A variable or an included file can hide a mount from the check on the push.
func TestDeploy_RefusesAMountThatOnlyComposeSees(t *testing.T) {
	for name, tc := range map[string]struct{ model, want string }{
		"missing":       {`{"services":{"app":{"volumes":[{"type":"bind","source":"DIR/data","target":"/data","read_only":true}]}}}`, "mounts ./data, which is not in the commit"},
		"writable":      {`{"services":{"app":{"volumes":[{"type":"bind","source":"DIR/conf","target":"/c"}]}}}`, "mount ./conf read-only"},
		"named volume":  {`{"volumes":{"data":{"driver_opts":{"type":"none","o":"bind","device":"DIR/conf"}}}}`, "mount ./conf read-only"},
		"another stack": {`{"services":{"app":{"volumes":[{"type":"bind","source":"DIR/../../db/x","target":"/c","read_only":true}]}}}`, "not in the commit"},
		"fine":          {`{"services":{"app":{"volumes":[{"type":"bind","source":"DIR/conf","target":"/c","read_only":true},{"type":"bind","source":"/srv/web","target":"/data"}]}}}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			log := resolving(t, tc.model)
			f := newFixture(t)
			put(t, filepath.Join(f.infra, "stacks/web/conf/a"), "a\n")
			f.propose("web", "runtime: compose\nrelease: manual\n")
			f.decide("approve")
			err := f.locked(t.Context(), "deploy", "web")
			if got := f.web(); (err == nil) != (tc.want == "") || !strings.Contains(got.Reason, tc.want) {
				t.Errorf("%v, journal %+v, want %q", err, got, tc.want)
			}
			if started := strings.Contains(contents(t, log), " up "); started != (tc.want == "") {
				t.Errorf("started: %v\n%s", started, contents(t, log))
			}
		})
	}
}

// up keeps a container whose mounted file or file secret changed, and says that
// all is well. An app release must not restart the database for that reason.
func TestCompose_RecreatesOnlyWhenTheStackChanged(t *testing.T) {
	log := fakeDocker(t, " *' up '*) test ! -f \"$HOME/fail\" || exit 1;;")
	f := newFixture(t)
	step := func(what string, fresh bool, run func()) {
		t.Helper()
		put(t, log, "")
		run()
		calls := contents(t, log)
		if !strings.Contains(calls, " up ") {
			t.Fatalf("%s: nothing started:\n%s", what, calls)
		}
		for _, sign := range []string{"--force-recreate\n", "compose.yml build\n"} {
			if strings.Contains(calls, sign) != fresh {
				t.Errorf("%s: %q must be there: %v\n%s", what, sign, fresh, calls)
			}
		}
	}
	release := func() {
		f.commit(f.app)
		f.event("main")
		f.run("drain", "")
	}
	f.propose("web", continuous)
	step("first deploy", true, func() { f.decide("approve") })
	step("app release", false, release)
	step("deploy by the operator", true, func() { f.run("deploy", "web") })
	put(t, filepath.Join(f.infra, "stacks/web/conf"), "changed\n")
	f.push(true)
	step("changed file", true, func() { f.decide("approve") })
	step("app release after a change", false, release)

	// Some containers may have started before the failure, others not.
	marker := filepath.Join(filepath.Dir(f.app), "fail")
	put(t, marker, "")
	step("failed deploy", true, func() {
		if err := f.locked(t.Context(), "deploy", "web"); err == nil {
			t.Fatal("a failed start reported success")
		}
	})
	remove(t, marker)
	step("release after a failure", true, release)
	step("app release after that", false, release)
}

func TestCompose_DiscardOnlyUnusedCandidates(t *testing.T) {
	fakeDocker(t, ` *'config --format json') test -z "$FAIL_CONFIG" || exit 1; echo '{}';;
 *' up '*) test -z "$FAIL_UP" || exit 1;;`)
	s := server{dir: t.TempDir()}
	apply := func(tree string) error {
		return s.compose(t.Context(), "web", "services: {}", "", stack{tree: tree}, false)
	}
	if err := apply("good"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAIL_UP", "1")
	if err := apply("partial"); err == nil {
		t.Fatal("expected up to fail")
	}
	t.Setenv("FAIL_CONFIG", "1")
	for _, tree := range []string{"good", "partial", "invalid1", "invalid2"} {
		if err := apply(tree); err == nil {
			t.Fatal("expected config to fail")
		}
	}
	got := versions(t, s, "web")
	if len(got) != 2 || filepath.Base(got[0]) != "good" || filepath.Base(got[1]) != "partial" {
		t.Fatalf("want good and partial, got %v", got)
	}
}
