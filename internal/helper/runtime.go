package helper

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/secrets"
)

// Runtime performs the root steps of a Quadlet deploy. Each stack runs as its
// own system user, herald-<stack>, in that user's systemd manager. Its units
// are root-owned files in <QuadletUsersDir>/<uid>/, which Podman's Quadlet
// generator loads for that user (Podman 4.6 or later): the helper never
// writes into a directory a stack user controls.
type Runtime struct {
	QuadletUsersDir string         // /etc/containers/systemd/users
	StackHomeDir    string         // /var/lib/herald-stacks: home of each stack user; outside the root-only helper dir, which a stack user cannot enter
	SubUIDFile      string         // /etc/subuid
	SubGIDFile      string         // /etc/subgid
	PinFile         string         // /var/lib/herald/pinned: stacks only root may deploy
	NativeDir       string         // /usr/local/lib/herald/native: native binaries, readable by their DynamicUser
	CredDir         string         // /var/lib/herald/creds: sealed credentials of native stacks, root only
	UnitDir         string         // /etc/systemd/system: where native stacks' services go
	HeraldBin       string         // the herald binary, run by a native service as exec-creds
	EgressFile      string         // /var/lib/herald/egress.json: each Quadlet stack user's egress exceptions
	ResolvConf      string         // /etc/resolv.conf: its nameservers stay reachable for every stack
	Store           *secrets.Store // the helper's store, for the stack's secret values
	Logger          *slog.Logger

	mu sync.Mutex // serialises runtime operations and pin changes: users, ID ranges, units and pins are shared state

	// lookupUser finds a user by name; nil means user.Lookup. Tests replace
	// it, since the users a fake useradd "creates" are not in /etc/passwd.
	lookupUser func(string) (*user.User, error)
}

func (rt *Runtime) lookup(name string) (*user.User, error) {
	if rt.lookupUser != nil {
		return rt.lookupUser(name)
	}
	return user.Lookup(name)
}

// Operation paths of the runtime.
const (
	OpQuadletApply = "/v1/quadlet/apply"
	OpQuadletDown  = "/v1/quadlet/down"
	OpQuadletState = "/v1/quadlet/state"
	OpPin          = "/v1/pin"
)

// QuadletApply installs a stack's Quadlet units and secrets and restarts it.
// Units maps a file name to its content: the helper takes contents, never a
// path to read, so nothing the daemon controls can point it at another file.
type QuadletApply struct {
	Stack   string             `json:"stack"`
	Units   map[string]string  `json:"units"`
	Secrets []config.SecretRef `json:"secrets,omitempty"`
	// AllowPrivate lists the private addresses the stack's containers may
	// reach; every other private, CGNAT and link-local address is blocked.
	AllowPrivate []string `json:"allow_private,omitempty"`
	// Limits caps the stack user's slice; nil takes the defaults.
	Limits *config.Limits `json:"limits,omitempty"`
}

// StackCall names a stack.
type StackCall struct {
	Stack string `json:"stack"`
}

// PinCall pins or unpins a stack.
type PinCall struct {
	Stack  string `json:"stack"`
	Pinned bool   `json:"pinned"`
}

// StackState lists a stack's main services and their systemd ActiveState.
type StackState struct {
	Services map[string]string `json:"services"`
}

// Done is the empty reply of an operation that only succeeds or fails.
type Done struct{}

// quadletExt lists the Quadlet files a stack may ship and the suffix of the
// service each generates. .kube is left out: its YAML file would have to be
// installed beside it, and the helper installs unit files only.
var quadletExt = map[string]string{
	".container": ".service",
	".pod":       "-pod.service",
	".network":   "-network.service",
	".volume":    "-volume.service",
	".build":     "-build.service",
	".image":     "-image.service",
}

// StackUser is the system user a stack's containers run as.
func StackUser(stack string) string { return "herald-" + stack }

