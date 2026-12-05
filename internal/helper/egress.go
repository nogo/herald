package helper

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// A Quadlet stack's containers reach the network through pasta, which runs
// as the stack's own user. The helper keeps one nftables table that drops
// traffic from each stack user to private, CGNAT and link-local addresses:
// the LAN, a VPN such as NetBird (100.64.0.0/10), other hosts' admin ports.
// The public internet stays open, since pulling images needs it. Loopback,
// replies on connections others opened, the host's DNS servers and the
// stack's allow_private addresses stay allowed.

const egressTable = "herald_egress"

// privateV4 and privateV6 are the ranges a stack may not reach by default.
var (
	privateV4 = []string{"10.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16"}
	privateV6 = []string{"fc00::/7", "fe80::/10"}
)

// egressRule is one stack user's exception list.
type egressRule struct {
	UID   string   `json:"uid"`
	Allow []string `json:"allow,omitempty"`
}

func checkAllowPrivate(allow []string) error {
	for _, a := range allow {
		if _, err := netip.ParsePrefix(a); err != nil {
			if _, err := netip.ParseAddr(a); err != nil {
				return refuse("allow_private %q is not an IP address or CIDR range", a)
			}
		}
	}
	return nil
}

// setEgress records a stack's rule and applies the whole table.
func (rt *Runtime) setEgress(ctx context.Context, stack, uid string, allow []string) error {
	rules, err := rt.loadEgress()
	if err != nil {
		return err
	}
	rules[stack] = egressRule{UID: uid, Allow: allow}
	data, err := json.MarshalIndent(rules, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding egress rules: %w", err)
	}
	if err := writeFileAtomic(rt.EgressFile, data, 0600); err != nil {
		return err
	}
	return rt.applyEgress(ctx, rules)
}

func (rt *Runtime) loadEgress() (map[string]egressRule, error) {
	rules := map[string]egressRule{}
	data, err := os.ReadFile(rt.EgressFile)
	if errors.Is(err, os.ErrNotExist) {
		return rules, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading egress rules: %w", err)
	}
	if err := json.Unmarshal(data, &rules); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", rt.EgressFile, err)
	}
	return rules, nil
}

// RestoreEgress applies the recorded rules. nftables forgets them on reboot;
// the helper starts at boot and calls this first.
func (rt *Runtime) RestoreEgress(ctx context.Context) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rules, err := rt.loadEgress()
	if err != nil || len(rules) == 0 {
		return err
	}
	return rt.applyEgress(ctx, rules)
}

func (rt *Runtime) applyEgress(ctx context.Context, rules map[string]egressRule) error {
	ruleset := egressRuleset(rules, nameservers(rt.ResolvConf))
	cmd := exec.CommandContext(ctx, "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(ruleset)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("applying the egress firewall with nft (install nftables): %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// nameservers lists the resolvers in resolv.conf: pasta forwards a
// container's DNS queries to them, so they must stay reachable.
func nameservers(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && fields[0] == "nameserver" {
			if a, err := netip.ParseAddr(fields[1]); err == nil {
				out = append(out, a.String())
			}
		}
	}
	return out
}

// egressRuleset renders the table. It replaces the previous one in one nft
// transaction: create it if missing, delete it, define it anew.
func egressRuleset(rules map[string]egressRule, resolvers []string) string {
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	line("table inet %s {}", egressTable)
	line("delete table inet %s", egressTable)
	line("table inet %s {", egressTable)
	line("  set private_v4 { type ipv4_addr; flags interval; elements = { %s } }", strings.Join(privateV4, ", "))
	line("  set private_v6 { type ipv6_addr; flags interval; elements = { %s } }", strings.Join(privateV6, ", "))
	line("  chain output {")
	line("    type filter hook output priority filter; policy accept;")
	line(`    oifname "lo" accept`)
	line("    ct state established,related accept")
	stacks := slices.Sorted(maps.Keys(rules))
	for _, s := range stacks {
		line("    meta skuid %s jump uid_%s", rules[s].UID, rules[s].UID)
	}
	line("  }")
	for _, s := range stacks {
		var v4, v6 []string
		for _, a := range append(slices.Clone(resolvers), rules[s].Allow...) {
			if strings.Contains(a, ":") {
				v6 = append(v6, a)
			} else {
				v4 = append(v4, a)
			}
		}
		line("  chain uid_%s { # stack %s", rules[s].UID, s)
		if len(v4) > 0 {
			line("    ip daddr { %s } accept", strings.Join(v4, ", "))
		}
		if len(v6) > 0 {
			line("    ip6 daddr { %s } accept", strings.Join(v6, ", "))
		}
		line("    ip daddr @private_v4 counter drop")
		line("    ip6 daddr @private_v6 counter drop")
		line("  }")
	}
	line("}")
	return b.String()
}
