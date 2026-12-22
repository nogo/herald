package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nogo/herald/internal/compose"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Server Server           `yaml:"server"           json:"server"`
	Stacks map[string]Stack `yaml:"stacks,omitempty" json:"stacks,omitempty"`
	Routes map[string]Route `yaml:"routes,omitempty" json:"routes,omitempty"`

	// InvalidStacks and InvalidRoutes hold what is wrong with each entry that
	// cannot be used as written. Such a stack or route is still in Stacks or
	// Routes when it runs already, with the entry it runs with: an entry with a
	// mistake must not look like a removed one and lose its domain.
	InvalidStacks map[string]error `yaml:"-" json:"-"`
	InvalidRoutes map[string]error `yaml:"-" json:"-"`
}

type Server struct {
	TLS          *TLSConfig `yaml:"tls,omitempty" json:"tls,omitempty"`
	Name         string     `yaml:"name"           json:"name"`
	DeployDomain string     `yaml:"deploy_domain"  json:"deploy_domain"`
	ServicesDir  string     `yaml:"services_dir"   json:"services_dir"`
	GithubToken  string     `yaml:"github_token"   json:"github_token,omitempty"`
	// AcmeEmail is required, not derived. Caddy keys its ACME account by contact
	// email, so a derived value silently registers a new account whenever the
	// value it was derived from changes — which invalidates CAA accounturi pins
	// and orphans the previous account.
	AcmeEmail string `yaml:"acme_email"     json:"acme_email"`
	// AcmeCA overrides the ACME directory URL. Empty uses Caddy's default issuer
	// chain (Let's Encrypt, then ZeroSSL). Set it to pin a single CA, or to the
	// staging directory when bringing up a server without spending rate limit.
	AcmeCA string `yaml:"acme_ca,omitempty" json:"acme_ca,omitzero"`
	Port   int    `yaml:"port,omitempty" json:"port,omitzero"`
	// Bind is the listen address. Empty means all interfaces (":port"). Set to
	// "127.0.0.1" to bind loopback-only when Caddy runs on the same host.
	Bind string `yaml:"bind,omitempty" json:"bind,omitzero"`
	// Proxy picks how Caddy runs: ProxyDocker (the default, also when empty)
	// as caddy-docker-proxy, or ProxyQuadlet as a rootless Quadlet unit with
	// a Caddyfile herald writes. It is a server setting, not derived from the
	// stacks: switching starts Caddy with an empty certificate store, so it
	// must never happen as a side effect of adding or removing a stack.
	Proxy string `yaml:"proxy,omitempty" json:"proxy,omitzero"`
}

// Proxy runtimes for server.proxy.
const (
	ProxyDocker  = "docker"
	ProxyQuadlet = "quadlet"
)

// ProxyIsQuadlet reports whether Caddy runs as a Quadlet unit.
func (s Server) ProxyIsQuadlet() bool { return s.Proxy == ProxyQuadlet }

// RequireDeployDomain reports a missing deploy_domain when a GitHub token is
// set: GitHub webhooks need a public Herald site. Call it again after filling
// the token from somewhere other than the config file.
func (s Server) RequireDeployDomain() error {
	if s.DeployDomain == "" && s.GithubToken != "" {
		return errors.New("server.deploy_domain is required when server.github_token is set")
	}
	return nil
}

// GitHubRepos lists the GitHub repos this server depends on, sorted and
// deduplicated: every repo: stack, plus serverRepo when the server repo itself is
// on GitHub (pass "" otherwise). Empty means Herald runs without GitHub.
func (c *Config) GitHubRepos(serverRepo string) []string {
	set := map[string]struct{}{}
	for _, stack := range c.Stacks {
		if stack.Repo != "" {
			set[stack.Repo] = struct{}{}
		}
	}
	if serverRepo != "" {
		set[serverRepo] = struct{}{}
	}
	return slices.Sorted(maps.Keys(set))
}

// Route sends a domain through the server's Caddy to a service on another
// machine of the network. It deploys nothing.
type Route struct {
	Domain   string `yaml:"domain"   json:"domain"`
	Upstream string `yaml:"upstream" json:"upstream"` // <ip>:<port>
}