// stackNameRe matches config's stack names; the length limit keeps
// herald-<stack> within the 32 characters useradd accepts.
var stackNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,24}$`)

func checkStack(stack string) error {
	if !stackNameRe.MatchString(stack) {
		return refuse("stack name %q: use 1-25 lowercase letters, digits, '-' or '_'", stack)
	}
	// herald-helper.service, herald.service and herald-caddy are herald's
	// own units: a stack by those names would replace them.
	if stack == "helper" || stack == "caddy" || stack == "herald" || strings.HasPrefix(stack, "herald-") {
		return refuse("stack name %q is reserved for herald's own units", stack)
	}
	return nil
}

// checkUnits validates file names and contents. Names carry the stack name
// and a known extension, without a path; contents are text.
func checkUnits(stack string, units map[string]string) error {
	if len(units) == 0 {
		return refuse("no units for stack %q", stack)
	}
	for name, content := range units {
		ext := filepath.Ext(name)
		base := strings.TrimSuffix(name, ext)
		if quadletExt[ext] == "" || filepath.Base(name) != name || (base != stack && !strings.HasPrefix(base, stack+"-")) {
			return refuse("unit %q: name it %s<ext> or %s-<name><ext> with one of the Quadlet extensions", name, stack, stack)
		}
		if strings.ContainsRune(content, 0) || len(content) > 1<<20 {
			return refuse("unit %q: not a text file under 1 MB", name)
		}
	}
	return nil
}

// checkSecretRefs keeps a stack to its own secrets: every key is
// <stack>/<name>, so a deploy can never hand one stack another's values.
func checkSecretRefs(stack string, refs []config.SecretRef) error {
	if err := checkSecretKeys(stack, refs); err != nil {
		return err
	}
	for _, ref := range refs {
		if ref.Target == "" || strings.ContainsAny(ref.Target, "=/,\x00\n") {
			return refuse("secret %q: target %q is not a valid Podman secret name", ref.Key, ref.Target)
		}
	}
	return nil
}

// pinned reports whether only root may deploy stack.
func (rt *Runtime) pinned(stack string) (bool, error) {
	data, err := os.ReadFile(rt.PinFile)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading pins: %w", err)
	}
	return slices.Contains(strings.Fields(string(data)), stack), nil
}

// guard runs fn for a deploy or stop of stack, holding the runtime lock. The
// pin is checked under the same lock, so a request queued behind root's pin
// cannot slip through after it.
func (rt *Runtime) guard(c caller, stack string, fn func() error) error {
	if err := checkStack(stack); err != nil {
		return err
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if c != callerRoot {
		pinned, err := rt.pinned(stack)
		if err != nil {
			return err
		}
		if pinned {
			return refuse("stack %q is pinned: deploy it as root (sudo herald deploy %s)", stack, stack)
		}
	}
	return fn()
}

func (s *Server) runtimeRoutes(mux *http.ServeMux) {
	rt := s.Runtime
	if rt == nil {
		return
	}
	s.nativeRoutes(mux)
	mux.HandleFunc("POST "+OpQuadletApply, handle(s.Logger, OpQuadletApply, func(c caller, in QuadletApply) (Done, error) {
		return Done{}, rt.guard(c, in.Stack, func() error { return rt.applyQuadlet(context.Background(), in) })
	}))
	mux.HandleFunc("POST "+OpQuadletDown, handle(s.Logger, OpQuadletDown, func(c caller, in StackCall) (Done, error) {
		return Done{}, rt.guard(c, in.Stack, func() error { return rt.downQuadlet(context.Background(), in.Stack) })
	}))
	mux.HandleFunc("POST "+OpQuadletState, handle(s.Logger, OpQuadletState, func(c caller, in StackCall) (StackState, error) {
		if err := checkStack(in.Stack); err != nil {
			return StackState{}, err
		}
		return rt.quadletState(context.Background(), in.Stack)
	}))
	mux.HandleFunc("POST "+OpPin, handle(s.Logger, OpPin, func(c caller, in PinCall) (Done, error) {
		if c != callerRoot {
			return Done{}, refuse("only root may pin or unpin a stack")
		}
		if err := checkStack(in.Stack); err != nil {
			return Done{}, err
		}
		return Done{}, rt.setPin(in.Stack, in.Pinned)
	}))
}

func (rt *Runtime) setPin(stack string, pinned bool) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var stacks []string
	if data, err := os.ReadFile(rt.PinFile); err == nil {
		stacks = strings.Fields(string(data))
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading pins: %w", err)
	}
	stacks = slices.DeleteFunc(stacks, func(s string) bool { return s == stack })
	if pinned {
		stacks = append(stacks, stack)
	}
	slices.Sort(stacks)
	return writeFileAtomic(rt.PinFile, []byte(strings.Join(stacks, "\n")+"\n"), 0644)
}

// applyQuadlet runs every step of a Quadlet deploy that needs root. Checks
// come first; the installed units change only after the user and its
// secrets are in place. Callers hold rt.mu (see guard).
func (rt *Runtime) applyQuadlet(ctx context.Context, in QuadletApply) error {
	if err := checkUnits(in.Stack, in.Units); err != nil {
		return err
	}
	if err := checkSecretRefs(in.Stack, in.Secrets); err != nil {
		return err
	}
	if err := checkAllowPrivate(in.AllowPrivate); err != nil {
		return err
	}
	if err := config.ValidateLimits(in.Limits); err != nil {
		return refuse("%v", err)
	}

	u, err := rt.ensureUser(ctx, in.Stack)
	if err != nil {
		return err
	}
	// The firewall and the limits are in place before any container of the
	// stack starts. The limits cap the user's whole slice: every container,
	// pasta and conmon of the stack together. Without MemorySwapMax=0 the
	// stack would spill past MemoryMax into all of the host's swap.
	if err := rt.setEgress(ctx, in.Stack, u.Uid, in.AllowPrivate); err != nil {
		return err
	}
	memory, tasks := limitsOf(in.Limits)
	if err := run(ctx, "systemctl", "set-property", "user-"+u.Uid+".slice", "MemoryMax="+memory, "MemorySwapMax=0", "TasksMax="+strconv.Itoa(tasks)); err != nil {
		return err
	}
	if err := rt.deliverSecrets(ctx, in.Stack, u, in.Secrets); err != nil {
		return err
	}
	dir := filepath.Join(rt.QuadletUsersDir, u.Uid)
	old, err := installedServices(dir)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	for _, svc := range mainServices(in.Units) {
		keep[svc] = true
	}
	var gone []string
	for _, svc := range old {
		if !keep[svc] {
			gone = append(gone, svc)
		}
	}
	if len(gone) > 0 {
		if err := userSystemctl(ctx, u, append([]string{"stop"}, gone...)...); err != nil {
			return err
		}
	}
	if err := replaceDir(dir, in.Units); err != nil {
		return err
	}
	if err := userSystemctl(ctx, u, "daemon-reload"); err != nil {
		return err
	}
	var rebuild []string
	for name := range in.Units {
		if ext := filepath.Ext(name); ext == ".build" || ext == ".image" {
			rebuild = append(rebuild, serviceOf(name))
		}
	}
	slices.Sort(rebuild)
	if len(rebuild) > 0 {
		if err := userSystemctl(ctx, u, append([]string{"restart"}, rebuild...)...); err != nil {
			return err
		}
	}
	if err := userSystemctl(ctx, u, append([]string{"restart"}, mainServices(in.Units)...)...); err != nil {
		return err
	}
	rt.Logger.Info("quadlet stack applied", "stack", in.Stack, "user", u.Username, "units", len(in.Units), "secrets", len(in.Secrets))
	return nil
}

func (rt *Runtime) downQuadlet(ctx context.Context, stack string) error {
	u, err := rt.lookup(StackUser(stack))
	if err != nil {
		return nil // never deployed: nothing runs
	}
	dir := filepath.Join(rt.QuadletUsersDir, u.Uid)
	services, err := installedServices(dir)
	if err != nil || len(services) == 0 {
		return err
	}
	if err := userSystemctl(ctx, u, append([]string{"stop"}, services...)...); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("removing units: %w", err)
	}
	return userSystemctl(ctx, u, "daemon-reload")
}

func (rt *Runtime) quadletState(ctx context.Context, stack string) (StackState, error) {
	state := StackState{Services: map[string]string{}}
	u, err := rt.lookup(StackUser(stack))
	if err != nil {
		return state, nil
	}
	services, err := installedServices(filepath.Join(rt.QuadletUsersDir, u.Uid))
	if err != nil || len(services) == 0 {
		return state, err
	}
	args := append([]string{"--user", "-M", u.Username + "@", "show", "-p", "ActiveState", "--value"}, services...)
	out, err := exec.CommandContext(ctx, "systemctl", args...).Output()
	if err != nil {
		// An unreachable manager runs nothing; report every service inactive.
		for _, s := range services {
			state.Services[s] = "inactive"
		}
		return state, nil
	}
	lines := strings.Fields(string(out))
	for i, s := range services {
		v := "unknown"
		if i < len(lines) {
			v = lines[i]
		}
		state.Services[s] = v
	}
	return state, nil
}

// ensureUser creates the stack's system user on first deploy: a home for
// Podman's storage, subordinate ID ranges for rootless containers, linger so
// its manager runs at boot. It then starts that manager, which the next
// steps talk to.
func (rt *Runtime) ensureUser(ctx context.Context, stack string) (*user.User, error) {
	name := StackUser(stack)
	u, err := rt.lookup(name)
	if err != nil {
		home := filepath.Join(rt.StackHomeDir, stack)
		if err := os.MkdirAll(rt.StackHomeDir, 0755); err != nil {
			return nil, fmt.Errorf("creating %s: %w", rt.StackHomeDir, err)
		}
		if err := run(ctx, "useradd", "--system", "--create-home", "--home-dir", home, "--shell", "/usr/sbin/nologin", "--user-group", name); err != nil {
			return nil, err
		}
		if u, err = rt.lookup(name); err != nil {
			return nil, fmt.Errorf("looking up %s after creating it: %w", name, err)
		}
		rt.Logger.Info("stack user created", "stack", stack, "user", name, "uid", u.Uid)
	}
	if err := rt.ensureSubIDs(ctx, name); err != nil {
		return nil, err
	}
	if err := run(ctx, "loginctl", "enable-linger", name); err != nil {
		return nil, err
	}
	if err := run(ctx, "systemctl", "start", "user@"+u.Uid+".service"); err != nil {
		return nil, err
	}
	return u, nil
}

// limitsOf fills unset limits with the defaults.
func limitsOf(l *config.Limits) (memory string, tasks int) {
	memory, tasks = config.DefaultMemoryLimit, config.DefaultTasksLimit
	if l != nil && l.Memory != "" {
		memory = l.Memory
	}
	if l != nil && l.Tasks != 0 {
		tasks = l.Tasks
	}
	return memory, tasks
}

// subIDRange is the size of each stack user's subordinate ID range: one full
// 16-bit range, what rootless images expect.
const subIDRange = 65536

// ensureSubIDs gives name the next free subordinate uid and gid range after
// every range already listed, unless it has one.
func (rt *Runtime) ensureSubIDs(ctx context.Context, name string) error {
	for _, f := range []struct{ path, flag string }{{rt.SubUIDFile, "--add-subuids"}, {rt.SubGIDFile, "--add-subgids"}} {
		has, next, err := scanSubIDs(f.path, name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		if err := run(ctx, "usermod", f.flag, fmt.Sprintf("%d-%d", next, next+subIDRange-1), name); err != nil {
			return err
		}
	}
	return nil
}

// scanSubIDs reports whether path lists a range for name, and the first id
// after every listed range (100000 at least).
func scanSubIDs(path, name string) (has bool, next int, err error) {
	next = 100000
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, next, nil
	}
	if err != nil {
		return false, 0, fmt.Errorf("reading %s: %w", path, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.Split(strings.TrimSpace(sc.Text()), ":")
		if len(parts) != 3 {
			continue
		}
		if parts[0] == name {
			has = true
		}
		start, err1 := strconv.Atoi(parts[1])
		count, err2 := strconv.Atoi(parts[2])
		if err1 == nil && err2 == nil && start+count > next {
			next = start + count
		}
	}
	return has, next, sc.Err()
}

// deliverSecrets stores each secret as the Podman secret <stack>.<target> in
// the stack user's own store, generating missing values that may be
// generated. Values travel on stdin.
func (rt *Runtime) deliverSecrets(ctx context.Context, stack string, u *user.User, refs []config.SecretRef) error {
	if len(refs) == 0 {
		return nil
	}
	typed := make([]config.SecretRef, len(refs))
	for i, r := range refs {
		r.Type = "docker-secret" // one map keyed by target is all Podman needs
		typed[i] = r
	}
	_, values, err := rt.Store.Resolve(typed)
	if err != nil {
		return fmt.Errorf("resolving secrets: %w", err)
	}
	for _, target := range slices.Sorted(maps.Keys(values)) {
		name := stack + "." + target
		cmd := exec.CommandContext(ctx, "systemd-run", "--machine="+u.Username+"@.host", "--user", "--wait", "--pipe", "--quiet",
			"podman", "secret", "create", "--replace", name, "-")
		cmd.Stdin = strings.NewReader(values[target])
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("storing podman secret %s for %s: %w: %s", name, u.Username, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

func serviceOf(file string) string {
	ext := filepath.Ext(file)
	return strings.TrimSuffix(file, ext) + quadletExt[ext]
}

// mainServices are the services herald starts and stops: containers and pods.
func mainServices(units map[string]string) []string {
	var out []string
	for name := range units {
		if ext := filepath.Ext(name); ext == ".container" || ext == ".pod" {
			out = append(out, serviceOf(name))
		}
	}
	slices.Sort(out)
	return out
}

// installedServices lists the main services of the units installed in dir.
func installedServices(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", dir, err)
	}
	units := map[string]string{}
	for _, e := range entries {
		if !e.IsDir() {
			units[e.Name()] = ""
		}
	}
	return mainServices(units), nil
}

// replaceDir swaps dir for a new root-owned directory holding exactly files.
// The new set is written beside it and renamed into place, so the generator
// never sees half of it.
func replaceDir(dir string, files map[string]string) error {
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return fmt.Errorf("creating %s: %w", parent, err)
	}
	tmp, err := os.MkdirTemp(parent, ".new-")
	if err != nil {
		return fmt.Errorf("staging units: %w", err)
	}
	defer os.RemoveAll(tmp)
	if err := os.Chmod(tmp, 0755); err != nil {
		return fmt.Errorf("staging units: %w", err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(tmp, name), []byte(content), 0644); err != nil {
			return fmt.Errorf("writing %s: %w", name, err)
		}
	}
	old := dir + ".old"
	if err := os.RemoveAll(old); err != nil {
		return fmt.Errorf("clearing %s: %w", old, err)
	}
	if err := os.Rename(dir, old); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("moving old units aside: %w", err)
	}
	if err := os.Rename(tmp, dir); err != nil {
		return fmt.Errorf("installing units: %w", err)
	}
	return os.RemoveAll(old)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, perm); err != nil {
		return fmt.Errorf("writing %s: %w", tmp, err)
	}
	return os.Rename(tmp, path)
}

// userSystemctl runs systemctl against the stack user's manager.
func userSystemctl(ctx context.Context, u *user.User, args ...string) error {
	return run(ctx, "systemctl", append([]string{"--user", "-M", u.Username + "@"}, args...)...)
}

// cmdTimeout bounds one external command; an image pull on restart may be slow.
const cmdTimeout = 10 * time.Minute

func run(ctx context.Context, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}
