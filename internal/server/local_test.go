package server

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/approval"
)

func TestTerminalApproval(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	s := server{dir: dir, id: "lab", origin: "local", out: &out, reviews: approval.Paths{Inbox: filepath.Join(dir, "requests"), Decisions: dir}}
	j, err := s.load()
	if err != nil {
		t.Fatal(err)
	}
	rev := strings.Repeat("a", 40)
	if err := s.request(&j, "", "Infrastructure", rev, "", "image diff"); err != nil {
		t.Fatal(err)
	}
	id := j.Pending[""].ID
	if !strings.Contains(out.String(), "herald approve "+rev[:12]) || strings.Contains(out.String(), "/#") {
		t.Fatal(out.String())
	}
	proof := "approve " + rev[:12] + "\n"
	if s.confirm("stale", "", strings.NewReader(proof)) == nil || s.confirm(id, "", strings.NewReader("approve\n")) == nil {
		t.Fatal("missing revision accepted")
	}
	if s.confirm("", strings.Repeat("b", 40), strings.NewReader("yes\n")) == nil || s.confirm("", rev, strings.NewReader("\n")) == nil {
		t.Fatal("unconfirmed or stale approval accepted")
	}
	if err := s.confirm("", rev, strings.NewReader("yes\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, id+".approve")); err != nil || !strings.Contains(out.String(), "image diff") {
		t.Fatal("approval missing")
	}
	if err := s.request(&j, "app", "Release", rev, "", "app change"); err != nil {
		t.Fatal(err)
	}
	// Success would make root wait for a result that never comes.
	out.Reset()
	if err := s.confirm("", "", strings.NewReader(proof)); err == nil || !strings.Contains(out.String(), "herald approve "+rev[:12]) || !strings.Contains(out.String(), "herald review "+j.Pending["app"].ID) {
		t.Fatalf("two requests without a choice: %v\n%s", err, &out)
	}
	delete(j.Pending, "")
	if err := s.publish(j); err != nil {
		t.Fatal(err)
	}
	if err := s.confirm("", rev, strings.NewReader("yes\n")); err == nil {
		t.Fatal("infrastructure shortcut approved an app")
	}
	s.origin = "https://review.example.com"
	if err := s.reviewLocal(t.Context(), []string{"approve", rev}); err == nil || !strings.Contains(err.Error(), "passkey") {
		t.Fatal("web mode offered local approval")
	}
}

// A README that Herald never reads must not make a pushed proposal impossible
// to approve, nor impossible to delete later.
func TestTerminalApproval_HiddenCharactersAreSpelledOut(t *testing.T) {
	f := newFixture(t)
	f.origin = "local"
	out := f.out.(*bytes.Buffer)
	put(t, filepath.Join(f.infra, "server.json"), `{"server":"test","stacks":{}}`)
	readme := filepath.Join(f.infra, "stacks/web/README")
	put(t, readme, "crlf\r\nteam \U0001F468\u200D\U0001F4BB\nlatin1 \xe9\n")
	approve := func(want ...string) {
		t.Helper()
		rev := f.commit(f.infra)
		git(t, f.infra, true, "push", f.repo(), "main")
		f.run("sync", "")
		out.Reset()
		if err := f.confirm("", rev, strings.NewReader("yes\n")); err != nil {
			t.Fatal(err)
		}
		for _, text := range want {
			if !strings.Contains(out.String(), text) {
				t.Errorf("diff lacks %q:\n%s", text, out)
			}
		}
		f.run("drain", "")
		if j, err := f.load(); err != nil || j.Approved != rev {
			t.Fatalf("approved %q, want %q: %v", j.Approved, rev, err)
		}
	}
	approve("+crlf<U+000D>\n", "\U0001F468<U+200D>\U0001F4BB", "latin1 <0xE9>\n")
	if err := os.Remove(readme); err != nil {
		t.Fatal(err)
	}
	approve("-crlf<U+000D>\n")
}

func TestResolveSHA(t *testing.T) {
	f := newFixture(t)
	bin := t.TempDir()
	put(t, filepath.Join(bin, "runuser"), "#!/bin/sh\n[ \"$1 $2 $3\" = '-u herald --' ] || exit 1\nshift 3\nexec \"$@\"\n")
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	put(t, filepath.Join(f.infra, "server.json"), `{"server":"test","stacks":{}}`)
	put(t, filepath.Join(f.infra, "stacks/web/README"), "text\n")
	rev := f.commit(f.infra)
	git(t, f.infra, true, "push", f.repo(), "main")

	// These two blobs share their first seven digits.
	const first, second = "65ba8cae7850387c74df8a787d14c4f7e8e77e71", "65ba8cacde97092225a2a34c9d1556fef428bdbb"
	for name, content := range map[string]string{first: "20738", second: "37901"} {
		file := filepath.Join(t.TempDir(), "blob")
		put(t, file, content)
		if got := git(t, f.infra, true, "--git-dir="+f.repo(), "hash-object", "-w", file); got != name {
			t.Fatalf("blob is %s, want %s", got, name)
		}
	}
	// A branch named like a prefix must not redirect the approval.
	git(t, f.infra, true, "--git-dir="+f.repo(), "branch", first[:8], rev)

	for name, tc := range map[string]struct{ prefix, want string }{
		"prefix":        {rev[:12], rev},
		"uppercase":     {strings.ToUpper(rev[:12]), rev},
		"full":          {rev, rev},
		"branch name":   {first[:8], first},
		"ambiguous":     {first[:7], ""},
		"unknown":       {strings.Repeat("0", 12), ""},
		"unknown full":  {strings.Repeat("0", 40), ""},
		"too short":     {rev[:6], ""},
		"too long":      {rev + "0", ""},
		"revision name": {"main", ""},
		"option":        {"--all", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := f.resolveSHA(t.Context(), tc.prefix)
			if got != tc.want || (err == nil) != (tc.want != "") {
				t.Errorf("resolveSHA(%q) = %q, %v, want %q", tc.prefix, got, err, tc.want)
			}
		})
	}
}
