package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/nogo/herald/internal/atomicfile"
)

// route is where Caddy sends one domain of a stack that runs. Target is the
// value in stack.yml, Site is what Herald writes between the brackets.
type route struct {
	Target, Site string
	Ports        []string // local upstreams of a .caddy file
}

var (
	digits       = regexp.MustCompile(`^[1-9][0-9]*$`)
	caddyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\.caddy$`)
)

func isCaddyFile(target string) bool { return caddyPattern.MatchString(target) }

// address turns a port of this server or IP:PORT of another machine into the
// address for Caddy. A name could point back to this server later.
func address(target string) (string, error) {
	if digits.MatchString(target) {
		if port, err := strconv.Atoi(target); err != nil || port < 1024 || port > 65535 {
			return "", errors.New("use a port from 1024 to 65535")
		}
		return "127.0.0.1:" + target, nil
	}
	remote, err := netip.ParseAddrPort(target)
	if err != nil || remote.String() != target || remote.Port() == 0 {
		return "", fmt.Errorf("%q is no port, no IP:PORT and no .caddy file of this stack", target)
	}
	// A zone can hold any text.
	if ip := remote.Addr(); ip.Zone() != "" || ip.Is4In6() || !ip.IsGlobalUnicast() {
		return "", fmt.Errorf("%s is not the address of another machine", target)
	}
	return target, nil
}

// routesOf reads what each domain of a stack serves.
func (s server) routesOf(ctx context.Context, spec stack) (map[string]route, error) {
	routes := map[string]route{}
	for _, domain := range slices.Sorted(maps.Keys(spec.Routes)) {
		target := spec.Routes[domain]
		if isCaddyFile(target) {
			text, err := s.text(ctx, spec, target)
			if err != nil {
				return nil, err
			}
			ports, err := checkSite(ctx, domain, text)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", target, err)
			}
			routes[domain] = route{Target: target, Site: strings.TrimSuffix(text, "\n"), Ports: append([]string{}, ports...)}
			continue
		}
		to, err := address(target)
		if err != nil {
			return nil, err
		}
		routes[domain] = route{Target: target, Site: "\treverse_proxy " + to}
	}
	return routes, nil
}

func site(domain, inside string) string { return domain + " {\n" + inside + "\n}\n" }

// sites is the complete routes file. It comes from successful deploys only,
// never from a definition that does not run yet.
func sites(records map[string]record) (string, error) {
	all := map[string]route{}
	for name, r := range records {
		if r.Held {
			continue
		}
		for domain, to := range r.Routes {
			if _, twice := all[domain]; twice || !domainPattern.MatchString(domain) {
				return "", fmt.Errorf("the journal has an invalid or duplicate route %q of %s", domain, name)
			}
			all[domain] = to
		}
	}
	var b strings.Builder
	b.WriteString("# Written by Herald.\n")
	for _, domain := range slices.Sorted(maps.Keys(all)) {
		b.WriteString(site(domain, all[domain].Site))
	}
	return b.String(), nil
}

// reroute gives a stack its new routes. A domain follows the stack that was
// deployed last, also when the stack that had it before failed to deploy.
func reroute(records map[string]record, name string, routes map[string]route) map[string]record {
	records = maps.Clone(records)
	for other, r := range records {
		// Held routes stay hidden. Until down succeeds, moving a domain
		// must not discard the old listener's port reservation.
		if r.Held {
			continue
		}
		r.Routes = maps.Clone(r.Routes)
		maps.DeleteFunc(r.Routes, func(domain string, _ route) bool { _, taken := routes[domain]; return taken })
		records[other] = r
	}
	r := records[name]
	r.Routes, r.Held = routes, false
	records[name] = r
	return records
}

// claimPorts uses the same ownership rule for proposals and live routes.
func claimPorts(ctx context.Context, owners map[string]string, name string, routes map[string]route) error {
	for domain, to := range routes {
		ports := to.Ports
		if digits.MatchString(to.Target) {
			ports = []string{to.Target}
		} else if isCaddyFile(to.Target) && ports == nil {
			// Older journals only have the site text.
			var err error
			ports, err = checkSite(ctx, domain, to.Site)
			if err != nil {
				return fmt.Errorf("stacks/%s/%s: %w", name, to.Target, err)
			}
		}
		for _, port := range ports {
			if digits.MatchString(port) {
				if err := claim(owners, "port "+port, name); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// A manual or failed stack can still serve a port that the new proposal
// assigns elsewhere. Check surviving routes after moving domains.
func (s server) addRoutes(ctx context.Context, j journal, name string, spec stack) (map[string]record, string, error) {
	routes, err := s.routesOf(ctx, spec)
	if err != nil {
		return nil, "", err
	}
	records := reroute(j.Records, name, routes)
	if len(routes) == 0 && len(j.Records[name].Routes) == 0 {
		return records, "", nil
	}
	if len(routes) > 0 {
		owners := map[string]string{}
		for other, r := range records {
			// Older journals kept the routes even after a successful stop.
			if other != name && r.Outcome != "stopped" {
				if err := claimPorts(ctx, owners, other, r.Routes); err != nil {
					return nil, "", err
				}
			}
		}
		if err := claimPorts(ctx, owners, name, routes); err != nil {
			return nil, "", fmt.Errorf("%w, move or stop the other stack first", err)
		}
	}
	text, err := s.prepareRoutes(ctx, records, len(routes) > 0)
	return records, text, err
}

// prepareRoutes checks the complete file before the runtime changes.
// An empty result means there is nothing to publish.
func (s server) prepareRoutes(ctx context.Context, records map[string]record, recheck bool) (string, error) {
	if s.routes == "" {
		return "", nil
	}
	text, err := sites(records)
	if err != nil {
		return "", err
	}
	if old, err := os.ReadFile(s.routes); err == nil && string(old) == text {
		// The operator's Caddyfile may have changed since the last deploy.
		if recheck {
			return "", s.checkSites(ctx, text)
		}
		return "", nil
	}
	if err := s.checkSites(ctx, text); err != nil {
		return "", fmt.Errorf("kept the old routes: %w", err)
	}
	return text, nil
}

func (s server) publishRoutes(text string) error {
	if text == "" {
		return nil
	}
	if err := atomicfile.Write(s.routes, []byte(text), 0640); err != nil {
		return fmt.Errorf("publishing Caddy routes: %w", err)
	}
	return nil
}

func (s server) writeRoutes(ctx context.Context, j journal) error {
	text, err := s.prepareRoutes(ctx, j.Records, false)
	if err != nil {
		return err
	}
	return s.publishRoutes(text)
}

// checkSites asks Caddy whether it can load the complete routes file. A running
// Caddy survives a bad file. After a reboot it would not start, and the approval
// page would be gone too.
func (s server) checkSites(ctx context.Context, text string) error {
	ctx, cancel := context.WithTimeout(ctx, s.limit)
	defer cancel()
	// Only validate finds a bad password hash. It loads what the config names, so
	// it gets Herald's part alone: the certificates of your own Caddyfile may be
	// readable for Caddy only.
	if _, err := caddy(ctx, "validate", text); err != nil {
		return err
	}
	main, err := os.ReadFile(s.caddyfile)
	if err != nil {
		return err
	}
	_, err = caddy(ctx, "adapt", strings.Replace(string(main), "import "+s.routes, text, 1))
	return err
}

// caddy runs a check on a Caddyfile and returns what it prints.
func caddy(ctx context.Context, check, caddyfile string) (string, error) {
	// For tls internal, validate creates a certificate authority. This one is thrown
	// away: the real one belongs to Caddy, and the worker cannot write to its home.
	data, err := os.MkdirTemp("", "herald-caddy-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(data)
	c := command(ctx, "caddy", check, "--adapter", "caddyfile", "--config", "/dev/stdin")
	c.Env = append(c.Env, "XDG_DATA_HOME="+data)
	var stderr bytes.Buffer
	c.Stdin, c.Stderr = strings.NewReader(caddyfile), &stderr
	out, err := read(c, 4<<20)
	if err != nil {
		// The last line holds the reason, in newer versions as JSON.
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		reason := strings.TrimPrefix(lines[len(lines)-1], "Error: ")
		var entry struct{ Msg string }
		if json.Unmarshal([]byte(reason), &entry) == nil {
			reason = entry.Msg
		}
		if reason == "" {
			return "", fmt.Errorf("caddy %s: %w", check, err)
		}
		// A long chain of modules leads to the one that failed.
		if i := strings.LastIndex(reason, ": provision "); i >= 0 {
			reason = reason[i+len(": provision "):]
		}
		return "", errors.New("Caddy says: " + strings.ReplaceAll(reason, "/dev/stdin:", "line "))
	}
	return out, nil
}

// checkRoutes refuses a push that takes the port of another stack, or a .caddy
// file that does more than answer for its domain.
func (s server) checkRoutes(ctx context.Context, stacks map[string]stack) error {
	owners := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(stacks)) {
		spec := stacks[name]
		routes, err := s.routesOf(ctx, spec)
		if err != nil {
			return fmt.Errorf("stacks/%s/%w", name, err)
		}
		if err := claimPorts(ctx, owners, name, routes); err != nil {
			return err
		}
		used := map[string]bool{}
		for _, to := range routes {
			used[to.Target] = true
		}
		for path := range spec.files {
			// Without this, a forgotten line in stack.yml drops a password.
			if isCaddyFile(path) && !used[path] {
				return fmt.Errorf("stacks/%s: no route uses %s", name, path)
			}
		}
	}
	return nil
}

// nextSite stands for the site of another stack during a check.
const nextSite = "herald.invalid"

// checkSite adapts one .caddy file inside the brackets that Herald writes, and
// returns the ports of this server that it uses. A bracket too many could close
// the site and open a foreign one. A missing bracket would swallow the next site,
// and Caddy only notices when there is one.
func checkSite(ctx context.Context, domain, text string) (ports []string, err error) {
	for line := range strings.Lines(text) {
		if f := strings.Fields(line); len(f) > 0 && strings.Trim(f[0], "\"`") == "import" {
			return nil, errors.New("import is not allowed, the review would not show the other file")
		}
	}
	// Caddy fills these in before it parses, even in a comment.
	if strings.Contains(text, "{$") {
		return nil, errors.New("{$NAME} reads the environment, write the value out")
	}
	out, err := caddy(ctx, "adapt", site(domain, text)+site(nextSite, ""))
	if err != nil {
		if strings.Contains(err.Error(), nextSite) {
			return nil, outside(domain)
		}
		return nil, err
	}
	return inspectSite(domain, out)
}