type TLSConfig struct {
	DNS      string `yaml:"dns" json:"dns"`
	Wildcard string `yaml:"wildcard,omitempty" json:"wildcard,omitzero"`
	// Resolvers are the DNS servers Caddy asks while it waits for the challenge
	// record. Set them when the server's own resolver answers the zone locally
	// (split-horizon DNS): it would never show the record Hetzner published.
	Resolvers []string `yaml:"resolvers,omitempty" json:"resolvers,omitempty"`
	// PropagationDelay is how long Caddy waits after publishing the challenge
	// record before asking the CA to check it, as a Go duration such as "30s".
	// Set it when the CA queries secondary nameservers that lag behind.
	PropagationDelay string `yaml:"propagation_delay,omitempty" json:"propagation_delay,omitzero"`
}

type Stack struct {
	// Source (mutually exclusive)
	Repo string `yaml:"repo,omitempty" json:"repo,omitzero"`
	Path string `yaml:"path,omitempty" json:"path,omitzero"`

	// Runtime picks what runs the stack: RuntimeCompose (the default, also
	// when empty), RuntimeQuadlet or RuntimeNative. A server repo may mix them.
	Runtime string `yaml:"runtime,omitempty" json:"runtime,omitzero"`

	// Native describes a runtime: native stack: a released binary run as a
	// sandboxed systemd service. It is the stack's source.
	Native *NativeConfig `yaml:"native,omitempty" json:"native,omitzero"`

	// AllowPrivate lists the private addresses (LAN, VPN, link-local) a
	// Quadlet stack's containers may reach; the helper's firewall blocks the
	// rest of those ranges for the stack's user.
	AllowPrivate []string `yaml:"allow_private,omitempty" json:"allow_private,omitzero"`

	// Limits caps a Quadlet or native stack's memory and tasks, so one stack
	// cannot starve the server. Unset fields take the helper's defaults.
	Limits *Limits `yaml:"limits,omitempty" json:"limits,omitzero"`

	// Git tracking (repo: stacks only)
	Branch     string `yaml:"branch,omitempty"      json:"branch,omitzero"`
	Tag        string `yaml:"tag,omitempty"          json:"tag,omitzero"`
	TagPattern string `yaml:"tag_pattern,omitempty"  json:"tag_pattern,omitzero"`

	// Routing
	Domain  string `yaml:"domain"            json:"domain"`
	Service string `yaml:"service,omitempty" json:"service,omitzero"`
	Port    string `yaml:"port,omitempty"    json:"port,omitzero"`

	// Upstream routes the domain to a fixed host:port instead of a container
	// on the caddy network, for services with network_mode: host.
	Upstream string `yaml:"upstream,omitempty" json:"upstream,omitzero"`

	// Compose
	Compose  string `yaml:"compose,omitempty"  json:"compose,omitzero"`
	Override string `yaml:"override,omitempty" json:"override,omitzero"`

	// Environment
	EnvFile    string `yaml:"env_file,omitempty" json:"env_file,omitzero"`
	ConfigFile string `yaml:"config,omitempty"   json:"config,omitzero"`

	// Secrets
	Secrets []SecretRef `yaml:"secrets,omitempty" json:"secrets,omitzero"`

	// Preview catches the key of the preview environments Herald 5 had, so a
	// leftover is named in a warning instead of being ignored in silence.
	Preview any `yaml:"preview,omitempty" json:"-"`

	// AutoDeploy deploys the stack when a push to the server repo changes it: its
	// config.yml entry, or a path stack's directory. It does not gate the
	// webhook deploys of a repo stack that tracks a branch.
	AutoDeploy bool `yaml:"auto_deploy,omitempty" json:"auto_deploy,omitzero"`

	UpdateScript string `yaml:"update,omitempty" json:"update,omitzero"` // path stacks only

	// Public status page opt-in. A stack appears on the public availability page
	// by name only when Availability.Public is true; everything else stays private.
	Availability *AvailabilityConfig `yaml:"availability,omitempty" json:"availability,omitzero"`
}

