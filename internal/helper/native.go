package helper

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nogo/herald/internal/atomicfile"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/sockhttp"
)

// A native stack is a binary run as the system service herald-<stack> with
// DynamicUser=yes: a fresh uid per start, no writable file outside its state
// directory, and the same network rule as a Quadlet stack: no private address
// but localhost and the host's DNS servers.
// The helper writes that unit itself from fixed fields; nothing from the
// caller becomes a directive, only checked values inside directives.

// Operation paths of the native runtime.
const (
	OpNativeBinary = "/v1/native/binary"
	OpNativeApply  = "/v1/native/apply"
	OpNativeDown   = "/v1/native/down"
)

// maxBinary bounds an uploaded binary.
const maxBinary = 512 << 20

// NativeApply installs or updates a native stack. Binary is the SHA-256 the
// helper returned for an upload; the rest are values of the unit.
type NativeApply struct {
	Stack   string         `json:"stack"`
	Binary  string         `json:"binary"`
	Secrets config.Secrets `json:"secrets,omitempty"`
}

// Uploaded is the reply to a binary upload.
type Uploaded struct {
	SHA256 string `json:"sha256"`
}

// NativeService is the system service a native stack runs as.
func NativeService(stack string) string { return "herald-" + stack + ".service" }

var sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *Server) nativeRoutes(mux *http.ServeMux) {
	rt := s.Runtime
	mux.HandleFunc("POST "+OpNativeBinary, func(w http.ResponseWriter, r *http.Request) {
		c := callerOf(r)
		stack := r.URL.Query().Get("stack")
		if c == callerOther {
			sockhttp.WriteError(w, http.StatusForbidden, "only root and the herald user may call the helper")
			return
		}
		var sum string
		err := rt.guard(r.Context(), c, stack, func() error {
			var err error
			sum, err = rt.storeBinary(stack, http.MaxBytesReader(w, r.Body, maxBinary))
			if err == nil {
				// Uploads without an apply must not pile up.
				rt.pruneBinaries(stack, sum)
			}
			return err
		})
		switch {
		case errors.Is(err, errRefused):
			sockhttp.WriteError(w, http.StatusForbidden, err.Error())
			return
		case err != nil:
			sockhttp.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		sockhttp.WriteJSON(w, http.StatusOK, Uploaded{SHA256: sum})
	})
	mux.HandleFunc("POST "+OpNativeApply, handle(s.Logger, OpNativeApply, func(ctx context.Context, c caller, in NativeApply) (Done, error) {
		return Done{}, rt.guard(ctx, c, in.Stack, func() error { return rt.applyNative(ctx, in) })
	}))
	mux.HandleFunc("POST "+OpNativeDown, handle(s.Logger, OpNativeDown, func(ctx context.Context, c caller, in StackCall) (Done, error) {
		return Done{}, rt.guard(ctx, c, in.Stack, func() error { return rt.downNative(ctx, in.Stack) })
	}))
}

// storeBinary writes an uploaded binary, root-owned and executable, under
// NativeDir/<stack>/<sha256>, hashing as it writes. The name is the hash the
// helper computed, never one the caller claims.
func (rt *Runtime) storeBinary(stack string, body io.Reader) (string, error) {
	dir := filepath.Join(rt.NativeDir, stack)
	if err := atomicfile.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("creating %s: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, ".upload-")
	if err != nil {
		return "", fmt.Errorf("storing binary: %w", err)
	}
	defer os.Remove(f.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), body)
	if err == nil && n == 0 {
		err = errors.New("empty native executable")
	}
	if err == nil {
		err = f.Chmod(0755)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", fmt.Errorf("storing binary: %w", err)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if err := os.Rename(f.Name(), filepath.Join(dir, sum)); err != nil {
		return "", fmt.Errorf("storing binary: %w", err)
	}
	return sum, atomicfile.SyncDir(dir)
}

// checkNative validates every value that goes into the unit.
func checkNative(in NativeApply) error {
	if !sha256HexRe.MatchString(in.Binary) {
		return refuse("binary %q is not a SHA-256 the helper returned", in.Binary)
	}
	if config.HeraldState(in.Stack) {
		return refuse("stack name %q: its data would go to /var/lib/herald-%s, a directory of Herald itself; rename the stack", in.Stack, in.Stack)
	}
	return checkSecrets(in.Stack, in.Secrets)
}

func (rt *Runtime) applyNative(ctx context.Context, in NativeApply) error {
	if err := checkNative(in); err != nil {
		return err
	}
	bin := filepath.Join(rt.NativeDir, in.Stack, in.Binary)
	if info, err := os.Stat(bin); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("binary %s was not uploaded for stack %s", in.Binary, in.Stack)
	}
	creds, err := rt.credentials(ctx, in.Stack, in.Secrets)
	if err != nil {
		return err
	}
	unit := nativeUnit(in, bin, rt.HeraldBin, creds, nameservers(rt.ResolvConf))
	if err := writeFileAtomic(filepath.Join(rt.UnitDir, NativeService(in.Stack)), []byte(unit), 0644); err != nil {
		return err
	}
	if err := run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err := run(ctx, "systemctl", "enable", NativeService(in.Stack)); err != nil {
		return err
	}
	if err := rt.start(ctx, NativeService(in.Stack)); err != nil {
		return err
	}
	rt.pruneBinaries(in.Stack, in.Binary)
	rt.Logger.Info("native stack applied", "stack", in.Stack, "binary", in.Binary[:12], "secrets", len(in.Secrets))
	return nil
}

