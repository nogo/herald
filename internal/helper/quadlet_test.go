package helper

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// unitsWith returns a valid stack whose container section gets extra lines.
func unitsWith(extra string) map[string]string {
	return map[string]string{
		"mail.container":   "[Container]\nImage=x\nNetwork=mail.network\n" + extra + "\n[Install]\nWantedBy=default.target\n",
		"mail.network":     "[Network]\n",
		"mail-data.volume": "[Volume]\n",
	}
}

func TestPlanQuadlet_Accepts(t *testing.T) {
	for name, extra := range map[string]string{
		"own volume":           "Volume=mail-data.volume:/data",
		"bind mount read-only": "Volume=/srv/mail/data:/data:ro,nodev",
		"anonymous volume":     "Volume=/cache",
		"loopback port":        "PublishPort=127.0.0.1:8080:80",
		"private port":         "PublishPort=172.18.0.1:2368:2368",
		"ipv6 loopback":        "PublishPort=[::1]:8080:80",
		"own secret":           "Secret=mail.admin,type=env,target=ADMIN",
		"own container name":   "ContainerName=mail-web",
		"network alias":        "NetworkAlias=mailgun-proxy",
		"literal percent":      "Environment=RATE=50%%",
		"comment and blank":    "# a comment\n\n; another",
		"health and notify":    "HealthCmd=wget -q -O- http://localhost/\nNotify=healthy",
		"journald":             "LogDriver=journald",
		"dependency in stack":  "", // checked through [Unit] below
		"no network at all":    "",
	} {
		t.Run(name, func(t *testing.T) {
			units := unitsWith(extra)
			if name == "dependency in stack" {
				units["mail.container"] = "[Unit]\nRequires=mail-db.service\nAfter=network-online.target\n" + units["mail.container"]
			}
			if name == "no network at all" {
				units["mail.container"] = strings.Replace(units["mail.container"], "Network=mail.network", "Network=none", 1)
			}
			if _, err := planQuadlet("mail", units, "990", "991"); err != nil {
				t.Fatalf("refused: %v", err)
			}
		})
	}
}

