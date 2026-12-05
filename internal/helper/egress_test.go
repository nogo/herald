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
		"mail":    {UID: "990", Allow: []string{"10.0.0.5", "fd00::1"}},
		"monitor": {UID: "991"},
	}
	got := egressRuleset(rules, []string{"192.168.42.1"})
	for _, want := range []string{
		"table inet herald_egress {}\ndelete table inet herald_egress\n",
		`oifname "lo" accept`,
		"ct state established,related accept",
		"meta skuid 990 jump uid_990",
		"meta skuid 991 jump uid_991",
		"chain uid_990 { # stack mail\n    ip daddr { 192.168.42.1, 10.0.0.5 } accept\n    ip6 daddr { fd00::1 } accept\n    ip daddr @private_v4 counter drop",
		"chain uid_991 { # stack monitor\n    ip daddr { 192.168.42.1 } accept\n    ip daddr @private_v4 counter drop",
		"100.64.0.0/10",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("ruleset lacks %q:\n%s", want, got)
		}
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
		Stack: "mail", Units: map[string]string{"mail.container": ""}, AllowPrivate: []string{"10.0.0.5"},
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
	if err != nil || !strings.Contains(string(data), `"uid": "990"`) {
		t.Fatalf("rules not recorded: %s, %v", data, err)
	}

	// The recorded rules come back after a reboot.
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if err := rt.RestoreEgress(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readLog(t, log), "meta skuid 990 jump uid_990") {
		t.Error("restore did not apply the recorded rules")
	}
}

func TestApplyQuadlet_RefusesBadAllowPrivate(t *testing.T) {
	fakeBin(t)
	rt := newRuntime(t, newStore(t))
	err := rt.applyQuadlet(context.Background(), QuadletApply{
		Stack: "mail", Units: map[string]string{"mail.container": ""}, AllowPrivate: []string{"10.0.0.5 } accept; flush ruleset; {"},
	})
	if !errors.Is(err, errRefused) {
		t.Fatalf("err = %v, want refused", err)
	}
	if _, err := os.Stat(filepath.Join(rt.QuadletUsersDir, "990")); !os.IsNotExist(err) {
		t.Error("units installed despite the refusal")
	}
}
