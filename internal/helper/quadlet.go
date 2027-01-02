package helper

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/netip"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// A Quadlet stack runs under rootful Podman, so whatever its units say runs
// as root. The helper parses every unit, accepts only the keys listed below,
// checks the values that could reach the host or another stack, and renders
// the unit anew with the keys that confine it: the stack user's uid and gid,
// no capabilities, no user namespace, the stack's slice. What it installs is
// what it checked; nothing the worker wrote reaches systemd verbatim.

// quadletKeys lists the keys a stack may set, per file type and section.
// A key not listed is refused. Keys the helper sets itself (User, Group,
// UserNS, DropCapability, NoNewPrivileges, Slice, PodmanArgs) are absent.
var quadletKeys = map[string]map[string][]string{
	".container": {
		"Unit": unitKeys,
		"Container": {
			"AddHost", "Annotation", "AutoUpdate", "ContainerName", "DNS", "DNSOption", "DNSSearch",
			"Entrypoint", "Environment", "Exec", "ExposeHostPort",
			"HealthCmd", "HealthInterval", "HealthMaxLogCount", "HealthMaxLogSize", "HealthOnFailure",
			"HealthRetries", "HealthStartPeriod", "HealthStartupCmd", "HealthStartupInterval",
			"HealthStartupRetries", "HealthStartupSuccess", "HealthStartupTimeout", "HealthTimeout",
			"HostName", "Image", "Label", "LogDriver", "Mask", "Network", "NetworkAlias", "Notify",
			"PidsLimit", "PublishPort", "Pull", "ReadOnly", "ReadOnlyTmpfs", "RunInit", "Secret",
			"ShmSize", "StopSignal", "StopTimeout", "Timezone", "Tmpfs", "Volume", "WorkingDir",
		},
		"Service": {"Restart", "RestartSec", "TimeoutStartSec", "TimeoutStopSec"},
		"Install": {"WantedBy"},
	},
	".network": {
		"Unit":    unitKeys,
		"Network": {"DisableDNS", "DNS", "Driver", "Internal", "IPv6", "Label"},
	},
	".volume": {
		"Unit":   unitKeys,
		"Volume": {"Copy", "Label"},
	},
}

var unitKeys = []string{"Description", "Documentation", "After", "Before", "Wants", "Requires", "BindsTo", "PartOf", "StartLimitIntervalSec", "StartLimitBurst"}

// unitDeps are the [Unit] keys that start or stop other units; they may only
// name units of the stack itself.
var unitDeps = []string{"Wants", "Requires", "BindsTo", "PartOf"}

// mountOptions are the Volume= options a stack may use. U (chown the source),
// z/Z (relabel it) and idmap would have root change or remap host files.
var mountOptions = []string{"ro", "rw", "noexec", "nosuid", "nodev"}

const helperService = "herald-helper.service"

// networkLabel holds the hash of the unit that a network was made from. It lives
// on the network itself, so a deploy after an interrupted one still sees that the
// network is older than its unit.
const networkLabel = "herald.unit"

// quadletPrefix starts the Podman name of every network that Quadlet makes.
const quadletPrefix = "systemd-"

var logDrivers = []string{"journald", "k8s-file", "none", "passthrough"}

// unitLine is one key=value line of a Quadlet file.
type unitLine struct{ key, value string }

// unitSection is a section of a Quadlet file, in file order.
type unitSection struct {
	name  string
	lines []unitLine
}

// quadletFile is a parsed Quadlet file.
type quadletFile struct {
	name     string // file name, e.g. "ghost.container"
	ext      string
	sections []unitSection
}

func (f *quadletFile) values(section, key string) []string {
	var out []string
	for _, s := range f.sections {
		if s.name != section {
			continue
		}
		for _, l := range s.lines {
			if l.key == key {
				out = append(out, l.value)
			}
		}
	}
	return out
}

// add appends key=value to section, creating the section if missing.
func (f *quadletFile) add(section, key, value string) {
	for i := range f.sections {
		if f.sections[i].name == section {
			f.sections[i].lines = append(f.sections[i].lines, unitLine{key, value})
			return
		}
	}
	f.sections = append(f.sections, unitSection{name: section, lines: []unitLine{{key, value}}})
}

func (f *quadletFile) render() string {
	var b strings.Builder
	for i, s := range f.sections {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "[%s]\n", s.name)
		for _, l := range s.lines {
			fmt.Fprintf(&b, "%s=%s\n", l.key, l.value)
		}
	}
	return b.String()
}

