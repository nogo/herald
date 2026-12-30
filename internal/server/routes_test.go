package server

import (
	"path/filepath"
	"strings"
	"testing"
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
