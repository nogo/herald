package compose

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// hostModel holds the fields of `docker compose config --format json
// --no-env-resolution` that can reach the host. Paths in it are already
// absolute: compose resolves them against the project directory.
type hostModel struct {
	Services map[string]hostService `json:"services"`
	Volumes  map[string]struct {
		DriverOpts map[string]string `json:"driver_opts"`
	} `json:"volumes"`
	Secrets map[string]hostFileSource `json:"secrets"`
	Configs map[string]hostFileSource `json:"configs"`
}

type hostService struct {
	Privileged  bool     `json:"privileged"`
	CapAdd      []string `json:"cap_add"`
	Devices     []any    `json:"devices"`
	SecurityOpt []string `json:"security_opt"`
	NetworkMode string   `json:"network_mode"`
	Pid         string   `json:"pid"`
	Ipc         string   `json:"ipc"`
	Uts         string   `json:"uts"`
	UsernsMode  string   `json:"userns_mode"`
	Cgroup      string   `json:"cgroup"`
	Volumes     []struct {
		Type   string `json:"type"`
		Source string `json:"source"`
	} `json:"volumes"`
	EnvFile []struct {
		Path string `json:"path"`
	} `json:"env_file"`
	Build *struct {
		Context            string            `json:"context"`
		Dockerfile         string            `json:"dockerfile"`
		AdditionalContexts map[string]string `json:"additional_contexts"`
	} `json:"build"`
}

type hostFileSource struct {
	File        string `json:"file"`
	Environment string `json:"environment"`
}

// CheckHostAccess refuses a compose model that reaches past its repo onto the
// host. Use it on a compose file from an app repo before `compose up`: whoever
// can push to that repo would otherwise get root on the server, because
// Herald's docker access is root. model is the output of
// `docker compose config --format json --no-env-resolution` for the app's
// compose file alone, without Herald's override; the override is generated
// from the IaC repo, which may grant host access on purpose. repoDir is the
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

	var problems []string
	add := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }
	checkPath := func(what, p string) {
		if !insideRoot(root, p) {
			add("%s %q is outside the repo", what, p)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(m.Services)) {
		svc := m.Services[name]
		at := "service " + name + ": "
		if svc.Privileged {
			add("%sprivileged", at)
		}
		if len(svc.CapAdd) > 0 {
			add(at+"cap_add %v", svc.CapAdd)
		}
		if len(svc.Devices) > 0 {
			add("%sdevices", at)
		}
		if len(svc.SecurityOpt) > 0 {
			add(at+"security_opt %v", svc.SecurityOpt)
		}
		if !allowedNetworkMode(svc.NetworkMode) {
			add(at+"network_mode %q", svc.NetworkMode)
		}
		if !allowedIpc(svc.Ipc) {
			add(at+"ipc %q", svc.Ipc)
		}
		for key, v := range map[string]string{"pid": svc.Pid, "uts": svc.Uts, "userns_mode": svc.UsernsMode, "cgroup": svc.Cgroup} {
			if v != "" {
				add(at+"%s %q", key, v)
			}
		}
		for _, v := range svc.Volumes {
			switch v.Type {
			case "bind":
				checkPath(at+"bind mount", v.Source)
			case "volume", "tmpfs", "image":
			default:
				add(at+"volume type %q", v.Type)
			}
		}
		for _, f := range svc.EnvFile {
			checkPath(at+"env_file", f.Path)
		}
		if b := svc.Build; b != nil {
			// Compose makes a local context absolute; a git URL or a
			// docker-image:// source is not a host directory.
			if filepath.IsAbs(b.Context) {
				checkPath(at+"build context", b.Context)
			}
			if filepath.IsAbs(b.Dockerfile) {
				checkPath(at+"dockerfile", b.Dockerfile)
			}
			for _, c := range b.AdditionalContexts {
				if filepath.IsAbs(c) {
					checkPath(at+"build additional_context", c)
				}
			}
		}
	}

	for _, name := range slices.Sorted(maps.Keys(m.Volumes)) {
		// A local-driver volume with a device is a bind mount in disguise.
		if dev := m.Volumes[name].DriverOpts["device"]; dev != "" {
			checkPath("volume "+name+" device", dev)
		}
	}
	for kind, sources := range map[string]map[string]hostFileSource{"secret": m.Secrets, "config": m.Configs} {
		for _, name := range slices.Sorted(maps.Keys(sources)) {
			src := sources[name]
			if src.File != "" {
				checkPath(kind+" "+name+" file", src.File)
			}
			// Herald's own process environment is not the app's to read.
			if src.Environment != "" {
				add("%s %s reads environment variable %q", kind, name, src.Environment)
			}
		}
	}

	if len(problems) == 0 {
		return nil
	}
	slices.Sort(problems)
	return errors.New("compose file reaches the host; grant host access in the stack's override in config.yml instead:\n  " +
		strings.Join(problems, "\n  "))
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