func outside(domain string) error {
	return fmt.Errorf("the file must stay inside the site %s, check its brackets", domain)
}

// inspectSite reads the JSON that Caddy makes of one site and nextSite.
func inspectSite(domain, adapted string) (ports []string, err error) {
	var config struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Listen []string
					Routes []struct{ Match []struct{ Host []string } }
				}
			}
		}
	}
	var all any
	if err := errors.Join(json.Unmarshal([]byte(adapted), &config), json.Unmarshal([]byte(adapted), &all)); err != nil {
		return nil, fmt.Errorf("reading Caddy's answer: %w", err)
	}
	foreign := len(config.Apps.HTTP.Servers) != 1
	for _, server := range config.Apps.HTTP.Servers {
		foreign = foreign || !slices.Equal(server.Listen, []string{":443"})
		for _, r := range server.Routes {
			foreign = foreign || len(r.Match) != 1 || len(r.Match[0].Host) != 1 || r.Match[0].Host[0] != domain && r.Match[0].Host[0] != nextSite
		}
	}
	if foreign {
		return nil, outside(domain)
	}
	eachString(all, "", func(key, text string) {
		if strings.Contains(text, "{env.") || strings.Contains(text, "{file.") {
			err = errors.New("placeholders must not read files or the environment")
		}
		// A log goes to an address, everything else to a dial.
		if key != "dial" && key != "address" {
			return
		}
		// Caddy fills in a placeholder later, so a client could name a control socket.
		if strings.Contains(text, "{") {
			err = errors.New("an upstream, proxy or log address must not use a placeholder, write the address out")
		}
		// Caddy ignores case and outer spaces here.
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(text)), "unix") {
			err = errors.New("use a port, Herald's own control sockets are Unix sockets")
		}
		if port, ok := localPort(text); ok && key == "dial" {
			ports = append(ports, port)
		}
	})
	return ports, err
}