// NeedsDocker reports whether this server needs Docker: for a compose stack,
// or for caddy-docker-proxy when something needs Caddy and server.proxy is
// not quadlet.
func (c *Config) NeedsDocker() bool {
	return c.HasComposeStacks() || (c.NeedsProxy() && !c.Server.ProxyIsQuadlet())
}

// HasComposeStacks reports whether any stack runs as a compose project.
func (c *Config) HasComposeStacks() bool {
	for _, stack := range c.Stacks {
		if stack.IsCompose() {
			return true
		}
	}
	return false
}

// NeedsProxy reports whether anything is served through Caddy: the webhook
// site, a route, a wildcard certificate, or a stack with a domain. A server
// that only runs stacks without domains (a mail server that terminates its
// own TLS) runs no Caddy at all.
func (c *Config) NeedsProxy() bool {
	if c.Server.DeployDomain != "" || len(c.Routes) > 0 || (c.Server.TLS != nil && c.Server.TLS.Wildcard != "") {
		return true
	}
	for _, stack := range c.Stacks {
		if stack.Domain != "" {
			return true
		}
	}
	return false
}

// Runtimes a stack can name in `runtime:`.
const (
	RuntimeCompose = "compose"
	RuntimeQuadlet = "quadlet"
	RuntimeNative  = "native"
)

// Ref returns the git ref a repo stack deploys by default: its pinned tag as
// refs/tags/<tag>, or the branch it tracks.
func (s Stack) Ref() string {
	if s.Tag != "" {
		return "refs/tags/" + s.Tag
	}
	return s.Branch
}

// IsQuadlet reports whether the stack runs as Podman Quadlet units
// under its own user instead of a compose project.
func (s Stack) IsQuadlet() bool { return s.Runtime == RuntimeQuadlet }

// IsNative reports whether the stack runs a released binary as a sandboxed
// systemd service.
func (s Stack) IsNative() bool { return s.Runtime == RuntimeNative }

// IsCompose reports whether the stack runs as a Docker Compose project.
func (s Stack) IsCompose() bool { return s.Runtime == "" || s.Runtime == RuntimeCompose }

// RoutesToUpstream reports whether Caddy reaches the stack at its fixed
// upstream rather than through Docker labels: Quadlet and native stacks.
func (s Stack) RoutesToUpstream() bool { return s.IsQuadlet() || s.IsNative() }

// NativeConfig is a native stack's binary and sandbox. Herald downloads URL,
// checks it against SHA256 and runs Binary from it as a DynamicUser service
// that reaches only localhost and the addresses in Allow.
type NativeConfig struct {
	// URL of the release file, https only. "{arch}" becomes amd64 or arm64.
	URL string `yaml:"url" json:"url"`
	// SHA256 of the downloaded file, hex. Pin a release by its checksum.
	SHA256 string `yaml:"sha256" json:"sha256"`
	// Binary is the path of the executable inside a .tar.gz release; empty
	// when the file itself is the executable.
	Binary string `yaml:"binary,omitempty" json:"binary,omitzero"`
	// Args are the command-line arguments, after the binary.
	Args []string `yaml:"args,omitempty" json:"args,omitzero"`
	// Env sets plain environment variables. Secrets go in secrets:.
	Env map[string]string `yaml:"env,omitempty" json:"env,omitzero"`
	// Allow lists the IP addresses or CIDR ranges the service may talk to
	// besides localhost. Everything else is blocked, both ways.
	Allow []string `yaml:"allow,omitempty" json:"allow,omitzero"`
	// Interfaces, when set, limits the service to these network interfaces
	// (lo is always added).
	Interfaces []string `yaml:"interfaces,omitempty" json:"interfaces,omitzero"`
}

