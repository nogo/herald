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
		"systemctl": "#!/bin/sh\necho \"systemctl $*\" >> " + log + "\n",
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
	sum := upload(t, rt, "ELF binary")
	err := rt.applyNative(context.Background(), NativeApply{
		Stack: "anvil", Binary: sum,
		Args:       []string{"--listen", "0.0.0.0:8640"},
		Env:        map[string]string{"LOG": "info"},
		Allow:      []string{"100.64.0.5", "10.0.0.0/8"},
		Interfaces: []string{"wt0"},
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
		`ExecStart="/usr/local/bin/herald" "exec-creds" "--env" "ANVIL_SESSION_SECRET" "--" "` + bin + `" "--listen" "0.0.0.0:8640"`,
		"DynamicUser=yes",
		"StateDirectory=herald-anvil",
		`Environment="LOG=info"`,
		"LoadCredentialEncrypted=ANVIL_SESSION_SECRET:" + filepath.Join(rt.CredDir, "anvil", "ANVIL_SESSION_SECRET.cred"),
		"LoadCredentialEncrypted=ANVIL_TOKEN:" + filepath.Join(rt.CredDir, "anvil", "ANVIL_TOKEN.cred"),
		"IPAddressDeny=any",
		"IPAddressAllow=localhost",
		"IPAddressAllow=100.64.0.5",
		"IPAddressAllow=10.0.0.0/8",
		"RestrictNetworkInterfaces=lo wt0",
		"ProtectSystem=strict",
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

// Values can never add a directive: a newline is refused, and quoting keeps
// %, $ and quotes inside the one value.
func TestNativeUnit_ValuesStayValues(t *testing.T) {
	unit := nativeUnit(NativeApply{
		Stack: "anvil", Binary: strings.Repeat("a", 64),
		Args: []string{`a"b`, "%h", "$HOME", `c\d`},
		Env:  map[string]string{"X": `"; rm -rf /`, "Y": "a$b%c"},
	}, "/bin/anvil", "/usr/local/bin/herald", nil)
	for _, want := range []string{`"a\"b" "%%h" "$$HOME" "c\\d"`, `Environment="X=\"; rm -rf /"`, `Environment="Y=a$b%%c"`} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	for _, line := range strings.Split(unit, "\n") {
		if strings.HasPrefix(line, "ExecStartPre") || strings.HasPrefix(line, "User=") {
			t.Errorf("unexpected directive %q", line)
		}
	}
}

func TestApplyNative_Refusals(t *testing.T) {
	sum := strings.Repeat("a", 64)
	for name, in := range map[string]NativeApply{
		"newline in arg":      {Stack: "anvil", Binary: sum, Args: []string{"x\nExecStartPre=+/bin/sh"}},
		"newline in env":      {Stack: "anvil", Binary: sum, Env: map[string]string{"A": "x\ny"}},
		"bad env name":        {Stack: "anvil", Binary: sum, Env: map[string]string{"A=B": "x"}},
		"hostname allow":      {Stack: "anvil", Binary: sum, Allow: []string{"any"}},
		"unit line in a zone": {Stack: "anvil", Binary: sum, Allow: []string{"fe80::1%x\nExecStartPre=+/bin/sh"}},
		"address with a zone": {Stack: "anvil", Binary: sum, Allow: []string{"fe80::1%eth0"}},
		"bad interface":       {Stack: "anvil", Binary: sum, Interfaces: []string{"lo wt0"}},
		"another stack's key": {Stack: "anvil", Binary: sum, Secrets: []config.SecretRef{{Key: "budget/x", Type: "env", Target: "X"}}},
		"daemon key":          {Stack: "anvil", Binary: sum, Secrets: []config.SecretRef{{Key: "herald/github_token", Type: "env", Target: "X"}}},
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
	srv := &Server{Store: newStore(t), DaemonUID: os.Getuid(), Runtime: rt, Logger: discard()}
	c := NewClient(serve(t, srv))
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

func TestNativeUnit_Limits(t *testing.T) {
	sum := strings.Repeat("a", 64)
	def := nativeUnit(NativeApply{Stack: "anvil", Binary: sum}, "/bin/x", "/h", nil)
	if !strings.Contains(def, "MemoryMax=2G\nMemorySwapMax=0\n") || !strings.Contains(def, "TasksMax=1024\n") {
		t.Errorf("default limits missing:\n%s", def)
	}
	set := nativeUnit(NativeApply{Stack: "anvil", Binary: sum, Limits: &config.Limits{Memory: "512M", Tasks: 64}}, "/bin/x", "/h", nil)
	if !strings.Contains(set, "MemoryMax=512M\n") || !strings.Contains(set, "TasksMax=64\n") {
		t.Errorf("stack limits missing:\n%s", set)
	}
	bad := NativeApply{Stack: "anvil", Binary: sum, Limits: &config.Limits{Memory: "2G\nExecStartPre=+/bin/sh"}}
	if err := checkNative(bad); !errors.Is(err, errRefused) {
		t.Errorf("injected memory limit: %v, want refused", err)
	}
}
