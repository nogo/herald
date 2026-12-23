package compose

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// hostModel holds the fields of `docker compose config --format json
// --no-env-resolution` that can reach the host. Paths in it are already
// absolute: compose resolves them against the project directory. Compose also
// fills in every volume's and network's name as <project>_<key>, so a name
// that differs from that form points at another project's resource.
type hostModel struct {
	Name     string                     `json:"name"`
	Services map[string]json.RawMessage `json:"services"`
	Volumes  map[string]struct {
		Name       string            `json:"name"`
		External   bool              `json:"external"`
		DriverOpts map[string]string `json:"driver_opts"`
	} `json:"volumes"`
	Networks map[string]hostResource   `json:"networks"`
	Secrets  map[string]hostFileSource `json:"secrets"`
	Configs  map[string]hostFileSource `json:"configs"`
}

type hostService struct {
	Privileged   bool     `json:"privileged"`
	CapAdd       []string `json:"cap_add"`
	Devices      []any    `json:"devices"`
	SecurityOpt  []string `json:"security_opt"`
	NetworkMode  string   `json:"network_mode"`
	Pid          string   `json:"pid"`
	Ipc          string   `json:"ipc"`
	Uts          string   `json:"uts"`
	UsernsMode   string   `json:"userns_mode"`
	Cgroup       string   `json:"cgroup"`
	UseAPISocket bool     `json:"use_api_socket"`
	VolumesFrom  []string `json:"volumes_from"`
	PostStart    []hook   `json:"post_start"`
	PreStop      []hook   `json:"pre_stop"`
	Volumes      []struct {
		Type     string `json:"type"`
		Source   string `json:"source"`
		ReadOnly bool   `json:"read_only"`
	} `json:"volumes"`
	LabelFile []string `json:"label_file"`
	Deploy    struct {
		Resources struct {
			Reservations struct {
				Devices []any `json:"devices"`
			} `json:"reservations"`
		} `json:"resources"`
	} `json:"deploy"`
	EnvFile []struct {
		Path string `json:"path"`
	} `json:"env_file"`
	Ports []struct {
		HostIP    string `json:"host_ip"`
		Target    int    `json:"target"`
		Published string `json:"published"`
	} `json:"ports"`
	Build json.RawMessage `json:"build"`
}

// A compose key that is in neither list is refused: compose gets new keys, and
// one that nobody has looked at may reach the host. The keys that hostService and
// hostBuild name are allowed with the values that service and build accept.
var (
	modelKeys = keys("name services networks volumes secrets configs")

	serviceKeys = keys(`privileged cap_add devices security_opt network_mode pid ipc uts userns_mode cgroup
		use_api_socket volumes_from post_start pre_stop volumes label_file deploy env_file ports build
		annotations attach blkio_config cap_drop command configs container_name cpu_count cpu_percent
		cpu_period cpu_quota cpu_rt_period cpu_rt_runtime cpu_shares cpus cpuset depends_on develop dns
		dns_opt dns_search domainname entrypoint environment expose extra_hosts group_add healthcheck
		hostname image init isolation labels links logging mac_address mem_limit mem_reservation
		mem_swappiness memswap_limit networks oom_kill_disable oom_score_adj pids_limit platform profiles
		pull_policy read_only restart scale secrets shm_size stdin_open stop_grace_period stop_signal
		storage_opt sysctls tmpfs tty ulimits user working_dir`)

	buildKeys = keys(`context dockerfile additional_contexts network ssh entitlements privileged cache_from
		cache_to args dockerfile_inline extra_hosts isolation labels no_cache no_cache_filter platforms
		provenance pull sbom secrets shm_size tags target ulimits`)
)

func keys(list string) map[string]bool {
	set := map[string]bool{}
	for _, k := range strings.Fields(list) {
		set[k] = true
	}
	return set
}

type hostBuild struct {
	Context            string            `json:"context"`
	Dockerfile         string            `json:"dockerfile"`
	AdditionalContexts map[string]string `json:"additional_contexts"`
	Network            string            `json:"network"`
	SSH                []string          `json:"ssh"`
	Entitlements       []string          `json:"entitlements"`
	Privileged         bool              `json:"privileged"`
	CacheFrom          []string          `json:"cache_from"`
	CacheTo            []string          `json:"cache_to"`
}

// hook is a post_start or pre_stop lifecycle command.
type hook struct {
	Privileged bool `json:"privileged"`
}