// Each of these would let a unit act as root on the host or reach into
// another stack.
func TestPlanQuadlet_Refuses(t *testing.T) {
	for name, extra := range map[string]string{
		"user":                  "User=0",
		"userns":                "UserNS=auto",
		"add capability":        "AddCapability=SYS_ADMIN",
		"podman args":           "PodmanArgs=--privileged",
		"global args":           "GlobalArgs=--root=/",
		"mount":                 "Mount=type=bind,src=/,dst=/host",
		"device":                "AddDevice=/dev/sda",
		"group add":             "GroupAdd=0",
		"environment file":      "EnvironmentFile=/var/lib/herald/age.key",
		"security label":        "SecurityLabelDisable=true",
		"host network":          "Network=host",
		"other stack's network": "Network=budget.network",
		"named volume":          "Volume=systemd-budget-data:/data",
		"other stack's volume":  "Volume=budget-data.volume:/data",
		"chown option":          "Volume=/srv/mail:/data:U",
		"relabel option":        "Volume=/srv/mail:/data:Z",
		"relative source":       "Volume=./data:/data",
		"unclean source":        "Volume=/srv/mail/../../etc:/data",
		"specifier":             "Volume=%h/.ssh:/ssh",
		"public port":           "PublishPort=0.0.0.0:8080:80",
		"no host address":       "PublishPort=8080:80",
		"privileged port":       "PublishPort=127.0.0.1:443:443",
		"other stack's secret":  "Secret=budget.session",
		"secret option":         "Secret=mail.admin,bogus=1",
		"two secrets":           "Secret=mail.a,type=mount budget.db,type=env,target=DB",
		"two secrets, tab":      "Secret=mail.a\tbudget.db",
		"quoted secret":         "Secret=mail.a,\"target=x\" budget.db",
		"escaped secret":        `Secret=mail.a,target=x\x20budget.db`,
		"port address zone":     "PublishPort=[fd00::1%%x --privileged]:8080:80",
		"foreign container":     "ContainerName=budget",
		"log file":              "LogDriver=k8s-file\nLogOpt=path=/etc/cron.d/x",
		"continuation":          "Environment=A=1 \\",
		"sysctl":                "Sysctl=net.ipv4.ip_forward=1",
		"rootfs":                "Rootfs=/",
		"image as a flag":       "Image=--privileged",
		"carriage return":       "Environment=A=1\rUser=0",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := planQuadlet("mail", unitsWith(extra), "990", "991"); !errors.Is(err, errRefused) {
				t.Fatalf("err = %v, want refused", err)
			}
		})
	}
	for name, units := range map[string]map[string]string{
		"missing network":      {"mail.container": "[Container]\nImage=x\n"},
		"exec in service":      {"mail.container": "[Container]\nImage=x\nNetwork=none\n[Service]\nExecStartPre=/bin/sh -c id\n"},
		"slice in service":     {"mail.container": "[Container]\nImage=x\nNetwork=none\n[Service]\nSlice=system.slice\n"},
		"foreign dependency":   {"mail.container": "[Unit]\nWants=sshd.service\n[Container]\nImage=x\nNetwork=none\n"},
		"other target":         {"mail.container": "[Container]\nImage=x\nNetwork=none\n[Install]\nWantedBy=rescue.target\n"},
		"unknown section":      {"mail.container": "[X-Herald]\nA=b\n"},
		"network subnet":       {"mail.network": "[Network]\nSubnet=192.168.1.0/24\n"},
		"network driver":       {"mail.network": "[Network]\nDriver=macvlan\n"},
		"network name":         {"mail.network": "[Network]\nNetworkName=podman\n"},
		"network interface":    {"mail.network": "[Network]\nPodmanArgs=--interface-name=eth0\n"},
		"volume device":        {"mail.volume": "[Volume]\nDevice=/dev/sda1\n"},
		"volume name":          {"mail.volume": "[Volume]\nVolumeName=budget-data\n"},
		"key before a section": {"mail.container": "Image=x\n"},
		"one service twice":    {"mail.container": "[Container]\nImage=x\nNetwork=mail.network\n", "mail.network": "[Network]\n", "mail-network.container": "[Container]\nImage=x\nNetwork=none\n"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := planQuadlet("mail", units, "990", "991"); !errors.Is(err, errRefused) {
				t.Fatalf("err = %v, want refused", err)
			}
		})
	}
}

// nftables forgets the firewall on a reboot, and the stack must not be faster than
// the helper that restores it.
func TestPlanQuadlet_WaitsForTheFirewall(t *testing.T) {
	plan, err := planQuadlet("mail", map[string]string{
		"mail.container": "[Container]\nImage=x\nNetwork=mail.network\n", "mail.network": "[Network]\n"}, "990", "991")
	if err != nil {
		t.Fatal(err)
	}
	unit := plan.units["mail.container"]
	for _, want := range []string{"After=herald-helper.service", "Wants=herald-helper.service", "ExecStartPre=nft list chain inet herald_egress " + egressChain("mail")} {
		if !strings.Contains(unit, want+"\n") {
			t.Errorf("unit lacks %s:\n%s", want, unit)
		}
	}
}

// The installed unit carries the confinement even when the stack wrote its
// own [Service] section, and repeats every line it checked.
func TestPlanQuadlet_RendersConfinement(t *testing.T) {
	units := map[string]string{"mail.container": "[Container]\nImage=x\nNetwork=none\nVolume=/srv/mail:/data\n[Service]\nRestart=always\n"}
	plan, err := planQuadlet("mail", units, "990", "991")
	if err != nil {
		t.Fatal(err)
	}
	want := "[Container]\nImage=x\nNetwork=none\nVolume=/srv/mail:/data\nUser=990\nGroup=991\nUserNS=host\nDropCapability=all\nNoNewPrivileges=true\n" +
		"\n[Service]\nRestart=always\nSlice=herald-mail.slice\nRestrictNamespaces=~user\n"
	if got := plan.units["mail.container"]; got != want {
		t.Errorf("rendered:\n%s\nwant:\n%s", got, want)
	}
	if strings.Join(plan.hostPaths, ",") != "/srv/mail" {
		t.Errorf("hostPaths = %v", plan.hostPaths)
	}
}

