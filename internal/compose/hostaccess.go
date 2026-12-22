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
	Name     string                 `json:"name"`
	Services map[string]hostService `json:"services"`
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
		Type   string `json:"type"`
		Source string `json:"source"`
	} `json:"volumes"`
	EnvFile []struct {
		Path string `json:"path"`
	} `json:"env_file"`
	Ports []struct {
		HostIP    string `json:"host_ip"`
		Target    int    `json:"target"`
		Published string `json:"published"`
	} `json:"ports"`
	Build *hostBuild `json:"build"`
}

type hostBuild struct {
	Context            string            `json:"context"`
	Dockerfile         string            `json:"dockerfile"`
	AdditionalContexts map[string]string `json:"additional_contexts"`
	Network            string            `json:"network"`
	SSH                []string          `json:"ssh"`
	Entitlements       []string          `json:"entitlements"`
	Privileged         bool              `json:"privileged"`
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

// hostCheck collects the problems of one model; root is the app checkout with
// symlinks resolved, project the compose project name.
type hostCheck struct {
	root     string
	project  string
	problems []string
}

func (c *hostCheck) add(format string, a ...any) {
	c.problems = append(c.problems, fmt.Sprintf(format, a...))
}

func (c *hostCheck) path(what, p string) {
	if !insideRoot(c.root, p) {
		c.add("%s %q is outside the repo", what, p)
	}
}

// CheckHostAccess refuses a compose model that reaches past its repo onto the
// host or into another stack. Use it on a compose file from an app repo before
// `compose up`: whoever can push to that repo would otherwise get root on the
// server, because Herald's docker access is root. model is the output of
// `docker compose config --format json --no-env-resolution` for the app's
// compose file alone, without Herald's override; the override is generated
// from the server repo, which may grant host access on purpose. repoDir is the
// app's checkout; every host path must resolve inside it.
func CheckHostAccess(model []byte, repoDir string) error {
	var m hostModel
	if err := json.Unmarshal(model, &m); err != nil {
		return fmt.Errorf("parsing compose config: %w", err)
	}
	root, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		return fmt.Errorf("resolving repo dir: %w", err)
	}

	c := &hostCheck{root: root, project: m.Name}
	for _, name := range slices.Sorted(maps.Keys(m.Services)) {
		c.service(name, m.Services[name], m.Services)
	}
	c.resources(m)

	if len(c.problems) == 0 {
		return nil
	}
	slices.Sort(c.problems)
	return errors.New("compose file reaches the host or another stack; grant access in the stack's override in config.yml instead:\n  " +
		strings.Join(c.problems, "\n  "))
}

func (c *hostCheck) service(name string, svc hostService, services map[string]hostService) {
	at := "service " + name + ": "
	if svc.Privileged {
		c.add("%sprivileged", at)
	}
	if len(svc.CapAdd) > 0 {
		c.add(at+"cap_add %v", svc.CapAdd)
	}
	if len(svc.Devices) > 0 {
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
			c.path(at+"bind mount", v.Source)
		case "volume", "tmpfs", "image":
		default:
			c.add(at+"volume type %q", v.Type)
		}
	}
	for _, f := range svc.EnvFile {
		c.path(at+"env_file", f.Path)
	}
	// A published port without a loopback address listens on every
	// interface, past Caddy and anything it enforces (basic_auth, TLS). A
	// port without a host side ("5000") is published too, on a random port.
	for _, port := range svc.Ports {
		if ip, err := netip.ParseAddr(port.HostIP); err != nil || !ip.IsLoopback() {
			c.add(at+"port %d published on all interfaces; Caddy reaches the container without it, or bind it to 127.0.0.1", port.Target)
		}
	}
	if svc.Build != nil {
		c.build(at, *svc.Build)
	}
}

func (c *hostCheck) build(at string, b hostBuild) {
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
}

func (c *hostCheck) resources(m hostModel) {
	for _, name := range slices.Sorted(maps.Keys(m.Volumes)) {
		v := m.Volumes[name]
		c.ownName("volume", name, hostResource{Name: v.Name, External: v.External})
		// A local-driver volume with a device is a bind mount in disguise.
		if dev := v.DriverOpts["device"]; dev != "" {
			c.path("volume "+name+" device", dev)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.Networks)) {
		c.ownName("network", name, m.Networks[name])
	}
	for kind, sources := range map[string]map[string]hostFileSource{"secret": m.Secrets, "config": m.Configs} {
		for _, name := range slices.Sorted(maps.Keys(sources)) {
			src := sources[name]
			if src.File != "" {
				c.path(kind+" "+name+" file", src.File)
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

// insideRoot reports whether p, with symlinks resolved, lies within root. A
// symlink committed to the repo ("data -> /") must not carry a bind mount out.
// Docker creates a missing bind source, so only the part that exists is
// resolved; the rest is joined back on and cannot contain "..".
func insideRoot(root, p string) bool {
	if !filepath.IsAbs(p) {
		return false
	}
	existing, rest := filepath.Clean(p), ""
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return false
		}
		rest = filepath.Join(filepath.Base(existing), rest)
		existing = parent
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, filepath.Join(resolved, rest))
	return err == nil && filepath.IsLocal(rel)
}
