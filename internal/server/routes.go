package server

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// route is where Caddy sends one domain of a stack that runs. Target is the
// value in stack.yml, Site is what Herald writes between the brackets.
type route struct{ Target, Site string }

var digits = regexp.MustCompile(`^[1-9][0-9]*$`)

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
		return "", fmt.Errorf("%q is no port and no IP:PORT", target)
	}
	// A zone can hold any text.
	if ip := remote.Addr(); ip.Zone() != "" || ip.Is4In6() || !ip.IsGlobalUnicast() {
		return "", fmt.Errorf("%s is not the address of another machine", target)
	}
	return target, nil
}

// routesOf reads what each domain of a stack serves.
func routesOf(spec stack) (map[string]route, error) {
	routes := map[string]route{}
	for domain, target := range spec.Routes {
		to, err := address(target)
		if err != nil {
			return nil, err
		}
		routes[domain] = route{target, "\treverse_proxy " + to}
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
		r.Routes = maps.Clone(r.Routes)
		maps.DeleteFunc(r.Routes, func(domain string, _ route) bool { _, taken := routes[domain]; return taken })
		records[other] = r
	}
	r := records[name]
	r.Routes, r.Held = routes, false
	records[name] = r
	return records
}

func (s server) writeRoutes(j journal) error {
	if s.routes == "" {
		return nil
	}
	text, err := sites(j.Records)
	if err != nil {
		return err
	}
	if old, err := os.ReadFile(s.routes); err == nil && string(old) == text {
		return nil
	}
	return save(s.routes, []byte(text), 0640)
}

// checkRoutes refuses a push that takes the port of another stack.
func checkRoutes(stacks map[string]stack) error {
	owners := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(stacks)) {
		spec := stacks[name]
		for _, domain := range slices.Sorted(maps.Keys(spec.Routes)) {
			target := spec.Routes[domain]
			if !digits.MatchString(target) {
				continue // another machine
			}
			if err := claim(owners, "port "+target, name); err != nil {
				return err
			}
		}
	}
	return nil
}
