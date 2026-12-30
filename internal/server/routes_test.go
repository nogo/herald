package server

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/helper"
)

func TestAddress(t *testing.T) {
	for target, want := range map[string]string{
		"1024": "127.0.0.1:1024", "65535": "127.0.0.1:65535",
		"192.0.2.7:80": "192.0.2.7:80", "10.0.0.5:7300": "10.0.0.5:7300", "100.64.0.9:80": "100.64.0.9:80", "[2001:db8::7]:80": "[2001:db8::7]:80",
		"1023": "", "65536": "", "0": "", "08080": "", "4_000": "", "0x1000": "", "4000.0": "", "-4000": "", "": "", "99999999999999999999": "",
		"nas.example.com:80": "", "localhost:8080": "", ":8080": "", "192.0.2.7": "", "192.0.2.7:0": "", "192.0.2.7:080": "", "192.0.2.7:80 x": "", "http://192.0.2.7:80": "",
		"127.0.0.1:8080": "", "127.8.8.8:8080": "", "[::1]:8080": "", "[::ffff:127.0.0.1]:8080": "", "[::ffff:192.0.2.7]:80": "",
		"0.0.0.0:80": "", "[::]:80": "", "169.254.1.1:80": "", "[fe80::1]:80": "", "224.0.0.1:80": "", "[ff02::1]:80": "", "255.255.255.255:80": "",
		"[2001:db8::7%x\n}]:80": "",
	} {
		if got, err := address(target); got != want || (err == nil) != (want != "") {
			t.Errorf("%q: got %q, %v, want %q", target, got, err, want)
		}
	}
}

// A domain moves to another stack in one push. The old owner fails to deploy and
// must not block the routes of all stacks.
func TestDeploy_DomainFollowsTheStackThatRuns(t *testing.T) {
	fakeDocker(t, " *'herald-web '*' up '*) test ! -f \"$HOME/fail\" || exit 1;;")
	f := newFixture(t)
	f.propose("web", continuous+"routes:\n  web.example.com: 8080\n  www.example.com: 8080\n")
	f.decide("approve")
	marker := filepath.Join(filepath.Dir(f.app), "fail")
	put(t, marker, "")
	f.stack("web", continuous+"routes:\n  web.example.com: 8080\n")
	f.propose("api", "routes:\n  www.example.com: 9000\n")
	items, err := f.reviews.List()
	if err != nil || len(items) != 1 || f.reviews.Decide(items[0], "approve") != nil {
		t.Fatalf("pending: %v %+v", err, items)
	}
	if err := f.locked(t.Context(), "drain", ""); err == nil || f.web().Outcome != "failed" {
		t.Fatalf("web must fail: %v", err)
	}
	got := contents(t, f.routes)
	if !strings.Contains(got, "web.example.com {\n\treverse_proxy 127.0.0.1:8080\n") || !strings.Contains(got, "www.example.com {\n\treverse_proxy 127.0.0.1:9000\n") {
		t.Errorf("routes:\n%s", got)
	}
}

func TestUnits(t *testing.T) {
	const app = "[Container]\nImage=@IMAGE@\nNetwork=blog.network\n"
	const db = "[Container]\nImage=docker.io/library/db:1\nNetwork=blog.network\nVolume=blog-data.volume:/data\n"
	repo := "runtime: quadlet\nrepo: Demo/app\nbranch: main\n"
	for name, tc := range map[string]struct {
		definition string
		files      map[string]string
		units      string
		want       string
	}{
		"one unit gets a network":   {repo, map[string]string{"app.container": app}, "blog.container blog.network", ""},
		"several units":             {repo, map[string]string{"app.container": app, "blog-db.container": db, "blog-data.volume": "[Volume]\n", "blog.network": "[Network]\nInternal=true\n", "README.md": "x"}, "blog-data.volume blog-db.container blog.container blog.network", ""},
		"network of its own name":   {repo, map[string]string{"blog.container": strings.Replace(app, "blog.network", "blog-net.network", 1), "blog-net.network": "[Network]\n"}, "blog-net.network blog.container", ""},
		"both names of the app":     {repo, map[string]string{"app.container": app, "blog.container": app}, "", "keep one of them"},
		"no container":              {"runtime: quadlet\n", map[string]string{"blog.network": "[Network]\n"}, "", "add app.container"},
		"no placeholder":            {repo, map[string]string{"app.container": db, "blog-data.volume": "[Volume]\n"}, "", "needs @IMAGE@"},
		"unit of another stack":     {"runtime: quadlet\n", map[string]string{"app.container": "[Container]\nImage=x\nNetwork=none\n", "db.container": "[Container]\nImage=x\nNetwork=none\n"}, "", "name it blog"},
		"kind without support":      {"runtime: quadlet\n", map[string]string{"app.container": "[Container]\nImage=x\nNetwork=none\n", "blog.pod": "[Pod]\n"}, "", "blog.pod"},
		"key that breaks the rules": {"runtime: quadlet\n", map[string]string{"app.container": "[Container]\nImage=x\nNetwork=none\n", "blog-db.container": "[Container]\nImage=x\nNetwork=none\nUser=0\n"}, "", "blog-db.container line 4: User="},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			put(t, filepath.Join(f.infra, "stacks/blog/stack.yml"), tc.definition)
			for file, content := range tc.files {
				put(t, filepath.Join(f.infra, "stacks/blog", file), content)
			}
			if got := f.push(tc.want == ""); !strings.Contains(got, tc.want) {
				t.Fatalf("answer lacks %q:\n%s", tc.want, got)
			}
			if tc.want != "" {
				return
			}
			stacks, err := f.verify(t.Context(), git(t, f.infra, true, "rev-parse", "HEAD"))
			if err != nil {
				t.Fatal(err)
			}
			units, err := f.units(t.Context(), "blog", "v1", stacks["blog"])
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for unit := range units {
				names = append(names, unit)
			}
			slices.Sort(names)
			if strings.Join(names, " ") != tc.units || !strings.Contains(units["blog.container"], "Image=ghcr.io/demo/app:v1\n") {
				t.Errorf("units %v, want %s\n%s", names, tc.units, units["blog.container"])
			}
			if err := helper.CheckQuadlet("blog", units); err != nil {
				t.Error(err)
			}
		})
	}
}
