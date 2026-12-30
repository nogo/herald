package helper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/config"
)

// fakeNativeBin puts systemctl and systemd-creds on PATH. systemd-creds
// encrypt writes "CRED:" and its stdin to the output file.
func fakeNativeBin(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(bin, "calls.log")
	scripts := map[string]string{
		"systemctl": "#!/bin/sh\necho \"systemctl $*\" >> " + log + "\n" + running,
		"systemd-creds": "#!/bin/sh\necho \"systemd-creds $*\" >> " + log + "\n" +
			"for a; do out=$a; done\n{ printf 'CRED:'; cat; } > \"$out\"\n",
	}
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func nativeRuntime(t *testing.T) *Runtime {
	t.Helper()
	rt := newRuntime(t, newStore(t))
	dir := t.TempDir()
	rt.NativeDir = filepath.Join(dir, "native")
	rt.CredDir = filepath.Join(dir, "creds")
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
	if err := rt.Store.Set("anvil/session", "s3cret"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rt.ResolvConf, []byte("nameserver 192.168.42.1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	sum := upload(t, rt, "ELF binary")
	err := rt.applyNative(context.Background(), NativeApply{
		Stack: "anvil", Binary: sum,
		Secrets: []config.SecretRef{
			{Key: "anvil/session", Type: "env", Target: "ANVIL_SESSION_SECRET"},
			{Key: "anvil/token", Type: "credential", Target: "ANVIL_TOKEN", Generate: "hex"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	unit := readLog(t, filepath.Join(rt.UnitDir, "herald-anvil.service"))
	bin := filepath.Join(rt.NativeDir, "anvil", sum)
	for _, want := range []string{
		`ExecStart="/usr/local/bin/herald" "exec-creds" "--env" "ANVIL_SESSION_SECRET" "--" "` + bin + `"`,
		"DynamicUser=yes",
		"StateDirectory=herald-anvil",
		"LoadCredentialEncrypted=ANVIL_SESSION_SECRET:" + filepath.Join(rt.CredDir, "anvil", "ANVIL_SESSION_SECRET.cred"),
		"LoadCredentialEncrypted=ANVIL_TOKEN:" + filepath.Join(rt.CredDir, "anvil", "ANVIL_TOKEN.cred"),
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
	cred := readLog(t, filepath.Join(rt.CredDir, "anvil", "ANVIL_SESSION_SECRET.cred"))
	if cred != "CRED:s3cret" {
		t.Errorf("credential = %q", cred)
	}
	calls := readLog(t, log)
	for _, want := range []string{"systemd-creds encrypt --name=ANVIL_SESSION_SECRET -", "systemctl daemon-reload", "systemctl enable herald-anvil.service", "systemctl restart herald-anvil.service"} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing call %q in:\n%s", want, calls)
		}
	}
	if strings.Contains(calls, "s3cret") {
		t.Error("a secret value reached a command line")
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
		"another stack's key": {Stack: "anvil", Binary: sum, Secrets: []config.SecretRef{{Key: "budget/x", Type: "env", Target: "X"}}},
		"reserved key":        {Stack: "anvil", Binary: sum, Secrets: []config.SecretRef{{Key: "herald/github_token", Type: "env", Target: "X"}}},
		"credential path":     {Stack: "anvil", Binary: sum, Secrets: []config.SecretRef{{Key: "anvil/x", Type: "credential", Target: "../age.key"}}},
		"binary path":         {Stack: "anvil", Binary: "../../../bin/sh"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := checkNative(in); !errors.Is(err, errRefused) {
				t.Fatalf("err = %v, want refused", err)
			}
		})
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