// Quadlet itself must accept every key the helper adds; the rendered units
// go through Podman's generator here when it is installed.
func TestPlanQuadlet_GeneratorAcceptsRenderedUnits(t *testing.T) {
	gen := ""
	for _, p := range []string{"/usr/lib/podman/quadlet", "/usr/libexec/podman/quadlet"} {
		if _, err := os.Stat(p); err == nil {
			gen = p
		}
	}
	if gen == "" {
		t.Skip("quadlet not installed")
	}
	plan, err := planQuadlet("mail", unitsWith("Volume=mail-data.volume:/data"), "990", "991")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "systemd", "herald")
	if err := replaceDir(filepath.Join(dir, "mail"), plan.units); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	cmd := exec.Command(gen, out)
	cmd.Env = append(os.Environ(), "QUADLET_UNIT_DIRS="+filepath.Join(dir, "mail"))
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("quadlet: %v: %s", err, b)
	}
	svc, err := os.ReadFile(filepath.Join(out, "mail.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--user 990:991", "--userns host", "--cap-drop all", "--security-opt=no-new-privileges", "Slice=herald-mail.slice", "RestrictNamespaces=~user"} {
		if !strings.Contains(string(svc), want) {
			t.Errorf("generated service lacks %q:\n%s", want, svc)
		}
	}
	net, err := os.ReadFile(filepath.Join(out, "mail-network.service"))
	if err != nil || !strings.Contains(string(net), "--interface-name="+bridgeName("mail", "mail.network")) {
		t.Errorf("generated network lacks the bridge name: %v\n%s", err, net)
	}
	vol, err := os.ReadFile(filepath.Join(out, "mail-data-volume.service"))
	if err != nil || !strings.Contains(string(vol), "uid=990") {
		t.Errorf("generated volume lacks the owner: %v\n%s", err, vol)
	}
}