// Hash is a stable fingerprint of everything config.yml declares about a stack.
// A deploy records it so a later pass can tell that the stack's config changed
// without its source changing — a `domain:` edit being the case that matters,
// since it leaves a stale caddy label on a container nobody redeployed and the
// new domain never gets a certificate.
func (s Stack) Hash() string {
	// Field order is the struct's and map keys are sorted, so this is stable.
	data, err := json.Marshal(s)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// AvailabilityConfig controls a stack's presence on the public status page.
type AvailabilityConfig struct {
	Public bool `yaml:"public" json:"public"`
}

type SecretRef struct {
	Key      string `yaml:"key"                json:"key"`
	Type     string `yaml:"type"               json:"type"`
	Target   string `yaml:"target"             json:"target"`
	Generate string `yaml:"generate,omitempty" json:"generate,omitzero"`
	Length   int    `yaml:"length,omitempty"   json:"length,omitzero"`
}

// DefaultPort is where herald serve listens when server.port is unset, and
// where the CLI commands that talk to the daemon look for it.
const DefaultPort = 9483

var envVarRe = regexp.MustCompile(`\$\{([^}]+)\}`)

// Running tells Load what runs on this server already. Either function may be
// nil, and returns false for a stack or route that does not run.
type Running struct {
	Stack func(servicesDir, name string) (Stack, bool)
	Route func(name string) (Route, bool)
}

// Load reads config.yml without knowing what runs on the server. See LoadRunning.
func Load(path string) (*Config, error) { return LoadRunning(path, Running{}) }

// LoadRunning reads the YAML config file at path, applies defaults, expands env
// vars and validates the result.
//
// It returns an error only for what concerns the whole server: a file that is
// not YAML, or a wrong server section. A wrong entry goes to InvalidStacks or
// InvalidRoutes, and the rest of the file stays usable.
func LoadRunning(path string, running Running) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config %s: %w", path, err)
	}

	// The entries are decoded one by one, so that a wrong type in one of them
	// stays that entry's problem.
	var raw struct {
		Server Server               `yaml:"server"`
		Stacks map[string]yaml.Node `yaml:"stacks"`
		Routes map[string]yaml.Node `yaml:"routes"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	cfg := &Config{
		Server: raw.Server,
		Stacks: map[string]Stack{}, Routes: map[string]Route{},
		InvalidStacks: map[string]error{}, InvalidRoutes: map[string]error{},
	}

	// Expand ${VAR} in github_token only.
	original := cfg.Server.GithubToken
	cfg.Server.GithubToken = envVarRe.ReplaceAllStringFunc(cfg.Server.GithubToken, func(match string) string {
		varName := match[2 : len(match)-1]
		return os.Getenv(varName)
	})
	if cfg.Server.GithubToken == "" && strings.Contains(original, "${") {
		slog.Warn("github_token contains env var reference but expanded to empty string")
	}

	// Default port.
	if cfg.Server.Port == 0 {
		cfg.Server.Port = DefaultPort
	}

	for _, name := range slices.Sorted(maps.Keys(raw.Stacks)) {
		node := raw.Stacks[name]
		var stack Stack
		err := node.Decode(&stack)
		if err != nil {
			err = fmt.Errorf("stack %q: %w", name, err)
		} else {
			stack = stack.withDefaults(name)
			// Kept even when invalid, for the check of server.proxy below.
			cfg.Stacks[name] = stack
			err = validateStack(name, stack)
		}
		if err != nil {
			cfg.InvalidStacks[name] = err
		}
	}
	if err := validateServer(cfg); err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(raw.Routes)) {
		node := raw.Routes[name]
		var route Route
		err := node.Decode(&route)
		if err != nil {
			err = fmt.Errorf("route %q: %w", name, err)
		} else {
			cfg.Routes[name] = route
			err = validateRoute(name, route)
		}
		if err != nil {
			cfg.InvalidRoutes[name] = err
		}
	}

	for name, err := range cfg.InvalidStacks {
		cfg.keepRunningStack(name, err, running)
	}
	for name, err := range cfg.InvalidRoutes {
		cfg.keepRunningRoute(name, err, running)
	}
	cfg.settleDomains(running)
	return cfg, nil
}

// withDefaults fills in what a repo stack may leave out.
func (s Stack) withDefaults(name string) Stack {
	if s.Preview != nil {
		slog.Warn("herald no longer has preview environments; delete the preview: key", "stack", name)
	}
	if s.Repo != "" {
		if s.Branch == "" && s.Tag == "" {
			s.Branch = "main"
		}
		if s.Compose == "" {
			s.Compose = "compose.yml"
		}
	}
	return s
}

// keepRunningStack marks a stack's entry as invalid and puts the entry it runs
// with in its place, or nothing when it does not run.
func (c *Config) keepRunningStack(name string, err error, running Running) {
	c.InvalidStacks[name] = err
	delete(c.Stacks, name)
	// An invalid name never became a directory, and must not be read as one.
	if running.Stack == nil || !ValidStackName(name) {
		return
	}
	if entry, ok := running.Stack(c.Server.ServicesDir, name); ok {
		c.Stacks[name] = entry
	}
}

// keepRunningRoute is keepRunningStack for a route.
func (c *Config) keepRunningRoute(name string, err error, running Running) {
	c.InvalidRoutes[name] = err
	delete(c.Routes, name)
	if running.Route == nil {
		return
	}
	if route, ok := running.Route(name); ok {
		c.Routes[name] = route
	}
}

// settleDomains gives every domain to one stack or route. The one that serves
// it already keeps it; when none does, all of them are invalid, because Herald
// cannot know which was meant. Falling back to a running entry can claim a
// domain again, so it repeats until nothing changes.
func (c *Config) settleDomains(running Running) {
	type claim struct {
		name    string
		route   bool
		serving bool
	}
	for {
		claims := map[string][]claim{}
		for name, s := range c.Stacks {
			if s.Domain == "" {
				continue
			}
			var now Stack
			if running.Stack != nil {
				now, _ = running.Stack(c.Server.ServicesDir, name)
			}
			claims[s.Domain] = append(claims[s.Domain], claim{name, false, now.Domain == s.Domain})
		}
		for name, r := range c.Routes {
			var now Route
			if running.Route != nil {
				now, _ = running.Route(name)
			}
			claims[r.Domain] = append(claims[r.Domain], claim{name, true, now.Domain == r.Domain})
		}

		changed := false
		for domain, all := range claims {
			if len(all) < 2 {
				continue
			}
			label := func(cl claim) string {
				if cl.route {
					return fmt.Sprintf("route %q", cl.name)
				}
				return fmt.Sprintf("stack %q", cl.name)
			}
			slices.SortFunc(all, func(a, b claim) int { return strings.Compare(label(a), label(b)) })
			keeper := -1
			for i, cl := range all {
				if cl.serving {
					keeper = i
					break
				}
			}
			for i, cl := range all {
				if i == keeper {
					continue
				}
				other := all[0]
				if keeper >= 0 {
					other = all[keeper]
				} else if i == 0 {
					other = all[1]
				}
				err := fmt.Errorf("%s: domain %q already used by %s", label(cl), domain, label(other))
				if cl.route {
					// A second claim of the running entry itself would loop.
					if cl.serving {
						delete(c.Routes, cl.name)
						c.InvalidRoutes[cl.name] = err
					} else {
						c.keepRunningRoute(cl.name, err, running)
					}
				} else if cl.serving {
					delete(c.Stacks, cl.name)
					c.InvalidStacks[cl.name] = err
				} else {
					c.keepRunningStack(cl.name, err, running)
				}
			}
			changed = true
		}
		if !changed {
			return
		}
	}
}

func validateSecretRefGenerate(kind, name string, i int, sec SecretRef) error {
	if sec.Generate != "" {
		switch sec.Generate {
		case "base64", "alphanumeric", "hex":
		default:
			return fmt.Errorf("%s %q: secrets[%d]: generate must be \"base64\", \"alphanumeric\", or \"hex\", got %q", kind, name, i, sec.Generate)
		}
	}
	if sec.Length != 0 {
		if sec.Generate == "" {
			return fmt.Errorf("%s %q: secrets[%d]: length requires generate to be set", kind, name, i)
		}
		if sec.Length < 16 || sec.Length > 512 {
			return fmt.Errorf("%s %q: secrets[%d]: length must be between 16 and 512, got %d", kind, name, i, sec.Length)
		}
	}
	return nil
}

var stackNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// ValidStackName reports whether name is safe as a directory and a compose
// project name.
func ValidStackName(name string) bool {
	return stackNameRe.MatchString(name) && reservedStackName(name) == ""
}

// validateRelativePath rejects absolute paths and any ".." traversal segment,
// confining a path to the server repo. Used for stack config and path sources.
func validateRelativePath(stackName, field, p string) error {
	if filepath.IsAbs(p) {
		return fmt.Errorf("stack %q: %s must be a relative path within the server repo, got %q", stackName, field, p)
	}
	for _, part := range strings.Split(filepath.ToSlash(p), "/") {
		if part == ".." {
			return fmt.Errorf("stack %q: %s must be a relative path within the server repo, got %q", stackName, field, p)
		}
	}
	return nil
}

// validateQuadletStack checks what only a Quadlet stack must hold: a path
// source, a fixed upstream for any domain, no compose-only keys, and secrets
// whose targets become Podman secret names.
func validateQuadletStack(name string, stack Stack) error {
	if stack.Repo != "" {
		return fmt.Errorf("stack %q: runtime quadlet supports path stacks only", name)
	}
	if stack.Domain != "" && stack.Upstream == "" {
		return fmt.Errorf("stack %q: a quadlet stack with domain needs upstream (host:<port> or <ip>:<port>)", name)
	}
	if stack.Domain == "" && stack.Upstream != "" {
		return fmt.Errorf("stack %q: upstream needs domain", name)
	}
	composeOnly := []struct {
		key string
		set bool
	}{
		{"service", stack.Service != ""},
		{"port", stack.Port != ""},
		{"compose", stack.Compose != ""},
		{"override", stack.Override != ""},
		{"env_file", stack.EnvFile != ""},
		{"config", stack.ConfigFile != ""},
		{"update", stack.UpdateScript != ""},
	}
	for _, k := range composeOnly {
		if k.set {
			return fmt.Errorf("stack %q: %s is not valid for runtime quadlet", name, k.key)
		}
	}
	for _, a := range stack.AllowPrivate {
		if _, err := netip.ParsePrefix(a); err != nil {
			if _, err := netip.ParseAddr(a); err != nil {
				return fmt.Errorf("stack %q: allow_private %q is not an IP address or CIDR range", name, a)
			}
		}
	}
	// The stack runs as its own user, herald-<name>; useradd caps names at 32.
	if len(name) > 25 {
		return fmt.Errorf("stack %q: a quadlet stack's name has at most 25 characters (its user is herald-<name>)", name)
	}
	for i, sec := range stack.Secrets {
		if sec.Type != "" {
			return fmt.Errorf("stack %q: secrets[%d]: type is not used by runtime quadlet; the .container file's Secret= line picks env or mount", name, i)
		}
		// The helper hands a stack only its own secrets.
		if !strings.HasPrefix(sec.Key, name+"/") {
			return fmt.Errorf("stack %q: secrets[%d]: key %q must start with %s/; a quadlet stack gets only its own secrets", name, i, sec.Key, name)
		}
		if sec.Target == "" {
			return fmt.Errorf("stack %q: secrets[%d]: target is required; it names the Podman secret %s.<target>", name, i, name)
		}
		if strings.ContainsAny(sec.Target, "=/,\x00") {
			return fmt.Errorf("stack %q: secrets[%d]: target %q must not contain '=', '/', ',' or NUL", name, i, sec.Target)
		}
	}
	return nil
}

// reservedStackName says why a stack name would collide with something
// herald runs itself, or "" when the name is free. A stack's compose project
// is herald-<name> and its Quadlet units are <name> or <name>-*, next to
// Caddy's herald-caddy units.
func reservedStackName(name string) string {
	switch {
	case name == "caddy":
		return "its compose project herald-caddy is Caddy's"
	case name == "herald", strings.HasPrefix(name, "herald-"):
		return "its Quadlet units could be named herald-caddy, which is Caddy's"
	case name == "helper":
		return "a native stack's service would be herald-helper.service, the helper's"
	}
	return ""
}

// validateServer checks the server section, and what in it does not fit the
// stacks: those mistakes concern every stack.
func validateServer(cfg *Config) error {
	if tls := cfg.Server.TLS; tls != nil {
		if tls.DNS != "hetzner" {
			return fmt.Errorf("server.tls.dns must be hetzner, got %q", tls.DNS)
		}
		if tls.Wildcard != "" && !regexp.MustCompile(`^\*\.[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)+$`).MatchString(tls.Wildcard) {
			return errors.New("server.tls.wildcard must be a wildcard domain such as *.example.com")
		}
		for _, r := range tls.Resolvers {
			if _, err := netip.ParseAddr(r); err == nil {
				continue
			}
			if _, err := netip.ParseAddrPort(r); err != nil {
				return fmt.Errorf("server.tls.resolvers: %q is not an IP address or IP:port", r)
			}
		}
		if tls.PropagationDelay != "" {
			if d, err := time.ParseDuration(tls.PropagationDelay); err != nil || d <= 0 {
				return fmt.Errorf("server.tls.propagation_delay: %q is not a positive duration such as 30s", tls.PropagationDelay)
			}
		}
	}
	switch cfg.Server.Proxy {
	case "", ProxyDocker, ProxyQuadlet:
	default:
		return fmt.Errorf("server.proxy must be %q or %q, got %q", ProxyDocker, ProxyQuadlet, cfg.Server.Proxy)
	}
	if cfg.Server.ProxyIsQuadlet() {
		for _, name := range slices.Sorted(maps.Keys(cfg.Stacks)) {
			if cfg.Stacks[name].IsCompose() {
				return fmt.Errorf("stack %q: a compose stack is routed through caddy-docker-proxy labels; set server.proxy: docker, or runtime: quadlet or native on the stack", name)
			}
		}
	}
	if cfg.Server.Name == "" {
		return errors.New("server.name is required")
	}
	if err := cfg.Server.RequireDeployDomain(); err != nil {
		return err
	}
	if cfg.Server.ServicesDir == "" {
		return errors.New("server.services_dir is required")
	}
	if cfg.Server.AcmeEmail == "" {
		return errors.New("server.acme_email is required — it determines Caddy's ACME account, so it must be pinned rather than derived")
	}

	return nil
}

var repoRe = regexp.MustCompile(`^[a-zA-Z0-9._-]+/[a-zA-Z0-9._-]+$`)

// validateStack checks one entry on its own. Domains two entries share are
// settleDomains' concern.
func validateStack(name string, stack Stack) error {
	// Stack names become filesystem directories and docker compose project
	// names, so restrict them to a safe lowercase set.
	if !stackNameRe.MatchString(name) {
		return fmt.Errorf("stack %q: name must match %s (lowercase alphanumeric, '-', '_')", name, stackNameRe.String())
	}
	if why := reservedStackName(name); why != "" {
		return fmt.Errorf("stack %q: name is reserved: %s; pick another name", name, why)
	}

	switch stack.Runtime {
	case "", RuntimeCompose, RuntimeQuadlet, RuntimeNative:
	default:
		return fmt.Errorf("stack %q: runtime must be %q, %q or %q, got %q", name, RuntimeCompose, RuntimeQuadlet, RuntimeNative, stack.Runtime)
	}

	// Exactly one source must be set: a repo, a path, or a native release.
	if stack.IsNative() {
		if err := validateNativeStack(name, stack); err != nil {
			return err
		}
	} else {
		if stack.Native != nil {
			return fmt.Errorf("stack %q: native is only valid with runtime: native", name)
		}
		if stack.Repo == "" && stack.Path == "" {
			return fmt.Errorf("stack %q: one of repo or path is required", name)
		}
		if stack.Repo != "" && stack.Path != "" {
			return fmt.Errorf("stack %q: repo and path are mutually exclusive", name)
		}
	}
	if stack.IsQuadlet() {
		if err := validateQuadletStack(name, stack); err != nil {
			return err
		}
	} else if len(stack.AllowPrivate) > 0 {
		return fmt.Errorf("stack %q: allow_private is for runtime quadlet; a native stack lists what it may reach in native.allow", name)
	}
	if stack.Limits != nil {
		if stack.IsCompose() {
			return fmt.Errorf("stack %q: limits is for runtime quadlet and native; a compose file sets its own", name)
		}
		if err := ValidateLimits(stack.Limits); err != nil {
			return fmt.Errorf("stack %q: %w", name, err)
		}
	}

	// Required for compose stacks. Quadlet and native
	// stacks may run without Caddy (a mail server that serves its own ports).
	if stack.Domain == "" && stack.IsCompose() {
		return fmt.Errorf("stack %q: domain is required", name)
	}
	if stack.Port != "" {
		if err := compose.ValidatePort(stack.Port); err != nil {
			return fmt.Errorf("stack %q: %w", name, err)
		}
	}

	if stack.Upstream != "" {
		if _, _, err := compose.ParseUpstream(stack.Upstream); err != nil {
			return fmt.Errorf("stack %q: %w", name, err)
		}
	}

	// Secret validation. Quadlet and native secrets are checked in
	// validateQuadletStack and validateNativeStack.
	for i, sec := range stack.Secrets {
		if stack.RoutesToUpstream() {
			if err := validateSecretRefGenerate("stack", name, i, sec); err != nil {
				return err
			}
			continue
		}
		if sec.Type != "env" && sec.Type != "docker-secret" {
			return fmt.Errorf("stack %q: secrets[%d]: type must be \"env\" or \"docker-secret\", got %q", name, i, sec.Type)
		}
		if err := validateSecretRefGenerate("stack", name, i, sec); err != nil {
			return err
		}
	}

	if stack.Repo != "" {
		if !repoRe.MatchString(stack.Repo) {
			return fmt.Errorf("stack %q: repo %q must be in owner/name format with alphanumeric characters", name, stack.Repo)
		}
		if stack.Tag != "" && stack.Branch != "" {
			return fmt.Errorf("stack %q: tag and branch are mutually exclusive", name)
		}
		if stack.Tag == "" && stack.Branch == "" {
			return fmt.Errorf("stack %q: one of branch or tag is required", name)
		}
		if stack.TagPattern != "" && stack.Tag != "" {
			return fmt.Errorf("stack %q: tag_pattern requires branch (not compatible with tag)", name)
		}
		if stack.TagPattern != "" {
			if _, err := path.Match(stack.TagPattern, ""); err != nil {
				return fmt.Errorf("stack %q: tag_pattern %q is not a valid glob: %w", name, stack.TagPattern, err)
			}
		}
		if stack.ConfigFile != "" {
			if err := validateRelativePath(name, "config", stack.ConfigFile); err != nil {
				return err
			}
		}
	}

	if stack.Path != "" {
		if err := validateRelativePath(name, "path", stack.Path); err != nil {
			return err
		}
		if stack.Branch != "" || stack.Tag != "" || stack.TagPattern != "" {
			return fmt.Errorf("stack %q: branch, tag, and tag_pattern are not valid for path stacks", name)
		}
		if stack.Compose != "" {
			return fmt.Errorf("stack %q: compose is not valid for path stacks", name)
		}
	}

	return nil
}

func validateRoute(name string, route Route) error {
	if !stackNameRe.MatchString(name) {
		return fmt.Errorf("route %q: name must match %s (lowercase alphanumeric, '-', '_')", name, stackNameRe.String())
	}
	if route.Domain == "" {
		return fmt.Errorf("route %q: domain is required", name)
	}
	host, _, err := compose.ParseUpstream(route.Upstream)
	if err != nil {
		return fmt.Errorf("route %q: %w", name, err)
	}
	if host == compose.HostUpstream {
		return fmt.Errorf("route %q: upstream %q must be <ip>:<port>; the Docker host is not another machine", name, route.Upstream)
	}
	return nil
}
