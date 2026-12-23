package cmd

import (
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/nogo/herald/internal/sockhttp"
)

// Only root can change its user, so run this one as root in a container:
// go test -c ./cmd, then podman run with -test.run ActAsOwner.
func TestActAsOwner(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	if dir := os.Getenv("HERALD_TEST_OWNED_DIR"); dir != "" {
		dataDir = dir
		if err := actAsOwner(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("/etc/planted", nil, 0644); err == nil {
			t.Error("still writes as root")
		}
		if err := os.WriteFile(filepath.Join(dir, "own"), nil, 0644); err != nil {
			t.Error(err)
		}
		out, err := exec.Command("sh", "-c", "grep -E '^(Uid|CapEff|CapPrm)' /proc/self/status").Output()
		if err != nil || strings.Contains(string(out), "\t0\t") || strings.Contains(string(out), "\t0\n") || strings.Count(string(out), "0000000000000000") != 2 {
			t.Errorf("a program it starts has root left: %v\n%s", err, out)
		}
		conn, err := sockhttp.Connect(func() (net.Conn, error) { return net.Dial("unix", filepath.Join(dir, "sock")) })
		if err != nil {
			t.Fatal(err)
		}
		conn.Close()
		if os.Geteuid() == 0 {
			t.Error("root again after connecting")
		}
		return
	}

	nobody, err := user.Lookup("nobody")
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := strconv.Atoi(nobody.Uid)
	dir := t.TempDir()
	os.Chmod(filepath.Dir(dir), 0755)
	l, err := net.Listen("unix", filepath.Join(dir, "sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := os.Chown(dir, uid, -1); err != nil {
		t.Fatal(err)
	}
	peer := make(chan string, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			peer <- err.Error()
			return
		}
		defer c.Close()
		raw, _ := c.(*net.UnixConn).SyscallConn()
		raw.Control(func(fd uintptr) {
			cred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
			peer <- fmt.Sprint(cred.Uid, err)
		})
	}()
	child := exec.Command(os.Args[0], "-test.run=^TestActAsOwner$")
	child.Env = append(os.Environ(), "HERALD_TEST_OWNED_DIR="+dir)
	if out, err := child.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if got := <-peer; got != "0 <nil>" {
		t.Errorf("the helper would see caller %s, want root", got)
	}
}
