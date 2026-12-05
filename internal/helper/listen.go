package helper

import (
	"fmt"
	"io/fs"
	"net"
	"os"
)

// Listen opens the helper socket at path when systemd did not pass one: for
// a manual run and for tests. A stale socket is replaced; any other file at
// path is an error. The mode lets the socket's group (herald) connect; the
// caller check in ConnContext does the rest.
func Listen(path string) (net.Listener, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode().Type() != fs.ModeSocket {
			return nil, fmt.Errorf("helper socket %s exists and is not a socket; remove it", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("removing stale helper socket: %w", err)
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listening on helper socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0660); err != nil {
		ln.Close()
		return nil, fmt.Errorf("setting helper socket permissions: %w", err)
	}
	return ln, nil
}

// Activated returns the socket systemd passed as file descriptor 3, the first
// one of socket activation.
func Activated() (net.Listener, error) {
	f := os.NewFile(3, "herald-helper.socket")
	ln, err := net.FileListener(f)
	if err != nil {
		return nil, fmt.Errorf("using the socket systemd passed: %w", err)
	}
	f.Close()
	return ln, nil
}