// parseQuadlet parses one file and refuses every key not in quadletKeys.
// Continuation lines and systemd specifiers (%h is root's home in a system
// unit) are refused outright, so no value means more than it says.
func parseQuadlet(name, content string) (*quadletFile, error) {
	ext := filepath.Ext(name)
	allowed := quadletKeys[ext]
	if allowed == nil {
		return nil, refuse("unit %q: herald runs Quadlet stacks under rootful Podman, which takes .container, .network and .volume files only", name)
	}
	f := &quadletFile{name: name, ext: ext}
	var cur *unitSection
	for i, raw := range strings.Split(content, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		at := fmt.Sprintf("%s line %d", name, i+1)
		if strings.HasSuffix(line, `\`) {
			return nil, refuse("%s: continuation lines are not supported; put the value on one line", at)
		}
		if line[0] == '[' {
			if !strings.HasSuffix(line, "]") {
				return nil, refuse("%s: malformed section header", at)
			}
			sec := line[1 : len(line)-1]
			if allowed[sec] == nil {
				return nil, refuse("%s: section [%s] is not allowed in a %s file", at, sec, ext)
			}
			f.sections = append(f.sections, unitSection{name: sec})
			cur = &f.sections[len(f.sections)-1]
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !ok || cur == nil {
			return nil, refuse("%s: expected key=value inside a section", at)
		}
		if !slices.Contains(allowed[cur.name], key) {
			return nil, refuse("%s: %s= is not allowed in [%s]; the helper sets the keys that confine a stack, and refuses the others", at, key, cur.name)
		}
		if strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 && r != '\t' || r == 0x7f }) {
			return nil, refuse("%s: %s= holds a control character", at, key)
		}
		if hasSpecifier(value) {
			return nil, refuse("%s: %s= uses a systemd specifier (%%); write %%%% for a literal %%", at, key)
		}
		cur.lines = append(cur.lines, unitLine{key, value})
	}
	return f, nil
}

// hasSpecifier reports a % that is not part of %%.
func hasSpecifier(v string) bool {
	for i := 0; i < len(v); i++ {
		if v[i] != '%' {
			continue
		}
		if i+1 < len(v) && v[i+1] == '%' {
			i++
			continue
		}
		return true
	}
	return false
}

// ownName reports whether a unit or file name belongs to stack: its base,
// without the extension, is the stack name or starts with "<stack>-".
func ownName(stack, name string) bool {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	return base == stack || strings.HasPrefix(base, stack+"-")
}

// UsesAppImage checks the effective Image setting with the helper's parser.
func UsesAppImage(name, text string) bool {
	f, err := parseQuadlet(name, text)
	if err != nil {
		return false
	}
	images := f.values("Container", "Image")
	return len(images) == 1 && images[0] == "@IMAGE@"
}

// CheckQuadlet runs the helper's unit checks without the host: the push
// check calls it to refuse a unit before anyone reviews it.
func CheckQuadlet(stack string, units map[string]string) error {
	_, err := planQuadlet(stack, units, "0", "0")
	return err
}

// quadletPlan is a stack's checked units, ready to install.
type quadletPlan struct {
	units      map[string]string // file name -> rendered content
	hostPaths  []string          // bind-mount sources, checked on disk before install
	interfaces []string          // bridge interfaces of the stack's networks, for the egress firewall
	networks   map[string]string // .network file name -> value of its networkLabel
}

// planQuadlet checks a stack's units and renders them with uid and gid, the
// stack user's ids. It touches no file: host paths are returned for
// checkHostPath.
func planQuadlet(stack string, units map[string]string, uid, gid string) (*quadletPlan, error) {
	if err := checkUnits(stack, units); err != nil {
		return nil, err
	}
	files := make([]*quadletFile, 0, len(units))
	for _, name := range slices.Sorted(maps.Keys(units)) {
		f, err := parseQuadlet(name, units[name])
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	plan := &quadletPlan{units: map[string]string{}, networks: map[string]string{}}
	for _, f := range files {
		if err := checkDeps(stack, f); err != nil {
			return nil, err
		}
		switch f.ext {
		case ".container":
			paths, err := checkContainer(stack, f, units)
			if err != nil {
				return nil, err
			}
			plan.hostPaths = append(plan.hostPaths, paths...)
			f.add("Container", "User", uid)
			f.add("Container", "Group", gid)
			f.add("Container", "UserNS", "host")
			f.add("Container", "DropCapability", "all")
			f.add("Container", "NoNewPrivileges", "true")
			f.add("Service", "Slice", StackSlice(stack))
			// Blocks user namespaces for podman, conmon and the container,
			// whatever the host's sysctls say.
			f.add("Service", "RestrictNamespaces", "~user")
			if slices.ContainsFunc(f.values("Container", "Network"), func(n string) bool { return n != "none" }) {
				// At boot the helper restores the egress firewall. Without the
				// stack's chain the container does not start. Not Requires=: that
				// would restart every stack with the helper.
				f.add("Unit", "Wants", helperService)
				f.add("Unit", "After", helperService)
				f.add("Service", "ExecStartPre", "nft list chain inet "+egressTable+" "+egressChain(stack))
			}
		case ".network":
			if d := f.values("Network", "Driver"); len(d) > 0 && (len(d) > 1 || d[0] != "bridge") {
				return nil, refuse("%s: Driver= must be bridge", f.name)
			}
			iface := bridgeName(stack, f.name)
			f.add("Network", "PodmanArgs", "--interface-name="+iface)
			plan.interfaces = append(plan.interfaces, iface)
			sum := sha256.Sum256([]byte(f.render()))
			plan.networks[f.name] = hex.EncodeToString(sum[:])[:16]
			// In a section of its own at the end: the last label of a name wins, so
			// a Label= of the stack cannot replace this one.
			f.sections = append(f.sections, unitSection{"Network", []unitLine{{"Label", networkLabel + "=" + plan.networks[f.name]}}})
		case ".volume":
			f.add("Volume", "User", uid)
			f.add("Volume", "Group", gid)
		}
		plan.units[f.name] = f.render()
	}
	return plan, nil
}

// bridgeName is the host interface of one of stack's networks: short enough
// for the 15-character limit, stable across deploys, distinct per network.
func bridgeName(stack, file string) string {
	sum := sha256.Sum256([]byte(stack + "/" + file))
	return "hz" + hex.EncodeToString(sum[:])[:10]
}

// StackSlice is the systemd slice holding every container of stack. A '-' in
// a slice name means nesting, so the stack name's dashes are escaped: stack
// a's limits must not cover stack a-b.
func StackSlice(stack string) string {
	return "herald-" + strings.ReplaceAll(stack, "-", `\x2d`) + ".slice"
}

func checkDeps(stack string, f *quadletFile) error {
	for _, key := range unitDeps {
		for _, v := range f.values("Unit", key) {
			for _, dep := range strings.Fields(v) {
				if !ownName(stack, dep) {
					return refuse("%s: %s=%s names a unit outside stack %q", f.name, key, dep, stack)
				}
			}
		}
	}
	for _, v := range f.values("Install", "WantedBy") {
		for _, t := range strings.Fields(v) {
			if t != "default.target" && t != "multi-user.target" {
				return refuse("%s: WantedBy=%s; use default.target", f.name, t)
			}
		}
	}
	return nil
}

// checkContainer checks the values of a .container file that could reach
// the host or another stack, and returns its bind-mount sources.
func checkContainer(stack string, f *quadletFile, units map[string]string) ([]string, error) {
	// Quadlet passes the image as a bare argument of podman run: a value
	// starting with '-' would be read as a flag, such as --privileged.
	for _, img := range f.values("Container", "Image") {
		if strings.HasPrefix(img, "-") {
			return nil, refuse("%s: Image=%s is not an image reference", f.name, img)
		}
	}
	nets := f.values("Container", "Network")
	if len(nets) == 0 {
		return nil, refuse("%s: add Network=%s.network (one of the stack's own networks) or Network=none; the shared default network would join every stack", f.name, stack)
	}
	for _, n := range nets {
		if n == "none" {
			continue
		}
		if _, own := units[n]; !own || filepath.Ext(n) != ".network" {
			return nil, refuse("%s: Network=%s; use one of the stack's own .network files or none", f.name, n)
		}
	}
	for _, n := range f.values("Container", "ContainerName") {
		if n != stack && !strings.HasPrefix(n, stack+"-") {
			return nil, refuse("%s: ContainerName=%s must be %s or start with %s-; NetworkAlias= gives a free name inside the stack's network", f.name, n, stack, stack)
		}
	}
	for _, d := range f.values("Container", "LogDriver") {
		if !slices.Contains(logDrivers, d) {
			return nil, refuse("%s: LogDriver=%s; use one of %s", f.name, d, strings.Join(logDrivers, ", "))
		}
	}
	for _, s := range f.values("Container", "Secret") {
		if err := checkSecretMount(stack, s); err != nil {
			return nil, refuse("%s: %v", f.name, err)
		}
	}
	for _, p := range f.values("Container", "PublishPort") {
		if err := checkPublish(p); err != nil {
			return nil, refuse("%s: PublishPort=%s: %v", f.name, p, err)
		}
	}
	var paths []string
	for _, v := range f.values("Container", "Volume") {
		src, err := checkVolume(v, units)
		if err != nil {
			return nil, refuse("%s: Volume=%s: %v", f.name, v, err)
		}
		if src != "" {
			paths = append(paths, src)
		}
	}
	return paths, nil
}

// checkSecretMount keeps Secret= to the stack's own Podman secrets: the
// helper stores them as <stack>.<target> in root's shared store.
func checkSecretMount(stack, v string) error {
	// Quadlet splits the line into words, and each word is a secret of its own.
	if strings.ContainsAny(v, " \t\"'\\") {
		return fmt.Errorf("secret %s: one Secret= line names one secret, without spaces, quotes or backslashes", v)
	}
	name, opts, _ := strings.Cut(v, ",")
	if !strings.HasPrefix(name, stack+".") {
		return fmt.Errorf("secret %s: name it %s.<target>, the stack's own secret", name, stack)
	}
	if opts == "" {
		return nil
	}
	for _, o := range strings.Split(opts, ",") {
		k, _, _ := strings.Cut(o, "=")
		if !slices.Contains([]string{"type", "target", "uid", "gid", "mode"}, k) {
			return fmt.Errorf("secret %s: option %q is not allowed", v, k)
		}
	}
	return nil
}

// checkPublish requires an explicit host address that is loopback or
// private, and a host port of 1024 or above: a stack may not take the
// public interface, nor 22, 80 or 443.
func checkPublish(v string) error {
	var host, rest string
	if strings.HasPrefix(v, "[") {
		end := strings.Index(v, "]:")
		if end < 0 {
			return fmt.Errorf("malformed IPv6 address")
		}
		host, rest = v[1:end], v[end+2:]
	} else {
		parts := strings.SplitN(v, ":", 2)
		if len(parts) != 2 {
			return fmt.Errorf("give host address, host port and container port, e.g. 127.0.0.1:8080:80")
		}
		host, rest = parts[0], parts[1]
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" { // a zone can hold any text
		return fmt.Errorf("give host address, host port and container port, e.g. 127.0.0.1:8080:80")
	}
	if !addr.IsLoopback() && !addr.IsPrivate() {
		return fmt.Errorf("bind a loopback or private address; Caddy publishes the stack")
	}
	hostPort, container, ok := strings.Cut(rest, ":")
	if !ok || container == "" {
		return fmt.Errorf("give host address, host port and container port, e.g. 127.0.0.1:8080:80")
	}
	n, err := strconv.Atoi(hostPort)
	if err != nil || n < 1024 || n > 65535 {
		return fmt.Errorf("host port must be one number from 1024 to 65535")
	}
	return nil
}

// checkVolume returns the host path of a bind mount, or "" for a named or
// anonymous volume. Named volumes must be the stack's own .volume files:
// root's volume store is shared by every stack.
func checkVolume(v string, units map[string]string) (string, error) {
	parts := strings.Split(v, ":")
	if len(parts) == 1 {
		if !filepath.IsAbs(parts[0]) {
			return "", fmt.Errorf("an anonymous volume needs an absolute container path")
		}
		return "", nil
	}
	if len(parts) > 3 {
		return "", fmt.Errorf("use SOURCE:DEST[:OPTIONS]")
	}
	src, dst := parts[0], parts[1]
	if !filepath.IsAbs(dst) {
		return "", fmt.Errorf("the container path must be absolute")
	}
	if len(parts) == 3 {
		for _, o := range strings.Split(parts[2], ",") {
			if !slices.Contains(mountOptions, o) {
				return "", fmt.Errorf("option %q is not allowed; use %s", o, strings.Join(mountOptions, ", "))
			}
		}
	}
	switch {
	case filepath.IsAbs(src):
		if filepath.Clean(src) != src {
			return "", fmt.Errorf("write the host path in clean form")
		}
		return src, nil
	case filepath.Ext(src) == ".volume":
		if _, own := units[src]; !own {
			return "", fmt.Errorf("%s is not one of the stack's .volume files", src)
		}
		return "", nil
	default:
		return "", fmt.Errorf("use an absolute host path or one of the stack's .volume files")
	}
}
