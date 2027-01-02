package server

import (
	"os"
	"os/exec"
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

// The names say what the file holds. The answers follow Caddy 2.11.9, shortened.
func TestInspectSite(t *testing.T) {
	const domain = "web.example.com"
	server := func(listen, routes string) string { return `{"listen":["` + listen + `"],"routes":[` + routes + `]}` }
	at := func(host, handle string) string {
		return `{"match":[{"host":["` + host + `"]}],"handle":[{"handler":"subroute","routes":[{"handle":[` + handle + `]}]}],"terminal":true}`
	}
	config := func(servers ...string) string {
		var b strings.Builder
		for i, s := range servers {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(`"srv` + string(rune('0'+i)) + `":` + s)
		}
		return `{"apps":{"http":{"servers":{` + b.String() + `}}}}`
	}
	proxy := func(dial string) string {
		return `{"handler":"reverse_proxy","upstreams":[{"dial":"` + dial + `"}]}`
	}
	dynamic := func(source string) string { return `{"handler":"reverse_proxy","dynamic_upstreams":` + source + `}` }
	through := func(proxy string) string {
		return `{"handler":"reverse_proxy","transport":{"network_proxy":{"from":"url","url":"` + proxy + `"},"protocol":"http"},"upstreams":[{"dial":"192.0.2.7:80"}]}`
	}
	hi := `{"body":"hi","handler":"static_response"}`
	for name, tc := range map[string]struct {
		adapted, ports, want string
	}{
		"two local ports":       {config(server(":443", at(domain, proxy("127.0.0.1:8081")+","+proxy("localhost:8080")))), "8081 8080", ""},
		"no host is local":      {config(server(":443", at(domain, proxy(":8080")+","+proxy("[::1]:8081")+","+proxy("127.0.0.2:8082")))), "8080 8081 8082", ""},
		"another machine":       {config(server(":443", at(domain, proxy("192.0.2.7:80")))), "", ""},
		"network in front":      {config(server(":443", at(domain, proxy("tcp/127.0.0.1:8080")+","+proxy("tcp6/[::1]:8081")+","+proxy("tcp/192.0.2.7:8082")))), "8080 8081", ""},
		"lookup":                {config(server(":443", at(domain, dynamic(`{"name":"localhost","port":"8080","source":"a"}`)))), "8080", ""},
		"lookup without a port": {config(server(":443", at(domain, dynamic(`{"name":"localhost","source":"a"}`)))), "80", ""},
		"lookup elsewhere":      {config(server(":443", at(domain, dynamic(`{"name":"api.example.com","port":"8080","source":"a"}`)))), "", ""},
		"several lookups":       {config(server(":443", at(domain, dynamic(`{"source":"multi","sources":[{"name":"localhost","port":"8080","source":"a"},{"name":"_api._tcp.example.com","source":"srv"}]}`)))), "8080", ""},
		"lookup by a client":    {config(server(":443", at(domain, dynamic(`{"name":"localhost","port":"{http.request.header.X}","source":"a"}`)))), "", "placeholder"},
		"SRV name by a client":  {config(server(":443", at(domain, dynamic(`{"name":"{http.request.header.X}","source":"srv"}`)))), "", "placeholder"},
		"local proxy":           {config(server(":443", at(domain, through("http://127.0.0.1:8080")+","+through("socks5://me:pw@localhost")))), "8080 1080", ""},
		"proxy elsewhere":       {config(server(":443", at(domain, through("http://192.0.2.9:8080")))), "", ""},
		"proxy by a client":     {config(server(":443", at(domain, through("{http.request.header.X}")))), "", "placeholder"},
		"proxy port by client":  {config(server(":443", at(domain, through("http://localhost:{http.request.header.X}")))), "", "placeholder"},
		"second site":           {config(server(":443", at("evil.example.com", hi)+","+at(domain, hi))), "", "check its brackets"},
		"second port":           {config(server(":443", at(domain, hi)), server(":8080", at(domain, hi))), "", "check its brackets"},
		"site without a name":   {config(server(":443", at(domain, hi)), server(":8080", `{"handle":[`+hi+`]}`)), "", "check its brackets"},
		"catches all on 443":    {config(server(":443", at(domain, hi)+`,{"handle":[`+hi+`]}`)), "", "check its brackets"},
		"plain HTTP":            {config(server(":80", at(domain, hi))), "", "check its brackets"},
		"reads the environment": {config(server(":443", at(domain, `{"body":"{env.HOME}","handler":"static_response"}`))), "", "placeholders must not read"},
		"reads a file":          {config(server(":443", at(domain, `{"handler":"headers","response":{"set":{"{file./etc/x}":["a"]}}}`))), "", "placeholders must not read"},
		"control socket":        {config(server(":443", at(domain, proxy("unix//run/herald-approvals.sock")))), "", "use a port"},
		"socket from a client":  {config(server(":443", at(domain, proxy("{http.request.header.X-Up}")))), "", "placeholder"},
		"log into a socket":     {config(server(":443", at(domain, `{"address":"unix//run/herald-caddy/admin.sock","output":"net"}`))), "", "use a port"},
		"nothing":               {"{}", "", "check its brackets"},
	} {
		ports, err := inspectSite(domain, tc.adapted)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
		if tc.want == "" && strings.Join(ports, " ") != tc.ports {
			t.Errorf("%s: ports %v, want %s", name, ports, tc.ports)
		}
	}
}

// realCaddy finds the program before a fixture puts its fake in front.
func realCaddy(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("caddy")
	if err != nil {
		t.Skip("caddy not installed")
	}
	return filepath.Dir(path)
}

func TestCheckSite_RealCaddy(t *testing.T) {
	realCaddy(t)
	for name, tc := range map[string]struct{ text, want string }{
		"handlers":           {"@api path /api/*\nhandle @api {\n\treverse_proxy h2c://127.0.0.1:8081\n}\nhandle {\n\treverse_proxy 127.0.0.1:8080\n}\n", ""},
		"password":           {"basic_auth {\n\tme $2a$14$stand.in\n}\nreverse_proxy 127.0.0.1:8080\n", ""},
		"second site":        {"}\nevil.example.com {\n respond hi\n", "check its brackets"},
		"same name, HTTP":    {"}\nhttp://web.example.com:8080 {\n respond hi\n", "check its brackets"},
		"open bracket":       {"handle {\n respond hi\n", "check its brackets"},
		"name of the check":  {"}\nherald.invalid {\n respond hi\n", "check its brackets"},
		"unknown word":       {"respnd hi\n", "unrecognized directive"},
		"import":             {"respond hi\n\timport /etc/hosts\n", "import is not allowed"},
		"quoted import":      {"\"import\" /etc/hosts\n", "import is not allowed"},
		"import in block":    {"handle {\n\t`import` /etc/hosts\n}\n", "import is not allowed"},
		"early variable":     {"respond \"{$HOME}\"\n", "reads the environment"},
		"late variable":      {"respond \"{env.HOME}\"\n", "placeholders must not read"},
		"control socket":     {"reverse_proxy unix//run/herald-caddy/admin.sock\n", "use a port"},
		"named by a client":  {"reverse_proxy {header.X-Up}\n", "placeholder"},
		"named by a var":     {"vars up unix//run/herald-caddy/admin.sock\nreverse_proxy {vars.up}\n", "placeholder"},
		"log to a socket":    {"log {\n\toutput net unix//run/herald-caddy/admin.sock\n}\nreverse_proxy 127.0.0.1:8080\n", "use a port"},
		"log in capitals":    {"log {\n\toutput net UNIX//run/herald-caddy/admin.sock\n}\nreverse_proxy 127.0.0.1:8080\n", "use a port"},
		"log behind a space": {"log {\n\toutput net \" unix//run/herald-caddy/admin.sock\"\n}\nreverse_proxy 127.0.0.1:8080\n", "use a port"},
		"network in front":   {"reverse_proxy tcp/127.0.0.1:8080\n", ""},
		"lookup":             {"reverse_proxy {\n\tdynamic a localhost 8080\n}\n", ""},
		"local proxy":        {"reverse_proxy 192.0.2.7:80 {\n\ttransport http {\n\t\tforward_proxy_url http://127.0.0.1:8080\n\t}\n}\n", ""},
		"newer proxy name":   {"reverse_proxy 192.0.2.7:80 {\n\ttransport http {\n\t\tnetwork_proxy url http://127.0.0.1:8080\n\t}\n}\n", ""},
		"proxy by a client":  {"reverse_proxy 192.0.2.7:80 {\n\ttransport http {\n\t\tnetwork_proxy url {header.X}\n\t}\n}\n", "placeholder"},
		"lookup by a client": {"reverse_proxy {\n\tdynamic a {header.X} 8080\n}\n", "placeholder"},
		"other placeholders": {"header X-Path {path}\nreverse_proxy 127.0.0.1:8080 {\n\theader_up X-Real {remote_host}\n}\n", ""},
	} {
		ports, err := checkSite(t.Context(), "web.example.com", tc.text)
		if tc.want == "" && (err != nil || !slices.Contains(ports, "8080")) || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, %v, want %q", name, ports, err, tc.want)
		}
	}
}

