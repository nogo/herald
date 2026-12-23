package sockhttp

import (
	"fmt"
	"io/fs"
	"net"
	"os"
)

// Listen opens the Unix socket at path with the given mode; name says in errors
// which socket it is. A socket left by a process that did not shut down cleanly
// is replaced; any other file at path is an error, not something to delete.
func Listen(name, path string, mode fs.FileMode) (net.Listener, error) {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode().Type() != fs.ModeSocket {
			return nil, fmt.Errorf("%s socket %s exists and is not a socket; remove it", name, path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("removing stale %s socket: %w", name, err)
		}
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("listening on %s socket %s: %w", name, path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		ln.Close()
		return nil, fmt.Errorf("setting %s socket permissions: %w", name, err)
	}
	return ln, nil
}