// credentials maps each secret to its encrypted file. systemd decrypts it into
// the service's private credentials directory at start.
func (rt *Runtime) credentials(ctx context.Context, stack string, wanted config.Secrets) (map[string]string, error) {
	if err := rt.Store.Ensure(ctx, stack, wanted); err != nil {
		return nil, err
	}
	files := map[string]string{}
	for name := range wanted {
		path, err := rt.Store.Path(stack + "/" + name)
		if err != nil {
			return nil, err
		}
		files[name] = path
	}
	return files, nil
}

// Keep the upload and the binary systemd still needs. Without a distinct
// installed binary, keep the newest other upload for a possible redeploy.
func (rt *Runtime) pruneBinaries(stack, current string) {
	unit, err := os.ReadFile(filepath.Join(rt.UnitDir, NativeService(stack)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// If we cannot identify the installed executable, leave it alone.
		rt.Logger.Warn("skipping native cleanup", "stack", stack, "error", err)
		return
	}
	dir := filepath.Join(rt.NativeDir, stack)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var keep string
	var newest time.Time
	for _, e := range entries {
		if e.Name() == current || !sha256HexRe.MatchString(e.Name()) {
			continue
		}
		// The executable is a quoted argument even with exec-creds.
		if strings.Contains(string(unit), quoteUnit(filepath.Join(dir, e.Name()))) {
			keep = e.Name()
			break
		}
		if info, err := e.Info(); err == nil && info.ModTime().After(newest) {
			keep, newest = e.Name(), info.ModTime()
		}
	}
	for _, e := range entries {
		if e.Name() != current && e.Name() != keep && sha256HexRe.MatchString(e.Name()) {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

func (rt *Runtime) downNative(ctx context.Context, stack string) error {
	unit := filepath.Join(rt.UnitDir, NativeService(stack))
	if _, err := os.Stat(unit); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := run(ctx, "systemctl", "disable", "--now", NativeService(stack)); err != nil {
		return err
	}
	if err := os.Remove(unit); err != nil {
		return fmt.Errorf("removing %s: %w", unit, err)
	}
	if err := atomicfile.SyncDir(rt.UnitDir); err != nil {
		return err
	}
	return run(ctx, "systemctl", "daemon-reload")
}

// quoteUnit quotes one argument of ExecStart=: backslash and quote escaped, and
// % and $ doubled, so systemd expands nothing.
func quoteUnit(v string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(v) + `"`
}

// nativeUnit renders the service. Its directives are fixed; in fills only
// values, each checked by checkNative and quoted by quoteUnit.
func nativeUnit(in NativeApply, bin, heraldBin string, creds map[string]string, resolvers []string) string {
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	state := "herald-" + in.Stack
	line("%s", nativeUnitHeader(in.Stack))
	line("[Unit]")
	line("Description=herald native stack %s", in.Stack)
	line("After=network-online.target")
	line("Wants=network-online.target")
	line("")
	line("[Service]")
	line("Type=simple")

	exec := []string{bin}
	if len(in.Secrets) > 0 {
		// herald exec-creds turns credentials into environment variables,
		// then replaces itself with the binary: systemd cannot do that alone.
		exec = []string{heraldBin, "exec-creds"}
		for _, name := range slices.Sorted(maps.Keys(in.Secrets)) {
			exec = append(exec, "--env", name)
		}
		exec = append(exec, "--", bin)
	}
	quoted := make([]string, len(exec))
	for i, a := range exec {
		quoted[i] = quoteUnit(a)
	}
	line("ExecStart=%s", strings.Join(quoted, " "))
	line("Restart=on-failure")
	line("RestartSec=5")
	line("")
	line("DynamicUser=yes")
	line("StateDirectory=%s", state)
	line("StateDirectoryMode=0700")
	line("WorkingDirectory=%%S/%s", state)
	for _, k := range []string{"HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		line("Environment=%s=%%S/%s", k, state)
	}
	for _, t := range slices.Sorted(maps.Keys(creds)) {
		line("LoadCredentialEncrypted=%s:%s", t, creds[t])
	}
	line("UMask=0077")
	line("MemoryMax=%s", memoryLimit)
	line("MemorySwapMax=0")
	line("TasksMax=%d", tasksLimit)
	line("")
	line("NoNewPrivileges=yes")
	line("CapabilityBoundingSet=")
	line("AmbientCapabilities=")
	line("ProtectSystem=strict")
	line("ProtectHome=yes")
	// Keep host control sockets out of the app's mount namespace even
	// when an operator accidentally grants wider socket permissions.
	line("InaccessiblePaths=-/run/herald -/run/herald-caddy -/run/herald-approvals.sock -/run/herald-webhook.sock")
	line("InaccessiblePaths=-/run/docker.sock -/run/podman")
	line("PrivateTmp=yes")
	line("PrivateDevices=yes")
	line("ProtectProc=invisible")
	line("ProcSubset=pid")
	line("ProtectKernelTunables=yes")
	line("ProtectKernelModules=yes")
	line("ProtectKernelLogs=yes")
	line("ProtectControlGroups=yes")
	line("ProtectClock=yes")
	line("ProtectHostname=yes")
	line("RestrictNamespaces=yes")
	line("RestrictRealtime=yes")
	line("RestrictSUIDSGID=yes")
	line("LockPersonality=yes")
	line("MemoryDenyWriteExecute=yes")
	line("SystemCallArchitectures=native")
	line("SystemCallFilter=@system-service")
	line("SystemCallFilter=~@privileged @resources")
	line("SystemCallErrorNumber=EPERM")
	line("")
	line("RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6")
	// An allowed address wins over a denied one. Everything else is open.
	for _, r := range slices.Concat(privateV4, privateV6) {
		line("IPAddressDeny=%s", r)
	}
	line("IPAddressAllow=localhost")
	// systemd cannot filter by port, so a native app reaches every port of a
	// resolver. The firewall of a Quadlet stack allows DNS only.
	for _, a := range resolvers {
		line("IPAddressAllow=%s", a)
	}
	line("")
	line("[Install]")
	line("WantedBy=multi-user.target")
	return b.String()
}

func nativeUnitHeader(stack string) string {
	return "# Written by the herald helper for native stack " + stack + ". Edits are overwritten on the next deploy."
}

// checkSecrets keeps a stack to its own secrets. The helper builds each key from
// the stack and the name, so neither may hold a slash.
func checkSecrets(stack string, wanted config.Secrets) error {
	if err := checkStack(stack); err != nil {
		return err
	}
	if err := wanted.Validate(); err != nil {
		return refuse("%v", err)
	}
	return nil
}
