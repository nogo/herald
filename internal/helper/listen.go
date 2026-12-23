package helper

import (
	"fmt"
	"net"
	"os"

	"github.com/nogo/herald/internal/sockhttp"
)

// Listen opens the helper socket at path when systemd did not pass one: for
// a manual run and for tests. The mode lets the socket's group (herald)
// connect; the caller check in ConnContext does the rest.
func Listen(path string) (net.Listener, error) {
	return sockhttp.Listen("helper", path, 0660)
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