func TestCheckSites_RealCaddyNamesABadPassword(t *testing.T) {
	bin := realCaddy(t)
	f := newFixture(t)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	for hash, want := range map[string]string{
		"$2a$14$stand.in": "",
		"PASTE_HASH_HERE": "Caddy says: http.authentication.providers.http_basic: base64-decoding password",
	} {
		err := f.checkSites(t.Context(), site("web.example.com", "basic_auth {\n\tme "+hash+"\n}"))
		if want == "" && err != nil || want != "" && (err == nil || !strings.HasPrefix(err.Error(), want)) {
			t.Errorf("%s: %v, want %q", hash, err, want)
		}
	}
	// Another site of the operator's own Caddyfile already has the name.
	put(t, f.caddyfile, "web.example.com {\n}\nimport "+f.routes+"\n")
	if err := f.checkSites(t.Context(), site("web.example.com", "respond hi")); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("name twice: %v", err)
	}
}

// The worker's home belongs to root, and Caddy wants to keep an authority there.
func TestCheckSites_RealCaddyAcceptsInternalCertificates(t *testing.T) {
	bin := realCaddy(t)
	f := newFixture(t)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	home, tmp := filepath.Join(t.TempDir(), "missing"), t.TempDir()
	put(t, home, "no directory can be here")
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("TMPDIR", tmp)
	if err := f.checkSites(t.Context(), site("web.example.com", "tls internal\nrespond hi")); err != nil {
		t.Error(err)
	}
	if left, err := os.ReadDir(tmp); err != nil || len(left) > 0 {
		t.Errorf("the check left %v behind, %v", left, err)
	}
}

