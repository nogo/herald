package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nogo/herald/internal/atomicfile"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/secrets"
)

// Runtime performs the root steps of a Quadlet deploy. Each stack runs under
// rootful Podman without a user namespace: its containers run as the stack's
// own system user, herald-<stack>, with no capabilities, so an escape lands
// in that user, not root. Rootful Podman needs no user namespaces, so it
// works on hosts that turn them off. The units are root-owned files in
// <QuadletDir>/<stack>/, which Podman's system generator reads (it searches
// subdirectories); planQuadlet checks and confines every unit first.
type Runtime struct {
	QuadletDir string         // /etc/containers/systemd/herald: one directory of units per stack
	PinFile    string         // /var/lib/herald/pinned: stacks only root may deploy
	NativeDir  string         // /usr/local/lib/herald/native: native binaries, readable by their DynamicUser
	UnitDir    string         // /etc/systemd/system: where native stacks' services go
	HeraldBin  string         // the herald binary, run by a native service as exec-creds
	EgressFile string         // /var/lib/herald/egress.json: the network bridges of each Quadlet stack
	ResolvConf string         // /etc/resolv.conf: every stack may ask its nameservers
	Store      *secrets.Store // the helper's store, for the stack's secret values
	Logger     *slog.Logger
	Settle     time.Duration // how long an app gets after its start before settled looks at it

	mu       sync.Mutex // serialises runtime operations and pin changes: users, units, slices and pins are shared state
	egressMu sync.Mutex // guards EgressFile and the nftables table made from it; a deploy takes it while it holds mu, never the other way round

	// lookupUser finds a user by name; nil means user.Lookup. Tests replace
	// it, since the users a fake useradd "creates" are not in /etc/passwd.
	lookupUser func(string) (*user.User, error)
	// pathTop and pathOwner bound the bind-mount check: the directories
	// from pathTop down to a source must belong to pathOwner. Zero values
	// mean "/" and root; tests point them at a temp dir.
	pathTop   string
	pathOwner int
}

func (rt *Runtime) lookup(name string) (*user.User, error) {
	if rt.lookupUser != nil {
		return rt.lookupUser(name)
	}
	return user.Lookup(name)
}

// Operation paths of the runtime.
const (
	OpQuadletPrepare = "/v1/quadlet/prepare"
	OpQuadletApply   = "/v1/quadlet/apply"
	OpQuadletDown    = "/v1/quadlet/down"
	OpPin            = "/v1/pin"
)

