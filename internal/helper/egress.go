package helper

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

// A Quadlet stack's containers reach the network only through the bridges
// of the stack's own networks (planQuadlet refuses every other network and
// names each bridge). The helper keeps one nftables table that drops traffic
// arriving from those bridges for private, CGNAT and link-local addresses:
// the LAN, a VPN such as NetBird (100.64.0.0/10), the host's own services on
// private addresses, other stacks. The forward hook sees traffic leaving the
// host, the input hook traffic to the host itself. The public internet stays
// open, since pulling images needs it. Replies on connections others opened stay
// allowed, and so does DNS, but no other port, to the bridge's own resolver and
// to the host's DNS servers. IPv6 needs neighbour discovery with the host itself,
// because connection tracking does not count its answers as replies.
// Native stacks get the same ranges from systemd, see nativeUnit.

const egressTable = "herald_egress"

// privateV4 and privateV6 are the ranges a stack may not reach by default.
var (
	privateV4 = []string{"10.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16"}
	privateV6 = []string{"fc00::/7", "fe80::/10"}
)

// egressRule is one stack's bridges.
type egressRule struct {
	Interfaces []string `json:"interfaces,omitempty"`
}

// setEgress records a stack's rule and applies the whole table. With keep, the
// bridges on record stay in the rule next to the new ones.
func (rt *Runtime) setEgress(ctx context.Context, stack string, interfaces []string, keep bool) error {
	rt.egressMu.Lock()
	defer rt.egressMu.Unlock()
	rules, err := rt.loadEgress()
	if err != nil {
		return err
	}
	if keep {
		all := rules[stack].Interfaces
		for _, iface := range interfaces {
			if !slices.Contains(all, iface) { // an nft set refuses duplicates
				all = append(all, iface)
			}
		}
		interfaces = all
	}
	rules[stack] = egressRule{Interfaces: interfaces}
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

// RestoreEgress applies the recorded rules. nftables forgets them on a reboot
// and when the host's firewall reloads: the helper's unit calls this before each
// start, and the running helper on SIGHUP. It does not wait for a running deploy,
// because the containers have no rules until it is done.
func (rt *Runtime) RestoreEgress(ctx context.Context) error {
	rt.egressMu.Lock()
	defer rt.egressMu.Unlock()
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

// nameservers lists the resolvers in resolv.conf: an app may ask them directly,
// so they stay reachable for DNS.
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
	var stacks []string
	for _, s := range slices.Sorted(maps.Keys(rules)) {
		if len(rules[s].Interfaces) > 0 { // a stack with Network=none has none
			stacks = append(stacks, s)
		}
	}
	jumps := func() {
		for _, s := range stacks {
			line("    iifname { %s } jump %s", quoted(rules[s].Interfaces), egressChain(s))
		}
	}
	line("table inet %s {}", egressTable)
	line("delete table inet %s", egressTable)
	line("table inet %s {", egressTable)
	line("  set private_v4 { type ipv4_addr; flags interval; elements = { %s } }", strings.Join(privateV4, ", "))
	line("  set private_v6 { type ipv6_addr; flags interval; elements = { %s } }", strings.Join(privateV6, ", "))
	line("  chain forward {")
	line("    type filter hook forward priority filter; policy accept;")
	line("    ct state established,related accept")
	jumps()
	line("  }")
	line("  chain input {")
	line("    type filter hook input priority filter; policy accept;")
	line("    ct state established,related accept")
	if len(stacks) > 0 {
		var all []string
		for _, s := range stacks {
			all = append(all, rules[s].Interfaces...)
		}
		// Podman's resolver for the network listens on the bridge's gateway.
		line("    iifname { %s } meta l4proto { tcp, udp } th dport 53 accept", quoted(all))
		line("    iifname { %s } icmpv6 type { nd-neighbor-solicit, nd-neighbor-advert, nd-router-solicit } accept", quoted(all))
	}
	jumps()
	line("  }")
	for _, s := range stacks {
		var v4, v6 []string
		for _, a := range resolvers {
			if strings.Contains(a, ":") {
				v6 = append(v6, a)
			} else {
				v4 = append(v4, a)
			}
		}
		line("  chain %s { # stack %s", egressChain(s), s)
		// DNS only: the resolver is often the router, with its settings on other ports.
		if len(v4) > 0 {
			line("    ip daddr { %s } meta l4proto { tcp, udp } th dport 53 accept", strings.Join(v4, ", "))
		}
		if len(v6) > 0 {
			line("    ip6 daddr { %s } meta l4proto { tcp, udp } th dport 53 accept", strings.Join(v6, ", "))
		}
		line("    ip daddr @private_v4 counter drop")
		line("    ip6 daddr @private_v6 counter drop")
		line("  }")
	}
	line("}")
	return b.String()
}

// egressChain names a stack's chain. nft identifiers take no dashes, and
// a hash keeps stacks a-b and a_b apart.
func egressChain(stack string) string {
	sum := sha256.Sum256([]byte(stack))
	return "stack_" + hex.EncodeToString(sum[:4])
}

func quoted(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = strconv.Quote(n)
	}
	return strings.Join(q, ", ")
}
