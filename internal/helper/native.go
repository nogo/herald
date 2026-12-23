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
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/sockhttp"
)

// A native stack is a binary run as the system service herald-<stack> with
// DynamicUser=yes: a fresh uid per start, no writable file outside its state
// directory, no network but localhost and the addresses its config allows.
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
// helper returned for an upload; the rest mirrors config.NativeConfig.
type NativeApply struct {
	Stack      string             `json:"stack"`
	Binary     string             `json:"binary"`
	Args       []string           `json:"args,omitempty"`
	Env        map[string]string  `json:"env,omitempty"`
	Allow      []string           `json:"allow,omitempty"`
	Interfaces []string           `json:"interfaces,omitempty"`
	Secrets    []config.SecretRef `json:"secrets,omitempty"`
	Limits     *config.Limits     `json:"limits,omitempty"`
}

// Uploaded is the reply to a binary upload.
type Uploaded struct {
	SHA256 string `json:"sha256"`
}

// NativeService is the system service a native stack runs as.
func NativeService(stack string) string { return "herald-" + stack + ".service" }

var (
	envNameRe    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	credNameRe   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	ifaceNameRe  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)
	sha256HexRe  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	controlChars = func(s string) bool {
		return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f })
	}
)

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
		err := rt.guard(c, stack, func() error {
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
	mux.HandleFunc("POST "+OpNativeApply, handle(s.Logger, OpNativeApply, func(c caller, in NativeApply) (Done, error) {
		return Done{}, rt.guard(c, in.Stack, func() error { return rt.applyNative(context.Background(), in) })
	}))
	mux.HandleFunc("POST "+OpNativeDown, handle(s.Logger, OpNativeDown, func(c caller, in StackCall) (Done, error) {
		return Done{}, rt.guard(c, in.Stack, func() error { return rt.downNative(context.Background(), in.Stack) })
	}))
}

// storeBinary writes an uploaded binary, root-owned and executable, under
// NativeDir/<stack>/<sha256>, hashing as it writes. The name is the hash the
// helper computed, never one the caller claims.
func (rt *Runtime) storeBinary(stack string, body io.Reader) (string, error) {
	dir := filepath.Join(rt.NativeDir, stack)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("creating %s: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, ".upload-")
	if err != nil {
		return "", fmt.Errorf("storing binary: %w", err)
	}
	defer os.Remove(f.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), body); err != nil {
		f.Close()
		return "", fmt.Errorf("receiving binary: %w", err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("storing binary: %w", err)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if err := os.Chmod(f.Name(), 0755); err != nil {
		return "", fmt.Errorf("storing binary: %w", err)
	}
	if err := os.Rename(f.Name(), filepath.Join(dir, sum)); err != nil {
		return "", fmt.Errorf("storing binary: %w", err)
	}
	return sum, nil
}

// checkNative validates every value that goes into the unit. config checks
// the same rules for good messages; these protect the server.
func checkNative(in NativeApply) error {
	if !sha256HexRe.MatchString(in.Binary) {
		return refuse("binary %q is not a SHA-256 the helper returned", in.Binary)
	}
	for _, a := range in.Args {
		if controlChars(a) {
			return refuse("an argument holds a control character")
		}
	}
	for k, v := range in.Env {
		if !envNameRe.MatchString(k) || controlChars(v) {
			return refuse("environment variable %q is not a plain one-line value", k)
		}
	}
	for _, a := range in.Allow {
		if !config.IsAddrOrRange(a) {
			return refuse("allow %q is not an IP address or CIDR range", a)
		}
	}
	for _, i := range in.Interfaces {
		if !ifaceNameRe.MatchString(i) {
			return refuse("interface %q is not an interface name", i)
		}
	}
	if err := checkSecretKeys(in.Stack, in.Secrets); err != nil {
		return err
	}
	if err := config.ValidateLimits(in.Limits); err != nil {
		return refuse("%v", err)
	}
	for _, ref := range in.Secrets {
		switch ref.Type {
		case config.NativeSecretEnv:
			if !envNameRe.MatchString(ref.Target) {
				return refuse("secret target %q is not an environment variable name", ref.Target)
			}
		case config.NativeSecretCredential:
			if !credNameRe.MatchString(ref.Target) {
				return refuse("secret target %q is not a credential name", ref.Target)
			}
		default:
			return refuse("secret %q: type %q is neither env nor credential", ref.Key, ref.Type)
		}
	}
	return nil
}

func (rt *Runtime) applyNative(ctx context.Context, in NativeApply) error {
	if err := checkNative(in); err != nil {
		return err
	}
	bin := filepath.Join(rt.NativeDir, in.Stack, in.Binary)
	if info, err := os.Stat(bin); err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("binary %s was not uploaded for stack %s", in.Binary, in.Stack)
	}
	creds, err := rt.sealCredentials(ctx, in.Stack, in.Secrets)
	if err != nil {
		return err
	}
	unit := nativeUnit(in, bin, rt.HeraldBin, creds)
	if err := writeFileAtomic(filepath.Join(rt.UnitDir, NativeService(in.Stack)), []byte(unit), 0644); err != nil {
		return err
	}
	if err := run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err := run(ctx, "systemctl", "enable", NativeService(in.Stack)); err != nil {
		return err
	}
	if err := restartServices(ctx, NativeService(in.Stack)); err != nil {
		return err
	}
	rt.pruneBinaries(in.Stack, in.Binary)
	rt.Logger.Info("native stack applied", "stack", in.Stack, "binary", in.Binary[:12], "secrets", len(in.Secrets))
	return nil
}

// sealCredentials encrypts each secret with systemd-creds for this machine
// into CredDir/<stack>/<target>.cred, which only root reads; systemd
// decrypts it into the service's private credentials directory at start.
// Credentials the stack no longer names are removed. It returns target →
// file.
func (rt *Runtime) sealCredentials(ctx context.Context, stack string, refs []config.SecretRef) (map[string]string, error) {
	dir := filepath.Join(rt.CredDir, stack)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("creating %s: %w", dir, err)
	}
	typed := make([]config.SecretRef, len(refs))
	for i, r := range refs {
		r.Type = "docker-secret" // one map keyed by target
		typed[i] = r
	}
	_, values, err := rt.Store.Resolve(typed)
	if err != nil {
		return nil, fmt.Errorf("resolving secrets: %w", err)
	}
	out := map[string]string{}
	for _, target := range slices.Sorted(maps.Keys(values)) {
		path := filepath.Join(dir, target+".cred")
		tmp := path + ".tmp"
		os.Remove(tmp)
		cmd := exec.CommandContext(ctx, "systemd-creds", "encrypt", "--name="+target, "-", tmp)
		cmd.Stdin = strings.NewReader(values[target])
		if b, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("sealing credential %s: %w: %s", target, err, strings.TrimSpace(string(b)))
		}
		if err := os.Chmod(tmp, 0600); err != nil {
			return nil, fmt.Errorf("sealing credential %s: %w", target, err)
		}
		if err := os.Rename(tmp, path); err != nil {
			return nil, fmt.Errorf("sealing credential %s: %w", target, err)
		}
		out[target] = path
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if t, ok := strings.CutSuffix(e.Name(), ".cred"); ok && out[t] == "" {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
	return out, nil
}

// pruneBinaries keeps the current binary and the one before it, for a
// rollback by redeploying the previous version.
func (rt *Runtime) pruneBinaries(stack, current string) {
	dir := filepath.Join(rt.NativeDir, stack)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type bin struct {
		name string
		mod  int64
	}
	var bins []bin
	for _, e := range entries {
		if !sha256HexRe.MatchString(e.Name()) || e.Name() == current {
			continue
		}
		if info, err := e.Info(); err == nil {
			bins = append(bins, bin{e.Name(), info.ModTime().UnixNano()})
		}
	}
	sort.Slice(bins, func(i, j int) bool { return bins[i].mod > bins[j].mod })
	for _, b := range bins[min(1, len(bins)):] {
		os.Remove(filepath.Join(dir, b.name))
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
	return run(ctx, "systemctl", "daemon-reload")
}

// quoteUnit quotes one argument of ExecStart=, where systemd also expands $NAME.
func quoteUnit(v string) string {
	return quoteEnvironment(strings.ReplaceAll(v, "$", "$$"))
}

// quoteEnvironment quotes one value for a systemd unit line: inside double quotes,
// with backslash and quote escaped, and % doubled so systemd expands no specifier.
// Environment= takes a $ as it is.
func quoteEnvironment(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, "%", "%%")
	return `"` + v + `"`
}

// nativeUnit renders the service. Its directives are fixed; in fills only
// values, each checked by checkNative and quoted by quoteUnit.
func nativeUnit(in NativeApply, bin, heraldBin string, creds map[string]string) string {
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
	var envSecrets []string
	for _, ref := range in.Secrets {
		if ref.Type == config.NativeSecretEnv {
			envSecrets = append(envSecrets, ref.Target)
		}
	}
	if len(envSecrets) > 0 {
		// herald exec-creds turns credentials into environment variables,
		// then replaces itself with the binary: systemd cannot do that alone.
		slices.Sort(envSecrets)
		exec = []string{heraldBin, "exec-creds"}
		for _, t := range envSecrets {
			exec = append(exec, "--env", t)
		}
		exec = append(exec, "--", bin)
	}
	exec = append(exec, in.Args...)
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
	for _, k := range slices.Sorted(maps.Keys(in.Env)) {
		line("Environment=%s", quoteEnvironment(k+"="+in.Env[k]))
	}
	for _, t := range slices.Sorted(maps.Keys(creds)) {
		line("LoadCredentialEncrypted=%s:%s", t, creds[t])
	}
	line("UMask=0077")
	memory, tasks := limitsOf(in.Limits)
	line("MemoryMax=%s", memory)
	line("MemorySwapMax=0")
	line("TasksMax=%d", tasks)
	line("")
	line("NoNewPrivileges=yes")
	line("CapabilityBoundingSet=")
	line("AmbientCapabilities=")
	line("ProtectSystem=strict")
	line("ProtectHome=yes")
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
	line("IPAddressDeny=any")
	line("IPAddressAllow=localhost")
	for _, a := range in.Allow {
		line("IPAddressAllow=%s", a)
	}
	if len(in.Interfaces) > 0 {
		ifaces := append([]string{"lo"}, in.Interfaces...)
		line("RestrictNetworkInterfaces=%s", strings.Join(ifaces, " "))
	}
	line("")
	line("[Install]")
	line("WantedBy=multi-user.target")
	return b.String()
}

func nativeUnitHeader(stack string) string {
	return "# Written by the herald helper for native stack " + stack + ". Edits are overwritten on the next deploy."
}

// IsNativeUnit reports whether the helper wrote the unit file at path for stack.
// Herald's own services and the operator's can start with herald- too.
func IsNativeUnit(path, stack string) bool {
	data, err := os.ReadFile(path)
	return err == nil && strings.HasPrefix(string(data), nativeUnitHeader(stack)+"\n")
}

// checkSecretKeys keeps a stack to its own secrets: every key is
// <stack>/<name>.
func checkSecretKeys(stack string, refs []config.SecretRef) error {
	for _, ref := range refs {
		if !strings.HasPrefix(ref.Key, stack+"/") {
			return refuse("secret %q is not stack %q's: a stack's secret keys start with %s/", ref.Key, stack, stack)
		}
	}
	return nil
}