// QuadletApply installs a stack's Quadlet units and secrets and restarts it.
// Units maps a file name to its content: the helper takes contents, never a
// path to read, so nothing the worker controls can point it at another file.
// The helper checks every unit and installs its own rendering of it.
//
// Without Fresh, only containers whose unit changed restart: an app release must
// not take the stack's database down. Fresh restarts all of them, so that they
// read a new secret, and makes each network anew whose unit changed.
type QuadletApply struct {
	Stack   string            `json:"stack"`
	Units   map[string]string `json:"units"`
	Secrets config.Secrets    `json:"secrets,omitempty"`
	Fresh   bool              `json:"fresh,omitempty"`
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

// PinState is the reply to a pin. Without Installed, the helper has nothing of
// this stack, so the name may be a typing error.
type PinState struct {
	Installed bool `json:"installed"`
}

// Done is the empty reply of an operation that only succeeds or fails.
type Done struct{}

// quadletExt is the suffix of the service that each kind of Quadlet file
// generates. A stack may ship only the kinds in quadletKeys: a rootful build runs
// as root, and pods and kube files need checks of their own. The operator's own
// files can be of any kind.
var quadletExt = map[string]string{
	".container": ".service",
	".kube":      ".service",
	".network":   "-network.service",
	".volume":    "-volume.service",
	".image":     "-image.service",
	".build":     "-build.service",
	".pod":       "-pod.service",
}

// StackUser is the system user a stack's containers run as.
func StackUser(stack string) string { return "herald-" + stack }

// checkStack accepts config's stack names. The length limit keeps
// herald-<stack> within the 32 characters useradd accepts.
func checkStack(stack string) error {
	if len(stack) > 25 || !config.ValidStackName(stack) {
		return refuse("stack name %q: use 1-25 lowercase letters, digits, '-' or '_', and no name Herald reserves", stack)
	}
	return nil
}

// checkUnits validates file names and contents. Names carry the stack name
// and a known extension, without a path; contents are text. Two files must not
// generate one service, as mail.network and mail-network.container do.
func checkUnits(stack string, units map[string]string) error {
	if len(units) == 0 {
		return refuse("no units for stack %q", stack)
	}
	files := map[string]string{} // by the service they generate
	for _, name := range slices.Sorted(maps.Keys(units)) {
		ext, content := filepath.Ext(name), units[name]
		base := strings.TrimSuffix(name, ext)
		if quadletKeys[ext] == nil || filepath.Base(name) != name || (base != stack && !strings.HasPrefix(base, stack+"-")) {
			return refuse("unit %q: name it %s<ext> or %s-<name><ext>, where <ext> is .container, .network or .volume", name, stack, stack)
		}
		if strings.ContainsRune(content, 0) || len(content) > 1<<20 {
			return refuse("unit %q: not a text file under 1 MB", name)
		}
		svc := serviceOf(name)
		if other, twice := files[svc]; twice {
			return refuse("units %q and %q both generate %s; rename one of them", other, name, svc)
		}
		files[svc] = name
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
func (rt *Runtime) guard(ctx context.Context, c caller, stack string, fn func() error) error {
	if err := checkStack(stack); err != nil {
		return err
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err // the caller gave up while this call waited for the lock
	}
	if c != callerRoot {
		pinned, err := rt.pinned(stack)
		if err != nil {
			return err
		}
		if pinned {
			return refuse("stack %q is pinned: release it with sudo herald helper unpin %s", stack, stack)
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
	s.imageRoutes(mux)
	mux.HandleFunc("POST "+OpQuadletPrepare, handle(s.Logger, OpQuadletPrepare, func(ctx context.Context, c caller, in QuadletApply) (Done, error) {
		err := rt.guard(ctx, c, in.Stack, func() error { _, _, err := rt.checkApply(ctx, in); return err })
		if err != nil {
			return Done{}, err
		}
		// Outside the lock: a slow registry must not hold up the other stacks.
		return Done{}, pullImages(ctx, in)
	}))
	mux.HandleFunc("POST "+OpQuadletApply, handle(s.Logger, OpQuadletApply, func(ctx context.Context, c caller, in QuadletApply) (Done, error) {
		return Done{}, rt.guard(ctx, c, in.Stack, func() error { return rt.applyQuadlet(ctx, in) })
	}))
	mux.HandleFunc("POST "+OpQuadletDown, handle(s.Logger, OpQuadletDown, func(ctx context.Context, c caller, in StackCall) (Done, error) {
		return Done{}, rt.guard(ctx, c, in.Stack, func() error { return rt.downQuadlet(ctx, in.Stack) })
	}))
	mux.HandleFunc("POST "+OpPin, handle(s.Logger, OpPin, func(_ context.Context, c caller, in PinCall) (PinState, error) {
		if c != callerRoot {
			return PinState{}, refuse("only root may pin or unpin a stack")
		}
		if err := checkStack(in.Stack); err != nil {
			return PinState{}, err
		}
		return PinState{Installed: rt.installed(in.Stack)}, rt.setPin(in.Stack, in.Pinned)
	}))
}

// installed reports whether the helper runs a stack, as Quadlet units, a native
// service or a host-managed Podman service. Compose stacks never reach it.
func (rt *Runtime) installed(stack string) bool {
	for _, path := range []string{
		filepath.Join(rt.QuadletDir, stack),
		filepath.Join(rt.UnitDir, NativeService(stack)),
		filepath.Join(filepath.Dir(rt.PinFile), "images", stack+".env"),
	} {
		if _, err := os.Lstat(path); err == nil {
			return true
		}
	}
	return false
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

// checkApply runs every check of a Quadlet deploy and returns the plan and the
// stack's user. It creates that user when it is missing, which no running app
// notices: the operator needs it to hand over the data a bind mount names.
func (rt *Runtime) checkApply(ctx context.Context, in QuadletApply) (*quadletPlan, *user.User, error) {
	// A first pass with placeholder ids checks the units before a user exists.
	if _, err := planQuadlet(in.Stack, in.Units, "0", "0"); err != nil {
		return nil, nil, err
	}
	if err := checkSecrets(in.Stack, in.Secrets); err != nil {
		return nil, nil, err
	}
	if err := rt.checkCollisions(ctx, in.Stack, in.Units); err != nil {
		return nil, nil, err
	}
	u, err := rt.ensureUser(ctx, in.Stack)
	if err != nil {
		return nil, nil, err
	}
	plan, err := planQuadlet(in.Stack, in.Units, u.Uid, u.Gid)
	if err != nil {
		return nil, nil, err
	}
	for _, p := range plan.hostPaths {
		if err := checkHostPath(p, rt.pathTop, rt.pathOwner); err != nil {
			return nil, nil, err
		}
	}
	return plan, u, nil
}

// pullImages brings every image of a stack's checked units to root's Podman
// store, so that a wrong tag shows while the old version still runs. An image
// that is here already is not asked for again, unless its unit says so.
func pullImages(ctx context.Context, in QuadletApply) error {
	for _, name := range slices.Sorted(maps.Keys(in.Units)) {
		f, err := parseQuadlet(name, in.Units[name])
		if err != nil {
			return err
		}
		policy := f.values("Container", "Pull")
		always := slices.Contains(policy, "always") || slices.Contains(policy, "newer")
		for _, image := range f.values("Container", "Image") {
			if !always && exec.CommandContext(ctx, "podman", "image", "exists", image).Run() == nil {
				continue
			}
			if slices.Contains(policy, "never") {
				return fmt.Errorf("%s: image %s is not on this server, and Pull=never", name, image)
			}
			if err := run(ctx, "podman", "pull", "--quiet", image); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
	}
	return nil
}

// applyQuadlet runs every step of a Quadlet deploy that needs root. Checks
// come first; the installed units change only after the user, its firewall,
// limits and secrets are in place. Callers hold rt.mu (see guard).
func (rt *Runtime) applyQuadlet(ctx context.Context, in QuadletApply) error {
	// Again, whatever PrepareQuadlet said: the caller is not trusted to have asked.
	plan, u, err := rt.checkApply(ctx, in)
	if err != nil {
		return err
	}
	// The firewall and the limits are in place before any container of the
	// stack starts. The limits cap the stack's slice: every container and
	// conmon of the stack together. Without MemorySwapMax=0 the stack would
	// spill past MemoryMax into all of the host's swap.
	// The old bridges stay in the rule as well: until the start below succeeds,
	// the old containers may run on.
	if err := rt.setEgress(ctx, in.Stack, plan.interfaces, true); err != nil {
		return err
	}
	if err := run(ctx, "systemctl", "set-property", StackSlice(in.Stack), "MemoryMax="+memoryLimit, "MemorySwapMax=0", "TasksMax="+strconv.Itoa(tasksLimit)); err != nil {
		return err
	}
	if err := rt.deliverSecrets(ctx, in.Stack, in.Secrets); err != nil {
		return err
	}
	dir := filepath.Join(rt.QuadletDir, in.Stack)
	old, err := installedServices(dir)
	if err != nil {
		return err
	}
	var stale []string
	if in.Fresh { // only then every container restarts, and a network in use cannot go
		if stale, err = staleNetworks(ctx, plan.networks); err != nil {
			return err
		}
	}
	unused := installedImages(dir)
	services := mainServices(plan.units)
	var gone []string
	for _, svc := range old {
		if !slices.Contains(services, svc) {
			gone = append(gone, svc)
		}
	}
	// Publish restart markers with the units. After an interrupted reload,
	// systemd can still report the old process as healthy.
	restart := slices.DeleteFunc(services, func(svc string) bool {
		if _, err := os.Stat(filepath.Join(dir, svc+".pending")); !errors.Is(err, os.ErrNotExist) {
			return false
		}
		file := strings.TrimSuffix(svc, ".service") + ".container"
		installed, err := os.ReadFile(filepath.Join(dir, file))
		return !in.Fresh && err == nil && string(installed) == plan.units[file] && keepsRunning(ctx, svc)
	})
	if len(gone) > 0 {
		if err := run(ctx, "systemctl", append([]string{"stop"}, gone...)...); err != nil {
			return err
		}
	}
	for _, svc := range restart {
		plan.units[svc+".pending"] = ""
	}
	if err := replaceDir(dir, plan.units); err != nil {
		return err
	}
	if err := run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err := removeNetworks(ctx, restart, stale); err != nil {
		return err
	}
	if err := rt.start(ctx, restart...); err != nil {
		return err
	}
	for _, svc := range restart {
		if err := os.Remove(filepath.Join(dir, svc+".pending")); err != nil {
			return fmt.Errorf("recording the start of %s: %w", svc, err)
		}
	}
	if len(restart) > 0 {
		if err := atomicfile.SyncDir(dir); err != nil {
			return err
		}
	}
	// No container is on an old bridge any more. Best effort: a rule for a bridge
	// that nobody uses blocks nothing, and the next deploy tries again.
	if err := rt.setEgress(ctx, in.Stack, plan.interfaces, false); err != nil {
		rt.Logger.Warn("old bridges stay in the egress firewall", "stack", in.Stack, "error", err)
	}
	// Each app release has its own image tag, so the disk would fill with
	// releases. Best effort: Podman keeps an image that a container uses.
	for _, image := range unused {
		if !slices.Contains(installedImages(dir), image) {
			_ = run(ctx, "podman", "image", "rm", image)
		}
	}
	rt.Logger.Info("quadlet stack applied", "stack", in.Stack, "user", u.Username, "units", len(plan.units), "secrets", len(in.Secrets))
	return nil
}

func (rt *Runtime) downQuadlet(ctx context.Context, stack string) error {
	dir := filepath.Join(rt.QuadletDir, stack)
	services, err := installedServices(dir)
	if err != nil || len(services) == 0 {
		return err
	}
	if err := run(ctx, "systemctl", append([]string{"stop"}, services...)...); err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("removing units: %w", err)
	}
	if err := atomicfile.SyncDir(rt.QuadletDir); err != nil {
		return err
	}
	return run(ctx, "systemctl", "daemon-reload")
}

// checkCollisions refuses units whose service another stack, the operator's
// own Quadlet files or a system unit already define. Every Quadlet file under
// /etc/containers/systemd generates one shared namespace of system services,
// and a generated unit would override one from /usr/lib.
func (rt *Runtime) checkCollisions(ctx context.Context, stack string, units map[string]string) error {
	root := filepath.Dir(rt.QuadletDir)
	own := filepath.Join(rt.QuadletDir, stack)
	files := map[string]string{} // by the service they generate
	for name := range units {
		files[serviceOf(name)] = name
	}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() && (path == own || path == filepath.Join(root, "users")) {
			return filepath.SkipDir
		}
		if d.IsDir() || quadletExt[filepath.Ext(path)] == "" {
			return nil
		}
		svc := serviceOf(d.Name())
		if name, taken := files[svc]; taken {
			return refuse("unit %q: it would generate %s, which %s already does; rename one of them", name, svc, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(units)) {
		svc := serviceOf(name)
		out, err := exec.CommandContext(ctx, "systemctl", "show", "-p", "FragmentPath", "--value", svc).Output()
		if err != nil {
			continue // no manager to ask: nothing is loaded to collide with
		}
		if frag := strings.TrimSpace(string(out)); frag != "" && !strings.HasPrefix(frag, "/run/systemd/generator") {
			return refuse("unit %q: it would generate %s, which %s already defines; rename the stack's file", name, svc, frag)
		}
	}
	return nil
}

// checkHostPath accepts a bind-mount source only if the stack cannot swap
// it for a symlink and the stack user could reach it anyway: no symlink on
// the way, and every directory above it, up to top, owned by owner, not
// group- or world-writable, and searchable by others. Root mounts the path,
// so without this a unit could reach into a root-only directory.
func checkHostPath(path, top string, owner int) error {
	if top == "" {
		top = "/"
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return refuse("Volume source %s: %v; create it and give it to the stack user", path, err)
	}
	if real != path {
		return refuse("Volume source %s is or passes a symlink (to %s); name the real path", path, real)
	}
	if !strings.HasPrefix(path, top) {
		return refuse("Volume source %s is outside %s", path, top)
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		fi, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("checking %s: %w", dir, err)
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != owner || fi.Mode().Perm()&0o022 != 0 {
			return refuse("Volume source %s: %s must belong to root and not be group- or world-writable, so no stack can swap the path", path, dir)
		}
		if fi.Mode().Perm()&0o001 == 0 {
			return refuse("Volume source %s: %s is not searchable by other users, so the stack user could not reach the path", path, dir)
		}
		if dir == top || dir == filepath.Dir(dir) {
			return nil
		}
	}
}

// ensureUser creates the stack's system user on first deploy. It owns no
// home and no subordinate ids: rootful Podman runs the containers with the
// user's own uid and gid.
func (rt *Runtime) ensureUser(ctx context.Context, stack string) (*user.User, error) {
	name := StackUser(stack)
	if u, err := rt.lookup(name); err == nil {
		return u, nil
	}
	if err := run(ctx, "useradd", "--system", "--no-create-home", "--home-dir", "/nonexistent", "--shell", "/usr/sbin/nologin", "--user-group", name); err != nil {
		return nil, err
	}
	u, err := rt.lookup(name)
	if err != nil {
		return nil, fmt.Errorf("looking up %s after creating it: %w", name, err)
	}
	rt.Logger.Info("stack user created", "stack", stack, "user", name, "uid", u.Uid)
	return u, nil
}

// Every Quadlet and native stack gets the same cap, so that one app cannot take
// the whole server.
const (
	memoryLimit = "2G"
	tasksLimit  = 1024
)

// deliverSecrets stores each secret as the Podman secret <stack>.<name> in
// root's store, and creates the missing values that Herald may create. Values
// travel on stdin. planQuadlet keeps each stack's Secret= to its own prefix.
func (rt *Runtime) deliverSecrets(ctx context.Context, stack string, wanted config.Secrets) error {
	values, err := rt.Store.Values(ctx, stack, wanted)
	if err != nil {
		return err
	}
	for _, secret := range slices.Sorted(maps.Keys(values)) {
		name := stack + "." + secret
		cmd := exec.CommandContext(ctx, "podman", "secret", "create", "--replace", name, "-")
		cmd.Stdin = strings.NewReader(values[secret])
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("storing podman secret %s: %w: %s", name, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// staleNetworks lists the .network files whose network exists, but was made from
// another version of the unit. Quadlet creates a network only when it is missing,
// so on its own a changed unit never takes effect.
func staleNetworks(ctx context.Context, want map[string]string) ([]string, error) {
	if len(want) == 0 {
		return nil, nil
	}
	out, err := exec.CommandContext(ctx, "podman", "network", "ls", "--format", "json").Output()
	if err != nil {
		return nil, fmt.Errorf("listing podman networks, sudo podman network ls shows why: %w", err)
	}
	var networks []struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	}
	if err := json.Unmarshal(out, &networks); err != nil {
		return nil, fmt.Errorf("decoding podman networks: %w", err)
	}
	var stale []string
	for _, n := range networks {
		base, quadlet := strings.CutPrefix(n.Name, quadletPrefix)
		file := base + ".network"
		if hash, own := want[file]; quadlet && own && n.Labels[networkLabel] != hash {
			stale = append(stale, file)
		}
	}
	return stale, nil
}

// removeNetworks stops a stack's services and removes the networks of the given
// .network files. Podman removes only a network without containers, and the next
// start creates it anew. Volumes have no such step: a new one would be empty.
func removeNetworks(ctx context.Context, services, files []string) error {
	if len(files) == 0 {
		return nil
	}
	stop := append([]string{"stop"}, services...)
	for _, file := range files {
		stop = append(stop, serviceOf(file)) // while it is active, the start creates nothing
	}
	if err := run(ctx, "systemctl", stop...); err != nil {
		return err
	}
	for _, file := range files {
		if err := run(ctx, "podman", "network", "rm", quadletPrefix+strings.TrimSuffix(file, ".network")); err != nil {
			return err
		}
	}
	return nil
}

func serviceOf(file string) string {
	ext := filepath.Ext(file)
	return strings.TrimSuffix(file, ext) + quadletExt[ext]
}

// mainServices are the services herald starts and stops: the containers.
// Networks and volumes start as their dependencies.
func mainServices(units map[string]string) []string {
	var out []string
	for name := range units {
		if filepath.Ext(name) == ".container" {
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

// installedImages lists the images that the units installed in dir name.
func installedImages(dir string) []string {
	var out []string
	files, _ := filepath.Glob(filepath.Join(dir, "*.container"))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		for line := range strings.Lines(string(data)) {
			if image, ok := strings.CutPrefix(line, "Image="); ok {
				out = append(out, strings.TrimSpace(image))
			}
		}
	}
	return out
}

// replaceDir stages outside the generator's recursive systemd/ search.
// Exchange keeps the live name occupied even if the helper dies mid-update.
func replaceDir(dir string, files map[string]string) error {
	parent := filepath.Dir(dir)
	if err := atomicfile.MkdirAll(parent, 0755); err != nil {
		return fmt.Errorf("creating %s: %w", parent, err)
	}
	staging := filepath.Dir(filepath.Dir(parent))
	tmp, err := os.MkdirTemp(staging, ".herald-units-")
	if err != nil {
		return fmt.Errorf("staging units: %w", err)
	}
	defer os.RemoveAll(tmp)
	if err := os.Chmod(tmp, 0755); err != nil {
		return fmt.Errorf("staging units: %w", err)
	}
	for name, content := range files {
		if err := atomicfile.Write(filepath.Join(tmp, name), []byte(content), 0644); err != nil {
			return fmt.Errorf("writing %s: %w", name, err)
		}
	}
	if err := atomicfile.SyncDir(tmp); err != nil {
		return err
	}
	if err := atomicfile.SyncDir(staging); err != nil {
		return err
	}
	err = exchange(tmp, dir)
	if errors.Is(err, os.ErrNotExist) {
		err = os.Rename(tmp, dir)
	}
	if err != nil {
		return fmt.Errorf("installing units: %w", err)
	}
	return errors.Join(atomicfile.SyncDir(parent), atomicfile.SyncDir(staging))
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if err := atomicfile.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	return atomicfile.Write(path, data, perm)
}

// cmdTimeout bounds one external command; an image pull on restart may be slow.
const cmdTimeout = 10 * time.Minute

func run(ctx context.Context, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	// Let Podman clean up. A child that keeps the output open must not hold the
	// runtime lock either.
	c.Cancel = func() error { return c.Process.Signal(syscall.SIGTERM) }
	c.WaitDelay = 5 * time.Second
	out, err := c.CombinedOutput()
	if err != nil {
		err = fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
		if text := strings.TrimSpace(string(out)); text != "" {
			err = fmt.Errorf("%w: %s", err, text)
		}
		return err
	}
	return nil
}

// SettleTime is long enough for an app that cannot start to crash, and for
// systemd to schedule or perform its restart.
const SettleTime = 5 * time.Second

// OutputHint starts the last part of an error about a stack that does not run.
// The command that shows the app's output follows it. The worker never gets
// that output, because it may hold secrets.
const OutputHint = "the app's output is on the server: "

// start restarts the services and looks again once they had time to crash.
// systemctl reports success as soon as the process exists, also for a binary
// of the wrong architecture and for an app that exits on a missing setting.
func (rt *Runtime) start(ctx context.Context, services ...string) error {
	if len(services) == 0 {
		return nil
	}
	if err := restartServices(ctx, services...); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(rt.Settle):
	}
	for _, svc := range services {
		if !steady(ctx, svc) {
			return fmt.Errorf("%s stopped after its start; "+OutputHint+"sudo journalctl -u %s", svc, svc)
		}
	}
	return nil
}

// steady reports whether a service runs and systemd never had to restart it.
func steady(ctx context.Context, service string) bool {
	out, err := exec.CommandContext(ctx, "systemctl", "show", "-p", "ActiveState,NRestarts", service).Output()
	state := strings.Fields(string(out))
	return err == nil && slices.Contains(state, "ActiveState=active") && slices.Contains(state, "NRestarts=0")
}

// recovered is how long a service runs after a crash before the crash is over.
const recovered = time.Minute

// keepsRunning reports whether an app release may leave a service alone. systemd
// counts restarts until the next manual start, so a database that crashed once,
// weeks ago, still has a count. A service that came back just now may be in a
// crash loop: it restarts with the release, and start then looks at it.
func keepsRunning(ctx context.Context, service string) bool {
	if steady(ctx, service) {
		return true
	}
	const since = "ActiveEnterTimestamp=@"
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--timestamp=unix", "-p", "ActiveState,ActiveEnterTimestamp", service).Output()
	state := strings.Fields(string(out))
	i := slices.IndexFunc(state, func(s string) bool { return strings.HasPrefix(s, since) })
	if err != nil || i < 0 || !slices.Contains(state, "ActiveState=active") {
		return false
	}
	start, err := strconv.ParseInt(strings.TrimPrefix(state[i], since), 10, 64)
	return err == nil && time.Since(time.Unix(start, 0)) >= recovered
}

// restartServices restarts a stack's services. systemctl only says that one
// failed, so the error adds what Podman said, or where the app's output is.
func restartServices(ctx context.Context, services ...string) error {
	// A broken version that kept restarting has used up systemd's start limit,
	// and the version that fixes it would be refused. Fails on a unit that never
	// ran, which has no limit to reset.
	_ = run(ctx, "systemctl", append([]string{"reset-failed"}, services...)...)
	since := time.Now()
	err := run(ctx, "systemctl", append([]string{"restart"}, services...)...)
	if err == nil {
		return nil
	}
	if cause := podmanErrors(ctx, since, services); cause != "" {
		return fmt.Errorf("%w\n%s", err, cause)
	}
	return fmt.Errorf("%w\n"+OutputHint+"sudo journalctl -u %s", err, strings.Join(services, " -u "))
}

// podmanErrors returns the last error Podman itself logged for each service since
// then: a missing image, a port in use. It leaves out every other line, because
// the worker gets this text and an app's own output may hold the stack's
// secrets. Best-effort: without a journal the error just stays short.
func podmanErrors(ctx context.Context, since time.Time, services []string) string {
	_ = run(ctx, "journalctl", "--sync") // or the last lines may be missing
	var causes []string
	for _, s := range services {
		out, err := exec.CommandContext(ctx, "journalctl", "--no-pager", "--output=cat",
			fmt.Sprintf("--since=@%.3f", float64(since.UnixMilli())/1000), "_COMM=podman", "_SYSTEMD_UNIT="+s).Output()
		if err != nil {
			continue
		}
		// A service systemd keeps restarting repeats itself; the last error counts.
		if i := strings.LastIndex("\n"+string(out), "\nError:"); i >= 0 {
			line, _, _ := strings.Cut(string(out)[i:], "\n")
			causes = append(causes, strings.TrimSpace(line))
		}
	}
	return strings.Join(causes, "\n")
}
