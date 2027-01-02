package helper

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/nogo/herald/internal/config"
)

func TestEgressRuleset(t *testing.T) {
	rules := map[string]egressRule{
		"mail":    {Interfaces: []string{"hz1", "hz2"}},
		"monitor": {Interfaces: []string{"hz3"}},
		"offline": {}, // Network=none: no bridges, no chain
	}
	mail, monitor := egressChain("mail"), egressChain("monitor")
	// The DNS server is often the router, and its other ports are its settings.
	const dns = "    ip daddr { 192.168.42.1 } meta l4proto { tcp, udp } th dport 53 accept\n    ip6 daddr { fd00::1 } meta l4proto { tcp, udp } th dport 53 accept\n"
	got := egressRuleset(rules, []string{"192.168.42.1", "fd00::1"})
	for _, want := range []string{
		"table inet herald_egress {}\ndelete table inet herald_egress\n",
		"type filter hook forward priority filter; policy accept;\n    ct state established,related accept\n",
		`iifname { "hz1", "hz2" } jump ` + mail,
		`iifname { "hz3" } jump ` + monitor,
		`iifname { "hz1", "hz2", "hz3" } meta l4proto { tcp, udp } th dport 53 accept`,
		// Before the jumps, whose chains drop fe80::/10. Only for the host itself.
		`iifname { "hz1", "hz2", "hz3" } icmpv6 type { nd-neighbor-solicit, nd-neighbor-advert, nd-router-solicit } accept` + "\n    iifname { \"hz1\", \"hz2\" } jump " + mail,
		"chain " + mail + " { # stack mail\n" + dns + "    ip daddr @private_v4 counter drop",
		"chain " + monitor + " { # stack monitor\n" + dns + "    ip daddr @private_v4 counter drop",
		"100.64.0.0/10",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("ruleset lacks %q:\n%s", want, got)
		}
	}
	// Both hooks jump: traffic leaving the host and traffic to the host.
	if n := strings.Count(got, "jump "+mail); n != 2 {
		t.Errorf("mail jumps %d times, want 2 (forward and input):\n%s", n, got)
	}
	if n := strings.Count(got, "icmpv6"); n != 1 {
		t.Errorf("neighbour discovery passes %d chains, want the input chain only:\n%s", n, got)
	}
	if strings.Contains(got, "# stack offline") {
		t.Errorf("rule without bridges got a chain:\n%s", got)
	}
	// The real nft parses it, in a throwaway network namespace.
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("nft not installed")
	}
	cmd := exec.Command("unshare", "-rn", "nft", "-c", "-f", "-")
	cmd.Stdin = strings.NewReader(got)
	if out, err := cmd.CombinedOutput(); err != nil {
		if strings.Contains(string(out), "Operation not permitted") || strings.Contains(string(out), "unshare failed") {
			t.Skipf("no user namespaces here: %s", out)
		}
		t.Fatalf("nft rejects the ruleset: %v: %s\n%s", err, out, got)
	}
}

func TestApplyQuadlet_InstallsEgressBeforeStart(t *testing.T) {
	log := fakeBin(t)
	rt := newRuntime(t, newStore(t))
	if err := os.WriteFile(rt.ResolvConf, []byte("# comment\nnameserver 127.0.0.53\noptions edns0\n"), 0644); err != nil {
		t.Fatal(err)
	}
	err := rt.applyQuadlet(context.Background(), QuadletApply{
		Stack: "mail", Units: map[string]string{"mail.container": strings.Replace(container, "Network=none", "Network=mail.network", 1), "mail.network": "[Network]\n"},
	})
	if err != nil {
		t.Fatal(err)
	}
	calls := readLog(t, log)
	nft := strings.Index(calls, "nft -f -")
	restart := strings.Index(calls, "restart mail.service")
	if nft < 0 || restart < 0 || nft > restart {
		t.Fatalf("want the firewall applied before the restart:\n%s", calls)
	}
	if !strings.Contains(calls, "ip daddr { 127.0.0.53 } meta l4proto { tcp, udp } th dport 53 accept") {
		t.Errorf("resolver missing:\n%s", calls)
	}
	data, err := os.ReadFile(rt.EgressFile)
	if err != nil || !strings.Contains(string(data), bridgeName("mail", "mail.network")) {
		t.Fatalf("rules not recorded: %s, %v", data, err)
	}

	// The recorded rules come back after a reboot.
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if err := rt.RestoreEgress(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readLog(t, log), "jump "+egressChain("mail")) {
		t.Error("restore did not apply the recorded rules")
	}
}

// A new version can name another network and then fail. The old container runs on
// and must not get out through its old bridge.
func TestApplyQuadlet_OldBridgeStaysBehindTheFirewallUntilTheStart(t *testing.T) {
	log := fakeBin(t)
	rt := newRuntime(t, newStore(t))
	apply := func(network string, wanted config.Secrets) (string, error) {
		t.Helper()
		if err := os.WriteFile(log, nil, 0644); err != nil {
			t.Fatal(err)
		}
		err := rt.applyQuadlet(t.Context(), QuadletApply{Stack: "mail", Secrets: wanted, Units: map[string]string{
			"mail.container": strings.Replace(container, "Network=none", "Network="+network, 1), network: "[Network]\n"}})
		rules := readLog(t, log)
		return rules[strings.LastIndex(rules, "table inet herald_egress {\n"):], err
	}
	before, after := bridgeName("mail", "mail.network"), bridgeName("mail", "mail-new.network")
	if _, err := apply("mail.network", nil); err != nil {
		t.Fatal(err)
	}
	rules, err := apply("mail-new.network", config.Secrets{"MISSING": "manual"})
	if err == nil || !strings.Contains(rules, before) || !strings.Contains(rules, after) {
		t.Fatalf("after a failed deploy (%v), want both bridges in\n%s", err, rules)
	}
	rules, err = apply("mail-new.network", nil)
	if err != nil || strings.Contains(rules, before) || !strings.Contains(rules, after) {
		t.Fatalf("after the start (%v), want the new bridge only in\n%s", err, rules)
	}
}

// The host reloads its firewall while a slow deploy holds the runtime lock.
func TestRestoreEgress_DoesNotWaitForADeploy(t *testing.T) {
	log := fakeBin(t)
	rt := newRuntime(t, newStore(t))
	if err := rt.setEgress(t.Context(), "mail", []string{"hz1"}, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	done := make(chan error, 1)
	go func() { done <- rt.RestoreEgress(context.Background()) }()
	select {
	case err := <-done:
		if err != nil || !strings.Contains(readLog(t, log), "hz1") {
			t.Fatalf("rules did not come back: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the firewall waits for the deploy")
	}
}