type hostResource struct {
	Name     string `json:"name"`
	External bool   `json:"external"`
}

type hostFileSource struct {
	File        string `json:"file"`
	Environment string `json:"environment"`
}

// Checkout is an app's clone, whose compose file is not trusted.
type Checkout struct {
	Dir         string
	ComposeFile string // absolute
	// Writable lists directories in Dir that a running container can write to,
	// beside the ones the compose file itself mounts.
	Writable []string
}

// hostCheck collects the problems of one model; root is the app checkout with
// symlinks resolved, project the compose project name.
type hostCheck struct {
	dir      string // Checkout.Dir
	root     string
	project  string
	writable []string // relative to root
	used     []usedPath
	problems []string
}

// usedPath is a path that docker or compose opens when the stack starts.
type usedPath struct {
	what, path string
	rel        string // to root, links resolved
}

func newHostCheck(co Checkout) (*hostCheck, error) {
	root, err := filepath.EvalSymlinks(co.Dir)
	if err != nil {
		return nil, fmt.Errorf("resolving repo dir: %w", err)
	}
	c := &hostCheck{dir: co.Dir, root: root}
	for _, dir := range co.Writable {
		if rel, ok := relToRoot(root, dir); ok {
			c.writable = append(c.writable, rel)
		}
	}
	return c, nil
}

func (c *hostCheck) err() error {
	if len(c.problems) == 0 {
		return nil
	}
	slices.Sort(c.problems)
	return errors.New("compose file reaches the host or another stack; grant access in the stack's override in config.yml instead:\n  " +
		strings.Join(slices.Compact(c.problems), "\n  "))
}

func (c *hostCheck) add(format string, a ...any) {
	c.problems = append(c.problems, fmt.Sprintf(format, a...))
}

func (c *hostCheck) path(what, p string) {
	if _, ok := relToRoot(c.root, p); !ok {
		c.add("%s %q is outside the repo", what, p)
	}
}

// startPath checks a path that is opened each time the stack starts. By then a
// container may have replaced a part of it with a link, so it must have no link in
// it and must not be below a directory that a container can write to (see
// belowWritable).
func (c *hostCheck) startPath(what, p string) (rel string, ok bool) {
	rel, ok = relToRoot(c.root, p)
	if !ok {
		c.add("%s %q is outside the repo", what, p)
		return "", false
	}
	if plain, err := filepath.Rel(c.dir, filepath.Clean(p)); err != nil || plain != rel {
		c.add("%s %q goes through a symbolic link", what, p)
	}
	c.used = append(c.used, usedPath{what, p, rel})
	return rel, true
}

// mount checks a host directory that a container gets. .git is refused because
// it configures programs that git runs, and Herald runs git as its own user.
func (c *hostCheck) mount(what, p string, writable bool) {
	rel, ok := c.startPath(what, p)
	if !ok {
		return
	}
	if rel == "." || rel == ".git" || strings.HasPrefix(rel, ".git/") {
		c.add("%s %q contains .git; mount a directory below the repo", what, p)
		return
	}
	if writable {
		c.writable = append(c.writable, rel)
	}
}

func (c *hostCheck) belowWritable() {
	for _, u := range c.used {
		for _, w := range c.writable {
			if u.rel != w && (w == "." || strings.HasPrefix(u.rel, w+"/")) {
				c.add("%s %q is below %q, which a container can write to; if only the running version mounts that one, run herald down first", u.what, u.path, w)
			}
		}
	}
}

// allowed refuses every key of raw that is not in the list. Compose prints some
// keys that nobody set as null, and x- keys mean nothing to it.
func (c *hostCheck) allowed(at string, raw json.RawMessage, list map[string]bool) error {
	var have map[string]json.RawMessage
	if err := json.Unmarshal(raw, &have); err != nil {
		return fmt.Errorf("parsing compose config: %w", err)
	}
	for key, value := range have {
		if !list[key] && !strings.HasPrefix(key, "x-") && string(value) != "null" {
			c.add("%s%s is not allowed", at, key)
		}
	}
	return nil
}

