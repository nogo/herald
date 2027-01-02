package helper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/config"
)

// fakeNativeBin puts a systemctl on PATH and returns the log of its calls.
func fakeNativeBin(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "calls.log")
	script := "#!/bin/sh\necho \"systemctl $*\" >> " + log + "\n" + running
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func nativeRuntime(t *testing.T) *Runtime {
	t.Helper()
	rt := newRuntime(t, newStore(t))
	dir := t.TempDir()
	rt.NativeDir = filepath.Join(dir, "native")
	rt.UnitDir = filepath.Join(dir, "units")
	rt.HeraldBin = "/usr/local/bin/herald"
	return rt
}

func upload(t *testing.T, rt *Runtime, content string) string {
	t.Helper()
	sum, err := rt.storeBinary("anvil", strings.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	want := sha256.Sum256([]byte(content))
	if sum != hex.EncodeToString(want[:]) {
		t.Fatalf("stored under %s, want the content's SHA-256", sum)
	}
	return sum
}

func TestApplyNative(t *testing.T) {
	log := fakeNativeBin(t)
	rt := nativeRuntime(t)
	if err := rt.Store.Set(t.Context(), "anvil/ANVIL_SESSION_SECRET", "s3cret"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rt.ResolvConf, []byte("nameserver 192.168.42.1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	file := func(key string) string {
		path, err := rt.Store.Path(key)
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	sum := upload(t, rt, "ELF binary")
	err := rt.applyNative(context.Background(), NativeApply{
		Stack: "anvil", Binary: sum,
		Secrets: config.Secrets{"ANVIL_SESSION_SECRET": "manual", "ANVIL_TOKEN": "hex"},
	})
	if err != nil {
		t.Fatal(err)
	}
	unit := readLog(t, filepath.Join(rt.UnitDir, "herald-anvil.service"))
	bin := filepath.Join(rt.NativeDir, "anvil", sum)
	for _, want := range []string{
		`ExecStart="/usr/local/bin/herald" "exec-creds" "--env" "ANVIL_SESSION_SECRET" "--env" "ANVIL_TOKEN" "--" "` + bin + `"`,
		"DynamicUser=yes",
		"StateDirectory=herald-anvil",
		"LoadCredentialEncrypted=ANVIL_SESSION_SECRET:" + file("anvil/ANVIL_SESSION_SECRET") + "\n",
		"LoadCredentialEncrypted=ANVIL_TOKEN:" + file("anvil/ANVIL_TOKEN") + "\n",
		"IPAddressDeny=10.0.0.0/8\n",
		"IPAddressDeny=100.64.0.0/10\n",
		"IPAddressDeny=169.254.0.0/16\n",
		"IPAddressDeny=fc00::/7\n",
		"IPAddressAllow=localhost\nIPAddressAllow=192.168.42.1\n",
		"MemoryMax=2G\nMemorySwapMax=0\nTasksMax=1024\n",
		"ProtectSystem=strict",
		"InaccessiblePaths=-/run/herald -/run/herald-caddy -/run/herald-approvals.sock -/run/herald-webhook.sock",
		"InaccessiblePaths=-/run/docker.sock -/run/podman",
		"CapabilityBoundingSet=\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "s3cret") {
		t.Error("a secret value is in the unit file")
	}
	if v, err := rt.Store.Get(t.Context(), "anvil/ANVIL_TOKEN"); err != nil || len(v) != 64 {
		t.Errorf("generated secret not stored: %q, %v", v, err)
	}
	calls := readLog(t, log)
	for _, want := range []string{"systemctl daemon-reload", "systemctl enable herald-anvil.service", "systemctl restart herald-anvil.service"} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing call %q in:\n%s", want, calls)
		}
	}
}

// systemd expands nothing in a quoted argument, and quotes cannot end it.
func TestQuoteUnit(t *testing.T) {
	for in, want := range map[string]string{`a"b`: `"a\"b"`, "%h": `"%%h"`, "$HOME": `"$$HOME"`, `c\d`: `"c\\d"`} {
		if got := quoteUnit(in); got != want {
			t.Errorf("quoteUnit(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestApplyNative_Refusals(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for name, in := range map[string]NativeApply{
		"another stack's key": {Stack: "anvil", Binary: sum, Secrets: config.Secrets{"../budget/X": "manual"}},
		"option":              {Stack: "anvil", Binary: sum, Secrets: config.Secrets{"--env": "manual"}},
		"unknown kind":        {Stack: "anvil", Binary: sum, Secrets: config.Secrets{"X": ""}},
		"binary path":         {Stack: "anvil", Binary: "../../../bin/sh"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := checkNative(in); !errors.Is(err, errRefused) {
				t.Fatalf("err = %v, want refused", err)
			}
		})
	}
}

// systemd moves an existing state directory to the app that asks for its name.
func TestApplyNative_RefusesEveryStateDirectoryOfHerald(t *testing.T) {
	script, err := os.ReadFile("../../install/setup.sh")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, m := range regexp.MustCompile(`/var/lib/herald-([a-z]+)`).FindAllStringSubmatch(string(script), -1) {
		names[m[1]] = true
	}
	if len(names) < 5 {
		t.Fatalf("found only %v in the installer", names)
	}
	sum := strings.Repeat("a", 64)
	for name := range names {
		if err := checkNative(NativeApply{Stack: name, Binary: sum}); !errors.Is(err, errRefused) {
			t.Errorf("stack %s would get /var/lib/herald-%s: %v", name, name, err)
		}
	}
	if err := checkNative(NativeApply{Stack: "anvil", Binary: sum}); err != nil {
		t.Errorf("ordinary stack: %v", err)
	}
}

func TestApplyNative_UnknownBinary(t *testing.T) {
	fakeNativeBin(t)
	rt := nativeRuntime(t)
	err := rt.applyNative(context.Background(), NativeApply{Stack: "anvil", Binary: strings.Repeat("b", 64)})
	if err == nil || !strings.Contains(err.Error(), "was not uploaded") {
		t.Fatalf("err = %v", err)
	}
}

func TestPruneBinaries_KeepsCurrentAndPrevious(t *testing.T) {
	rt := nativeRuntime(t)
	var sums []string
	for _, c := range []string{"v1", "v2", "v3"} {
		sums = append(sums, upload(t, rt, c))
	}
	// Make the order of uploads the order of modification times.
	for i, s := range sums {
		ts := int64(1700000000 + i)
		p := filepath.Join(rt.NativeDir, "anvil", s)
		if err := os.Chtimes(p, timeAt(ts), timeAt(ts)); err != nil {
			t.Fatal(err)
		}
	}
	rt.pruneBinaries("anvil", sums[2])
	for i, s := range sums {
		_, err := os.Stat(filepath.Join(rt.NativeDir, "anvil", s))
		if kept := err == nil; kept != (i >= 1) {
			t.Errorf("binary %d kept = %v", i, kept)
		}
	}
}

func TestDownNative(t *testing.T) {
	log := fakeNativeBin(t)
	rt := nativeRuntime(t)
	if err := rt.downNative(context.Background(), "anvil"); err != nil {
		t.Fatalf("down without unit: %v", err)
	}
	if err := writeFileAtomic(filepath.Join(rt.UnitDir, "herald-anvil.service"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := rt.downNative(context.Background(), "anvil"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readLog(t, log), "systemctl disable --now herald-anvil.service") {
		t.Error("service not disabled")
	}
	if _, err := os.Stat(filepath.Join(rt.UnitDir, "herald-anvil.service")); !os.IsNotExist(err) {
		t.Error("unit not removed")
	}
}

func TestUploadOverSocket_PinnedRefused(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("running as root")
	}
	rt := nativeRuntime(t)
	srv := &Server{Store: newStore(t), WorkerUID: os.Getuid(), Runtime: rt, Logger: discard()}
	c := &Client{http: serve(t, srv)}
	sum, err := c.UploadNative(context.Background(), "anvil", bytes.NewReader([]byte("ELF")))
	if err != nil || len(sum) != 64 {
		t.Fatalf("upload: %q, %v", sum, err)
	}
	if err := rt.setPin("anvil", true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UploadNative(context.Background(), "anvil", bytes.NewReader([]byte("ELF2"))); err == nil || !strings.Contains(err.Error(), "pinned") {
		t.Fatalf("pinned upload: %v", err)
	}
}

func timeAt(unix int64) time.Time { return time.Unix(unix, 0) }

func TestUploadNative_FailedUpdatesKeepInstalledBinary(t *testing.T) {
	fakeNativeBin(t)
	rt := nativeRuntime(t)
	c := &Client{http: serve(t, &Server{WorkerUID: os.Getuid(), Runtime: rt, Logger: discard()})}
	dir := filepath.Join(rt.NativeDir, "anvil")
	var installed string
	for i, body := range []string{"installed", "second", "third"} {
		sum, err := c.UploadNative(t.Context(), "anvil", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		in := NativeApply{Stack: "anvil", Binary: sum}
		if i == 0 {
			installed = filepath.Join(dir, sum)
			if err := c.ApplyNative(t.Context(), in); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(installed, timeAt(1), timeAt(1)); err != nil {
				t.Fatal(err)
			}
			continue
		}
		in.Secrets = config.Secrets{"MISSING": "manual"}
		if err := c.ApplyNative(t.Context(), in); err == nil || !strings.Contains(err.Error(), "MISSING") {
			t.Fatalf("expected a missing credential, got %v", err)
		}
	}
	if got := readLog(t, installed); got != "installed" {
		t.Fatalf("installed executable contains %q", got)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 2 {
		t.Fatalf("want installed binary and latest upload, got %v, %v", files, err)
	}
}

func TestStoreBinary_RejectsEmptyUpload(t *testing.T) {
	rt := nativeRuntime(t)
	if _, err := rt.storeBinary("anvil", strings.NewReader("")); err == nil {
		t.Fatal("accepted an empty executable")
	}
	if files, err := os.ReadDir(filepath.Join(rt.NativeDir, "anvil")); err != nil || len(files) != 0 {
		t.Fatalf("files after failed upload: %v, %v", files, err)
	}
}

func TestWriteFileAtomic_LeavesUnrelatedTemporaryFileAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pinned")
	if err := os.WriteFile(path+".tmp", []byte("other"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(path, []byte("anvil\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := readLog(t, path+".tmp"); got != "other" {
		t.Fatalf("overwrote temporary file: %q", got)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("wrong permissions: %v, %v", info, err)
	}
}
