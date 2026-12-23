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

	"github.com/nogo/herald/internal/config"
)

// A Quadlet stack's containers reach the network only through the bridges
// of the stack's own networks (planQuadlet refuses every other network and
// names each bridge). The helper keeps one nftables table that drops traffic
// arriving from those bridges for private, CGNAT and link-local addresses:
// the LAN, a VPN such as NetBird (100.64.0.0/10), the host's own services on
// private addresses, other stacks. The forward hook sees traffic leaving the
// host, the input hook traffic to the host itself. The public internet stays
// open, since pulling images needs it. Replies on connections others opened,
// DNS to the bridge's own resolver, the host's DNS servers and the stack's
// allow_private addresses stay allowed.

const egressTable = "herald_egress"

// privateV4 and privateV6 are the ranges a stack may not reach by default.
var (
	privateV4 = []string{"10.0.0.0/8", "100.64.0.0/10", "169.254.0.0/16", "172.16.0.0/12", "192.168.0.0/16"}
	privateV6 = []string{"fc00::/7", "fe80::/10"}
)

// egressRule is one stack's bridges and exception list.
type egressRule struct {
	Interfaces []string `json:"interfaces,omitempty"`
	Allow      []string `json:"allow,omitempty"`
}

func checkAllowPrivate(allow []string) error {
	for _, a := range allow {
		if !config.IsAddrOrRange(a) {
			return refuse("allow_private %q is not an IP address or CIDR range", a)
		}
	}
	return nil
}

// setEgress records a stack's rule and applies the whole table.
func (rt *Runtime) setEgress(ctx context.Context, stack string, interfaces, allow []string) error {
	rules, err := rt.loadEgress()
	if err != nil {
		return err
	}
	rules[stack] = egressRule{Interfaces: interfaces, Allow: allow}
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
	// Helpers before 6.0 recorded addresses with a zone unchecked. Dropping such
	// an exception only closes the firewall further.
	for stack, r := range rules {
		r.Allow = slices.DeleteFunc(r.Allow, func(a string) bool { return !config.IsAddrOrRange(a) })
		rules[stack] = r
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

// nameservers lists the resolvers in resolv.conf: a container may use them
// directly, so they stay reachable.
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
		if len(rules[s].Interfaces) > 0 { // rules of 5.0's rootless stacks carry none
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
	}
	jumps()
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
		line("  chain %s { # stack %s", egressChain(s), s)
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