func TestCheckHostPath(t *testing.T) {
	top := t.TempDir()
	if err := os.Chmod(top, 0755); err != nil {
		t.Fatal(err)
	}
	me := os.Getuid()
	mk := func(rel string, mode os.FileMode) string {
		p := filepath.Join(top, rel)
		if err := os.MkdirAll(p, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := mk("srv/mail/data", 0700) // the source itself may be private to the stack
	if err := checkHostPath(good, top, me); err != nil {
		t.Errorf("good path refused: %v", err)
	}
	if err := checkHostPath(good, top, me+1); !errors.Is(err, errRefused) {
		t.Errorf("parent of another owner: err = %v, want refused", err)
	}
	writable := mk("tmp/data", 0755)
	if err := os.Chmod(filepath.Dir(writable), 0777); err != nil {
		t.Fatal(err)
	}
	if err := checkHostPath(writable, top, me); !errors.Is(err, errRefused) {
		t.Errorf("world-writable parent: err = %v, want refused", err)
	}
	hidden := mk("root/secret", 0755)
	if err := os.Chmod(filepath.Dir(hidden), 0700); err != nil {
		t.Fatal(err)
	}
	if err := checkHostPath(hidden, top, me); !errors.Is(err, errRefused) {
		t.Errorf("parent others cannot search: err = %v, want refused", err)
	}
	link := filepath.Join(top, "srv", "link")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if err := checkHostPath(link, top, me); !errors.Is(err, errRefused) {
		t.Errorf("symlink: err = %v, want refused", err)
	}
	if err := checkHostPath(filepath.Join(top, "missing"), top, me); !errors.Is(err, errRefused) {
		t.Errorf("missing path: err = %v, want refused", err)
	}
}

func TestReplaceDir_FailedStagingKeepsInstalledUnits(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "systemd", "herald", "mail")
	if err := replaceDir(dir, map[string]string{"mail.container": "old"}); err != nil {
		t.Fatal(err)
	}
	if err := replaceDir(dir, map[string]string{"mail.container": "new", "missing/mail.network": ""}); err == nil {
		t.Fatal("accepted a unit it could not write")
	}
	if got := readLog(t, filepath.Join(dir, "mail.container")); got != "old" {
		t.Fatalf("installed unit: got %q, want old", got)
	}
	if err := replaceDir(dir, map[string]string{"web.container": "new"}); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{dir: "web.container", base: "systemd"} {
		files, err := os.ReadDir(path)
		if err != nil || len(files) != 1 || files[0].Name() != want {
			t.Errorf("%s: got %v, %v, want only %s", path, files, err, want)
		}
	}
}

// Quadlet creates a network only when it is missing. A changed unit must still
// reach the network, or an approved Internal=true protects nothing.
func TestApplyQuadlet_RecreatesAChangedNetwork(t *testing.T) {
	log := fakeBin(t)
	rt := newRuntime(t, newStore(t))
	networks := filepath.Join(t.TempDir(), "networks") // what Podman has
	podman := "#!/bin/sh\necho \"podman $*\" >> " + log + "\ncase \"$*\" in 'network ls'*) cat " + networks + ";; esac\n"
	if err := os.WriteFile(filepath.Join(filepath.Dir(log), "podman"), []byte(podman), 0755); err != nil {
		t.Fatal(err)
	}
	apply := func(settings string, fresh bool) string {
		t.Helper()
		if err := os.WriteFile(log, nil, 0644); err != nil {
			t.Fatal(err)
		}
		if err := rt.applyQuadlet(t.Context(), QuadletApply{Stack: "mail", Fresh: fresh, Units: map[string]string{
			"mail.container": strings.Replace(container, "Network=none", "Network=mail.network", 1), "mail.network": "[Network]\n" + settings}}); err != nil {
			t.Fatal(err)
		}
		// As Podman does, keep the labels of the network that exists.
		if calls := readLog(t, log); strings.Contains(calls, "network rm") || settings == "" {
			unit := readLog(t, filepath.Join(rt.QuadletDir, "mail", "mail.network"))
			_, label, _ := strings.Cut(unit, "Label="+networkLabel+"=")
			label, _, _ = strings.Cut(label, "\n")
			put := `[{"name":"systemd-mail","labels":{"` + networkLabel + `":"` + label + `"}},{"name":"systemd-other"}]`
			if err := os.WriteFile(networks, []byte(put), 0644); err != nil {
				t.Fatal(err)
			}
		}
		return readLog(t, log)
	}
	if err := os.WriteFile(networks, []byte("[]"), 0644); err != nil {
		t.Fatal(err)
	}
	if calls := apply("", true); strings.Contains(calls, "network rm") {
		t.Errorf("first deploy removed a network:\n%s", calls)
	}
	if calls := apply("", true); strings.Contains(calls, "network rm") {
		t.Errorf("an unchanged network was removed:\n%s", calls)
	}
	calls := apply("Internal=true\n", true)
	stop, rm, start := strings.Index(calls, "systemctl stop mail.service mail-network.service\n"), strings.Index(calls, "podman network rm systemd-mail\n"), strings.Index(calls, "systemctl restart mail.service\n")
	if stop < 0 || rm < stop || start < rm {
		t.Errorf("want stop, remove, start for a changed network:\n%s", calls)
	}
	if calls := apply("Internal=true\n", true); strings.Contains(calls, "network rm") {
		t.Errorf("the new network was removed again:\n%s", calls)
	}
	// Herald 6.0.0 wrote no label. An app release must not take the database down for it.
	if err := os.WriteFile(networks, []byte(`[{"name":"systemd-mail"}]`), 0644); err != nil {
		t.Fatal(err)
	}
	if calls := apply("Internal=true\n", false); strings.Contains(calls, "network rm") || strings.Contains(calls, "restart") {
		t.Errorf("an app release touched the network:\n%s", calls)
	}
	if calls := apply("Internal=true\n", true); !strings.Contains(calls, "podman network rm systemd-mail\n") {
		t.Errorf("a deploy kept a network of unknown settings:\n%s", calls)
	}
}
