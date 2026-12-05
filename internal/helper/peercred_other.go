//go:build !linux

package helper

import "net"

// peerUID cannot identify a peer outside Linux, so every caller is unknown
// and refused. The helper runs only on Linux servers; the binary still builds
// elsewhere for the CLI.
func peerUID(net.Conn) int { return -1 }