// CheckHostAccess refuses a compose model that reaches past its repo onto the
// host or into another stack. Use it on a compose file from an app repo before
// `compose up`: whoever can push to that repo would otherwise get root on the
// server, because Herald's docker access is root. model is the output of
// `docker compose config --format json --no-env-resolution` for the app's
// compose file alone, without Herald's override; the override is generated
// from the server repo, which may grant host access on purpose. Every host path
// must resolve inside the checkout. The model does not show what compose read to
// make it: call CheckSources before.
func CheckHostAccess(model []byte, co Checkout) error {
	var m hostModel
	if err := json.Unmarshal(model, &m); err != nil {
		return fmt.Errorf("parsing compose config: %w", err)
	}
	c, err := newHostCheck(co)
	if err != nil {
		return err
	}
	c.project = m.Name
	if err := c.allowed("", model, modelKeys); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(m.Services)) {
		if err := c.service(name, m.Services); err != nil {
			return err
		}
	}
	c.resources(m)
	c.sources(co.ComposeFile)
	c.belowWritable()
	return c.err()
}

func (c *hostCheck) service(name string, services map[string]json.RawMessage) error {
	at := "service " + name + ": "
	var svc hostService
	if err := json.Unmarshal(services[name], &svc); err != nil {
		return fmt.Errorf("parsing service %s: %w", name, err)
	}
	if err := c.allowed(at, services[name], serviceKeys); err != nil {
		return err
	}
	if svc.Privileged {
		c.add("%sprivileged", at)
	}
	if len(svc.CapAdd) > 0 {
		c.add(at+"cap_add %v", svc.CapAdd)
	}
	if len(svc.Devices)+len(svc.Deploy.Resources.Reservations.Devices) > 0 {
		c.add("%sdevices", at)
	}
	for _, opt := range svc.SecurityOpt {
		if !allowedSecurityOpt(opt) {
			c.add(at+"security_opt %q", opt)
		}
	}
	if !allowedNetworkMode(svc.NetworkMode) {
		c.add(at+"network_mode %q", svc.NetworkMode)
	}
	if !allowedIpc(svc.Ipc) {
		c.add(at+"ipc %q", svc.Ipc)
	}
	for key, v := range map[string]string{"pid": svc.Pid, "uts": svc.Uts, "userns_mode": svc.UsernsMode, "cgroup": svc.Cgroup} {
		if v != "" {
			c.add(at+"%s %q", key, v)
		}
	}
	// use_api_socket mounts the Docker socket into the container: root on the host.
	if svc.UseAPISocket {
		c.add("%suse_api_socket", at)
	}
	for _, from := range svc.VolumesFrom {
		// "service[:ro]" names a sibling; "container:<id>" another project's
		// container, also when a sibling is itself named "container".
		_, sibling := services[strings.Split(from, ":")[0]]
		if strings.HasPrefix(from, "container:") || !sibling {
			c.add(at+"volumes_from %q", from)
		}
	}
	for kind, hooks := range map[string][]hook{"post_start": svc.PostStart, "pre_stop": svc.PreStop} {
		for _, h := range hooks {
			if h.Privileged {
				c.add(at+"%s hook is privileged", kind)
			}
		}
	}
	for _, v := range svc.Volumes {
		switch v.Type {
		case "bind":
			c.mount(at+"bind mount", v.Source, !v.ReadOnly)
		case "volume", "tmpfs", "image":
		default:
			c.add(at+"volume type %q", v.Type)
		}
	}
	for _, f := range svc.EnvFile {
		c.startPath(at+"env_file", f.Path)
	}
	for _, f := range svc.LabelFile {
		c.startPath(at+"label_file", f)
	}
	// A published port without a loopback address listens on every
	// interface, past Caddy and anything it enforces (basic_auth, TLS). A
	// port without a host side ("5000") is published too, on a random port.
	for _, port := range svc.Ports {
		if ip, err := netip.ParseAddr(port.HostIP); err != nil || !ip.IsLoopback() {
			c.add(at+"port %d published on all interfaces; Caddy reaches the container without it, or bind it to 127.0.0.1", port.Target)
		}
	}
	if len(svc.Build) > 0 && string(svc.Build) != "null" {
		return c.build(at, svc.Build)
	}
	return nil
}

