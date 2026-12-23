package helper

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEgressRuleset(t *testing.T) {
	rules := map[string]egressRule{
		"mail":    {Interfaces: []string{"hz1", "hz2"}, Allow: []string{"10.0.0.5", "fd00::1"}},
		"monitor": {Interfaces: []string{"hz3"}},
		"old":     {}, // a 5.0 rootless rule: no bridges, no chain
	}
	mail, monitor := egressChain("mail"), egressChain("monitor")
	got := egressRuleset(rules, []string{"192.168.42.1"})
	for _, want := range []string{
		"table inet herald_egress {}\ndelete table inet herald_egress\n",
		"type filter hook forward priority filter; policy accept;\n    ct state established,related accept\n",
		`iifname { "hz1", "hz2" } jump ` + mail,
		`iifname { "hz3" } jump ` + monitor,
		`iifname { "hz1", "hz2", "hz3" } meta l4proto { tcp, udp } th dport 53 accept`,
		"chain " + mail + " { # stack mail\n    ip daddr { 192.168.42.1, 10.0.0.5 } accept\n    ip6 daddr { fd00::1 } accept\n    ip daddr @private_v4 counter drop",
		"chain " + monitor + " { # stack monitor\n    ip daddr { 192.168.42.1 } accept\n    ip daddr @private_v4 counter drop",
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
	if strings.Contains(got, "# stack old") {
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
		Stack: "mail", Units: map[string]string{"mail.container": strings.Replace(container, "Network=none", "Network=mail.network", 1), "mail.network": "[Network]\n"}, AllowPrivate: []string{"10.0.0.5"},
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
	if !strings.Contains(calls, "ip daddr { 127.0.0.53, 10.0.0.5 } accept") {
		t.Errorf("resolver or exception missing:\n%s", calls)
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

func TestApplyQuadlet_RefusesBadAllowPrivate(t *testing.T) {
	fakeBin(t)
	rt := newRuntime(t, newStore(t))
	err := rt.applyQuadlet(context.Background(), QuadletApply{
		Stack: "mail", Units: map[string]string{"mail.container": container}, AllowPrivate: []string{"10.0.0.5 } accept; flush ruleset; {"},
	})
	if !errors.Is(err, errRefused) {
		t.Fatalf("err = %v, want refused", err)
	}
	if _, err := os.Stat(filepath.Join(rt.QuadletDir, "mail")); !os.IsNotExist(err) {
		t.Error("units installed despite the refusal")
	}
}

// nft would run what follows the line break, and an include prints a root file in
// its error.
func TestCheckAllowPrivate_RefusesAZone(t *testing.T) {
	for _, a := range []string{"fe80::1%eth0", "fe80::1%x } accept\n } }\ninclude \"/var/lib/herald/age.key\"\n#"} {
		if err := checkAllowPrivate([]string{a}); !errors.Is(err, errRefused) {
			t.Errorf("%q: err = %v, want refused", a, err)
		}
	}
	if err := checkAllowPrivate([]string{"fe80::1", "fd00::/8", "10.0.0.5", "10.1.0.0/16"}); err != nil {
		t.Error(err)
	}
}

// An older helper recorded them, and the file is applied at each boot.
func TestLoadEgress_DropsAZone(t *testing.T) {
	rt := &Runtime{EgressFile: filepath.Join(t.TempDir(), "egress.json")}
	if err := os.WriteFile(rt.EgressFile, []byte(`{"mail":{"interfaces":["hz1"],"allow":["fe80::1%x\nflush ruleset","10.0.0.5"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	rules, err := rt.loadEgress()
	if err != nil || len(rules["mail"].Allow) != 1 || rules["mail"].Allow[0] != "10.0.0.5" {
		t.Errorf("rules = %+v, %v; want only 10.0.0.5", rules, err)
	}
}
