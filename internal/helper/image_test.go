package helper

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPodmanHostPolicy(t *testing.T) {
	log := fakeNativeBin(t)
	rt := nativeRuntime(t)
	c := &Client{http: serve(t, &Server{WorkerUID: os.Getuid(), Runtime: rt, Logger: discard()})}
	repo := "registry.example.com/org/app@sha256:"
	old := repo + strings.Repeat("a", 64)
	next := repo + strings.Repeat("b", 64)
	apply := func(stack, image string) error { return c.ApplyImage(t.Context(), ImageApply{stack, image}) }
	if apply("mail", next) == nil || c.DownImage(t.Context(), "mail") == nil {
		t.Fatal("unprovisioned unit accepted")
	}
	file := filepath.Join(filepath.Dir(rt.PinFile), "images", "mail.env")
	if err := writeFileAtomic(file, []byte("HERALD_IMAGE="+old+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(rt.UnitDir, "herald.image-mail.service")
	if err := writeFileAtomic(unit, []byte("host unit"), 0644); err != nil {
		t.Fatal(err)
	}
	podman := filepath.Join(filepath.Dir(log), "podman")
	if err := os.WriteFile(podman, []byte("#!/bin/sh\nexit 1\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if apply("mail", next) == nil || readLog(t, file) != "HERALD_IMAGE="+old+"\n" {
		t.Fatal("failed pull changed the pin")
	}
	if err := os.WriteFile(podman, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{next + "\nX=1", "registry.example.com/org/app:latest", strings.Replace(next, "org/", "other/", 1), next[:len(next)-1]} {
		if apply("mail", bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if apply("../mail", next) == nil {
		t.Fatal("invalid stack")
	}
	if err := rt.setPin("mail", true); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 && (apply("mail", next) == nil || c.DownImage(t.Context(), "mail") == nil) {
		t.Fatal("ignored pin")
	}
	if err := rt.setPin("mail", false); err != nil {
		t.Fatal(err)
	}
	if err := apply("mail", next); err != nil {
		t.Fatal(err)
	}
	if err := c.DownImage(t.Context(), "mail"); err != nil {
		t.Fatal(err)
	}
	if readLog(t, file) != "HERALD_IMAGE="+next+"\n" || readLog(t, unit) != "host unit" || !strings.Contains(readLog(t, log), "disable --now herald.image-mail.service") {
		t.Fatal("unexpected unit change")
	}
}

func TestPodman_PrunesOldImages(t *testing.T) {
	log := fakeNativeBin(t)
	rt := nativeRuntime(t)
	c := &Client{http: serve(t, &Server{WorkerUID: os.Getuid(), Runtime: rt, Logger: discard()})}
	repo := "registry.example.com/org/app"
	image := func(digit string) string { return repo + "@sha256:" + strings.Repeat(digit, 64) }
	pins := filepath.Join(filepath.Dir(rt.PinFile), "images")
	for file, content := range map[string]string{
		filepath.Join(pins, "mail.env"):                        "HERALD_IMAGE=" + image("b") + "\n",
		filepath.Join(pins, "spare.env"):                       "HERALD_IMAGE=" + image("d") + "\n",
		filepath.Join(rt.UnitDir, "herald.image-mail.service"): "host unit",
	} {
		if err := writeFileAtomic(file, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// As in real Podman, the listed ID has a prefix that inspect omits.
	podman := `#!/bin/sh
echo "podman $*" >> ` + log + `
case "$*" in
*"image inspect"*) for image; do :; done; digest=${image##*:}; echo "id-${digest%"${digest#?}"}";;
*"image ls"*)
	for id in a b c d; do echo "sha256:id-$id ` + repo + ` <none>"; done
	echo "sha256:id-e ` + repo + ` v1"
	echo "sha256:id-f ` + repo + `-other <none>";;
esac
`
	if err := os.WriteFile(filepath.Join(filepath.Dir(log), "podman"), []byte(podman), 0755); err != nil {
		t.Fatal(err)
	}
	// Repeating the pinned digest says nothing about what came before it.
	if err := c.ApplyImage(t.Context(), ImageApply{"mail", image("b")}); err != nil {
		t.Fatal(err)
	}
	if calls := readLog(t, log); strings.Contains(calls, "image rm") {
		t.Fatalf("a repeated deploy removed images:\n%s", calls)
	}
	if err := c.ApplyImage(t.Context(), ImageApply{"mail", image("c")}); err != nil {
		t.Fatal(err)
	}
	if calls := readLog(t, log); strings.Count(calls, "image rm") != 1 || !strings.Contains(calls, "podman image rm id-a\n") {
		t.Fatalf("want only the oldest untagged image removed:\n%s", calls)
	}
}
