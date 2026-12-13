package bootstrap

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/helper"
)

// LocalRemoteCommands gives the operator one remote command per reachable network.
// The remotes log in as the bare repo's owner, the herald user: its hooks
// then run as the account that can already edit them, never as the operator.
func LocalRemoteCommands(dataDir string) []string {
	name, _ := os.Hostname()
	interfaces, _ := net.Interfaces()
	return remoteCommands(name, bareRepoOwner(dataDir), dataDir, remoteHosts(name, interfaces, func(iface net.Interface) ([]net.Addr, error) { return iface.Addrs() }))
}

// bareRepoOwner names the user that owns the bare repo, or the current user
// when the owner cannot be read.
func bareRepoOwner(dataDir string) string {
	if info, err := os.Stat(config.DataDir(dataDir).BareRepo()); err == nil {
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			if u, err := user.LookupId(strconv.FormatUint(uint64(st.Uid), 10)); err == nil {
				return u.Username
			}
		}
	}
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}

func remoteHosts(name string, interfaces []net.Interface, addresses func(net.Interface) ([]net.Addr, error)) []string {
	hosts := []string{}
	lan, netbird := "", ""
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := addresses(iface)
		for _, addr := range addrs {
			ip, _, err := net.ParseCIDR(addr.String())
			if err != nil || ip.To4() == nil || !ip.IsGlobalUnicast() {
				continue
			}
			if iface.Name == "wt0" || strings.HasPrefix(strings.ToLower(iface.Name), "netbird") {
				netbird = ip.String()
			} else if lan == "" {
				lan = ip.String()
			}
		}
	}
	if lan != "" {
		hosts = append(hosts, lan)
	} else {
		hosts = append(hosts, name)
	}
	if netbird != "" {
		hosts = append(hosts, netbird)
	}
	return hosts
}

func remoteCommands(name, operator, dataDir string, hosts []string) []string {
	absolute, _ := filepath.Abs(config.DataDir(dataDir).BareRepo())
	commands := []string{}
	for _, host := range hosts {
		remote := url.URL{Scheme: "ssh", User: url.User(operator), Host: host, Path: absolute}
		commands = append(commands, "git remote add "+name+" "+remote.String())
	}
	return commands
}

// NothingPushed checks the bare repo itself, rather than a clone that may be stale.
func NothingPushed(ctx context.Context, dataDir string) bool {
	bare := config.DataDir(dataDir).BareRepo()
	if _, err := os.Stat(filepath.Join(bare, "HEAD")); err != nil {
		return false
	}
	out, err := exec.CommandContext(ctx, "git", "-c", "safe.directory=*", "-C", bare, "for-each-ref", "--count=1", "--format=%(objectname)").Output()
	return err == nil && strings.TrimSpace(string(out)) == ""
}

// defaultServicesDir is where stacks live on a bare-initialised server until
// the first pushed config.yml says otherwise. It is DEPLOY_DIR in
// scripts/install.sh: the systemd unit lets Herald write only there and in the
// data dir, so any other default fails the first deploy.
const defaultServicesDir = "/opt/deploy"

// PendingConfig stands in for config.yml on a bare-initialised server that has
// received no push yet, so herald serve can run and wait for the first one. It
// is not validated: maintenance stops at the missing config.yml before it
// starts Caddy or deploys. ok is false once anything has been pushed.
func PendingConfig(ctx context.Context, dataDir string) (cfg *config.Config, ok bool) {
	if !NothingPushed(ctx, dataDir) {
		return nil, false
	}
	name, _ := os.Hostname()
	return &config.Config{Server: config.Server{Name: name, ServicesDir: defaultServicesDir, Port: config.DefaultPort}}, true
}

func printBareCompletion(w io.Writer, opts BareOptions, remotes []string) {
	name, _ := os.Hostname()
	services := opts.ServicesDir
	if services == "" {
		services = defaultServicesDir
	}
	fmt.Fprintln(w, "Herald initialized successfully!\n\nOn your laptop, choose one remote (LAN or NetBird):")
	for _, command := range remotes {
		fmt.Fprintln(w, "  "+command)
	}
	fmt.Fprintf(w, "\nPush an existing server repo with config.yml:\n  git push %s HEAD:main\n", name)
	// Without Docker, the default caddy-docker-proxy cannot start once a domain
	// appears, so the starter config picks the Quadlet Caddy up front.
	proxy := ""
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := CheckDocker(ctx); err != nil {
		proxy = "  proxy: quadlet   # no Docker access: Caddy runs as a Quadlet unit\n"
	}
	fmt.Fprintf(w, "\nOr start a new repo on your laptop:\n  mkdir server && cd server\n  git init -b main\n  cat > config.yml <<'EOF'\nserver:\n  name: %q\n  services_dir: %q\n  acme_email: ops@example.com\n%sEOF\n", name, services, proxy)
	fmt.Fprintln(w, "  # Replace acme_email with your email; add stacks to config.yml.")
	fmt.Fprintln(w, "  # Run one of the git remote add commands above here.")
	fmt.Fprintf(w, "  git add config.yml\n  git commit -m 'Configure server'\n  git push %s HEAD:main\n", name)
	fmt.Fprintln(w, "\nOn this server, start the daemon before pushing:\n  sudo systemctl enable --now herald\nCheck that a push landed:\n  herald status")
	storeDir := opts.DataDir
	if _, err := os.Stat(helper.DefaultSocket); err == nil {
		storeDir = helper.DefaultDir
	}
	fmt.Fprintf(w, "\nOnly on-server copies to add to backups:\n  Bare repo: %s\n  Age store: %s and %s (keep the key with the encrypted store)\n", config.DataDir(opts.DataDir).BareRepo(), filepath.Join(storeDir, "age.key"), filepath.Join(storeDir, "secrets.age"))
}