// refusing puts a Caddy in front that cannot load a config with the word broken.
func refusing(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	put(t, filepath.Join(dir, "caddy"), "#!/bin/sh\nif grep -q broken; then echo 'Error: base64-decoding password' >&2; exit 1; fi\n"+
		`[ "$1" = validate ] || printf '%s' '{"apps":{"http":{"servers":{"srv0":{"listen":[":443"],"routes":[{"match":[{"host":["web.example.com"]}]}]}}}}}'`+"\n")
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// A Caddy that cannot load the routes would not start after a reboot, and the
// approval page would be gone with it.
func TestDeploy_RoutesThatCaddyCannotLoadNeverGoLive(t *testing.T) {
	log := fakeDocker(t, "")
	f := newFixture(t)
	refusing(t)
	put(t, filepath.Join(f.infra, "stacks/web/route.caddy"), "reverse_proxy 127.0.0.1:8080\n")
	definition := continuous + "routes:\n  web.example.com: route.caddy\n"
	f.propose("web", definition)
	f.decide("approve")
	live := contents(t, f.routes)
	if !strings.Contains(live, "web.example.com {\nreverse_proxy 127.0.0.1:8080\n}\n") {
		t.Fatalf("routes:\n%s", live)
	}

	// The operator changed the main file. It breaks together with new routes only.
	put(t, f.caddyfile, "# broken\nimport "+f.routes+"\n")
	put(t, log, "")
	if err := f.locked(t.Context(), "deploy", "web"); err == nil {
		t.Fatal("deployed routes that Caddy cannot load")
	}
	if got := f.web(); got.Outcome != "failed" || !strings.Contains(got.Reason, "Caddy says: base64-decoding password") {
		t.Errorf("journal: %+v", got)
	}
	if got := contents(t, log); got != "" {
		t.Errorf("the app restarted before the routes were checked:\n%s", got)
	}
	f.stack("api", "routes:\n  api.example.com: 9000\n")
	f.push(true)
	items, err := f.reviews.List()
	if err != nil || len(items) != 1 || f.reviews.Decide(items[0], "approve") != nil {
		t.Fatalf("pending: %v %+v", err, items)
	}
	if err := f.locked(t.Context(), "drain", ""); err == nil {
		t.Fatal("deployed routes that Caddy cannot load")
	}
	if err := f.locked(t.Context(), "down", "web"); err == nil || !strings.Contains(err.Error(), "kept the old routes") {
		t.Errorf("down with a broken Caddyfile: %v", err)
	}
	if got := f.web(); got.Outcome != "stop failed" || !got.Held {
		t.Errorf("failed route removal reported success: %+v", got)
	}
	if got := contents(t, f.routes); got != live {
		t.Errorf("live routes changed:\n%s", got)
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
		"comment only":              {repo, map[string]string{"app.container": db + "# @IMAGE@\n", "blog-data.volume": "[Volume]\n"}, "", "needs @IMAGE@"},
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

func TestDeploy_PortStillInUseByManualStack(t *testing.T) {
	fakeDocker(t, "")
	f := newFixture(t)
	const web = continuous + "release: manual\nroutes:\n  web.example.com: "
	f.propose("web", web+"8080\n")
	f.decide("approve")
	f.run("deploy", "web")
	f.stack("web", web+"8081\n")
	f.propose("api", "routes:\n  api.example.com: 8080\n")
	f.approveInfrastructure()
	err := f.locked(t.Context(), "drain", "")
	if err == nil || !strings.Contains(err.Error(), "8080") || strings.Contains(contents(t, f.routes), "api.example.com") {
		t.Fatalf("shared a live port: %v\n%s", err, contents(t, f.routes))
	}
	f.run("deploy", "web")
	f.run("sync", "")
	if got := contents(t, f.routes); !strings.Contains(got, "api.example.com") || !strings.Contains(got, ":8081") {
		t.Fatal(got)
	}
}

func (f fixture) approveInfrastructure() {
	f.t.Helper()
	items, err := f.reviews.List()
	if err != nil || len(items) != 1 || items[0].Kind != infrastructure || f.reviews.Decide(items[0], "approve") != nil {
		f.t.Fatalf("pending: %v %+v", err, items)
	}
}

func TestDeploy_FailedResumeKeepsRouteDown(t *testing.T) {
	fakeDocker(t, " *' up '*) test -z \"$FAIL_UP\" || exit 1;;")
	f := newFixture(t)
	f.propose("web", continuous+"routes:\n  web.example.com: 8080\n")
	f.decide("approve")
	f.run("down", "web")
	t.Setenv("FAIL_UP", "1")
	if err := f.locked(t.Context(), "deploy", "web"); err == nil {
		t.Fatal("resume succeeded")
	}
	t.Setenv("FAIL_UP", "")
	f.run("sync", "")
	if !f.web().Held || strings.Contains(contents(t, f.routes), "web.example.com") {
		t.Fatal("failed resume published a route")
	}
	f.run("deploy", "web")
	if f.web().Held || !strings.Contains(contents(t, f.routes), "web.example.com") {
		t.Fatal("successful resume lost its route")
	}
}

func TestDeploy_FailedRouteWriteKeepsPreviousRevision(t *testing.T) {
	f := newFixture(t)
	f.propose("web", "routes:\n  web.example.com: 8080\n")
	f.decide("approve")
	previous := f.web().Version
	f.propose("web", "routes:\n  web.example.com: 8081\n")
	f.approveInfrastructure()
	path := f.routes
	f.routes = filepath.Dir(path)
	if err := f.locked(t.Context(), "drain", ""); err == nil {
		t.Fatal("wrote routes over a directory")
	}
	if r := f.web(); r.Outcome != "failed" || r.Version != previous || f.status(t.Context(), false) == nil {
		t.Fatalf("reported success: %+v", r)
	}
	f.routes = path
	f.run("sync", "")
	if !strings.Contains(contents(t, path), ":8081") {
		t.Fatal("retry lost the new route")
	}
}

func TestDeploy_PortReservedUntilStopCompletes(t *testing.T) {
	for _, tc := range []struct{ outcome, domain string }{
		{"stop failed", "api.example.com"},
		{"stop failed", "web.example.com"},
		{"stop pending", "api.example.com"},
	} {
		t.Run(tc.outcome+"/"+tc.domain, func(t *testing.T) {
			fakeDocker(t, " *' down') test -z \"$FAIL_DOWN\" || exit 1;;")
			f := newFixture(t)
			f.propose("web", continuous+"routes:\n  web.example.com: 8080\n")
			f.decide("approve")
			if tc.outcome == "stop failed" {
				t.Setenv("FAIL_DOWN", "1")
				if err := f.locked(t.Context(), "down", "web"); err == nil {
					t.Fatal("stop succeeded")
				}
				t.Setenv("FAIL_DOWN", "")
			} else {
				// The worker died after saving the hold, before stopping the app.
				j, err := f.load()
				if err != nil {
					t.Fatal(err)
				}
				r := j.Records["web"]
				r.Held, r.Outcome = true, "stop pending"
				j.Records["web"] = r
				if err := f.write(j); err != nil {
					t.Fatal(err)
				}
			}
			f.stack("web", continuous+"routes:\n  moved.example.com: 8081\n")
			f.propose("api", "routes:\n  "+tc.domain+": 8080\n")
			f.approveInfrastructure()
			err := f.locked(t.Context(), "drain", "")
			if err == nil || !strings.Contains(err.Error(), "8080") || strings.Contains(contents(t, f.routes), ":8080") {
				t.Fatalf("shared a held port: %v\n%s", err, contents(t, f.routes))
			}
			f.run("down", "web")
			f.run("sync", "")
			if got := contents(t, f.routes); !strings.Contains(got, tc.domain+" {") || !strings.Contains(got, ":8080") {
				t.Fatalf("port still reserved after stop:\n%s", got)
			}
		})
	}
}