// upstream returns the address that an object of Caddy's JSON spreads over other
// keys than dial: a lookup by the directive dynamic, or a proxy on the way.
func upstream(object map[string]any) (string, bool) {
	text := func(key string) string { value, _ := object[key].(string); return value }
	switch {
	case text("source") == "a":
		return text("name") + ":" + cmp.Or(text("port"), "80"), true // Caddy's default
	case text("source") == "srv": // DNS names the port, so only a placeholder matters
		return text("service") + text("proto") + text("name"), true
	case text("from") == "url":
		// Go parses no placeholder in a host or port. The raw text still shows it.
		u, err := url.Parse(text("url"))
		if err != nil || u.Host == "" {
			return text("url"), true
		}
		port := u.Port()
		if port == "" && strings.HasPrefix(u.Scheme, "socks5") {
			port = "1080"
		}
		return u.Hostname() + ":" + port, true
	}
	return "", false
}

// localPort returns the port of an upstream on this server.
func localPort(dial string) (string, bool) {
	if _, address, network := strings.Cut(dial, "/"); network { // tcp/127.0.0.1:8080
		dial = address
	}
	i := strings.LastIndex(dial, ":")
	if i < 0 {
		return "", false
	}
	host := strings.Trim(dial[:i], "[]")
	ip, err := netip.ParseAddr(host)
	here := host == "" || strings.EqualFold(host, "localhost") || err == nil && (ip.Unmap().IsLoopback() || ip.IsUnspecified())
	return dial[i+1:], here
}

// eachString visits every key and every text of a JSON value, with the key that
// leads to the text. It visits an upstream under other keys as a dial too.
func eachString(value any, key string, visit func(key, text string)) {
	switch v := value.(type) {
	case string:
		visit(key, v)
	case []any:
		for _, item := range v {
			eachString(item, key, visit)
		}
	case map[string]any:
		if dial, ok := upstream(v); ok {
			visit("dial", dial)
		}
		for k, item := range v {
			visit("", k)
			eachString(item, k, visit)
		}
	}
}