func (c *hostCheck) build(at string, raw json.RawMessage) error {
	var b hostBuild
	if err := json.Unmarshal(raw, &b); err != nil {
		return fmt.Errorf("parsing %sbuild: %w", at, err)
	}
	if err := c.allowed(at+"build ", raw, buildKeys); err != nil {
		return err
	}
	// Compose makes a local context absolute; a git URL or a docker-image://
	// source is not a host directory.
	local := filepath.IsAbs(b.Context)
	if local {
		c.path(at+"build context", b.Context)
	}
	switch {
	case filepath.IsAbs(b.Dockerfile):
		c.path(at+"dockerfile", b.Dockerfile)
	case local && b.Dockerfile != "":
		// A relative dockerfile is read from the context; "../../x" leaves it.
		c.path(at+"dockerfile", filepath.Join(b.Context, b.Dockerfile))
	}
	for _, ctx := range b.AdditionalContexts {
		if filepath.IsAbs(ctx) {
			c.path(at+"build additional_context", ctx)
		}
	}
	if b.Network != "" && b.Network != "default" && b.Network != "none" {
		c.add(at+"build network %q", b.Network)
	}
	// ssh forwards herald's agent or a key file into the build.
	if len(b.SSH) > 0 {
		c.add(at+"build ssh %v", b.SSH)
	}
	if len(b.Entitlements) > 0 {
		c.add(at+"build entitlements %v", b.Entitlements)
	}
	if b.Privileged {
		c.add("%sbuild privileged", at)
	}
	// A cache is an image name or a list like type=local,dest=/path, which
	// reads and writes host files as the herald user.
	for _, cache := range slices.Concat(b.CacheFrom, b.CacheTo) {
		if strings.Contains(cache, "=") && !slices.ContainsFunc(strings.Split(cache, ","), func(o string) bool {
			return o == "type=registry" || o == "type=inline"
		}) {
			c.add(at+"build cache %q", cache)
		}
	}
	return nil
}

func (c *hostCheck) resources(m hostModel) {
	for _, name := range slices.Sorted(maps.Keys(m.Volumes)) {
		v := m.Volumes[name]
		c.ownName("volume", name, hostResource{Name: v.Name, External: v.External})
		// A local-driver volume with a device is a bind mount in disguise.
		if dev := v.DriverOpts["device"]; dev != "" {
			c.mount("volume "+name+" device", dev, true)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.Networks)) {
		c.ownName("network", name, m.Networks[name])
	}
	for kind, sources := range map[string]map[string]hostFileSource{"secret": m.Secrets, "config": m.Configs} {
		for _, name := range slices.Sorted(maps.Keys(sources)) {
			src := sources[name]
			if src.File != "" {
				c.mount(kind+" "+name+" file", src.File, false)
			}
			// Herald's own process environment is not the app's to read.
			if src.Environment != "" {
				c.add("%s %s reads environment variable %q", kind, name, src.Environment)
			}
		}
	}
}

// ownName refuses a volume or network that is external or named outside the
// project: either one shares another stack's data or network. An empty name
// is the project's own.
func (c *hostCheck) ownName(kind, key string, r hostResource) {
	if r.External {
		c.add("%s %s is external", kind, key)
		return
	}
	if r.Name != "" && r.Name != c.project+"_"+key {
		c.add("%s %s is named %q, outside the project", kind, key, r.Name)
	}
}

// allowedSecurityOpt admits only no-new-privileges, which narrows what the
// container may do. Every other option (apparmor, seccomp, label) can only be
// used to loosen the defaults.
func allowedSecurityOpt(opt string) bool {
	switch opt {
	case "no-new-privileges", "no-new-privileges:true", "no-new-privileges=true":
		return true
	}
	return false
}

// allowedNetworkMode keeps a service in its own network namespace or a
// sibling's. "host" and "container:<id>" reach outside the project.
func allowedNetworkMode(mode string) bool {
	return mode == "" || mode == "none" || mode == "bridge" || mode == "default" || strings.HasPrefix(mode, "service:")
}

// allowedIpc keeps a service's IPC namespace private to the project.
func allowedIpc(mode string) bool {
	return mode == "" || mode == "private" || mode == "shareable" || mode == "none" || strings.HasPrefix(mode, "service:")
}

// relToRoot returns p, with symlinks resolved, relative to root, or false if it
// is not within root. A symlink committed to the repo ("data -> /") must not carry
// a bind mount out. Docker creates a missing bind source, so only the part that
// exists is resolved; the rest is joined back on and cannot contain "..".
func relToRoot(root, p string) (string, bool) {
	if !filepath.IsAbs(p) {
		return "", false
	}
	existing, rest := filepath.Clean(p), ""
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return "", false
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(root, filepath.Join(resolved, rest))
	return rel, err == nil && filepath.IsLocal(rel)
}
