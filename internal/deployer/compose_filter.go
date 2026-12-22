package deployer

import (
	"bytes"
	"io"
)

// composeFilterWriter drops per-layer pull chatter (`<hex> Pulling fs layer`,
// Waiting, Downloading, Extracting, Pull complete, …) from docker compose's
// `--progress plain` output. Image/Network/Volume/Container lines pass through.
type composeFilterWriter struct {
	w   io.Writer
	buf []byte
}

func (f *composeFilterWriter) Write(p []byte) (int, error) {
	// In daemon context the UI is ui.Nop(), whose StreamWriter() returns nil; there
	// is no stream to forward to, so discard. Never deref a nil w (was a SIGSEGV).
	if f.w == nil {
		return len(p), nil
	}
	f.buf = append(f.buf, p...)
	for {
		idx := bytes.IndexByte(f.buf, '\n')
		if idx < 0 {
			break
		}
		line := f.buf[:idx]
		f.buf = f.buf[idx+1:]
		if skipComposeLine(line) {
			continue
		}
		if _, err := f.w.Write(append(append([]byte{}, line...), '\n')); err != nil {
			return len(p), err
		}
	}
	return len(p), nil
}

func (f *composeFilterWriter) Flush() {
	if f.w != nil && len(f.buf) > 0 && !skipComposeLine(f.buf) {
		f.w.Write(append(f.buf, '\n'))
	}
	f.buf = f.buf[:0]
}

func skipComposeLine(line []byte) bool {
	s := bytes.TrimSpace(line)
	if len(s) < 12 {
		return false
	}
	// Layer progress lines start with a short hex id followed by a space.
	i := 0
	for i < len(s) && i < 16 && isHex(s[i]) {
		i++
	}
	if i < 8 || i >= len(s) || s[i] != ' ' {
		return false
	}
	rest := s[i+1:]
	for _, prefix := range layerNoisePrefixes {
		if bytes.HasPrefix(rest, prefix) {
			return true
		}
	}
	return false
}

var layerNoisePrefixes = [][]byte{
	[]byte("Pulling fs layer"),
	[]byte("Waiting"),
	[]byte("Downloading"),
	[]byte("Verifying Checksum"),
	[]byte("Download complete"),
	[]byte("Extracting"),
	[]byte("Pull complete"),
	[]byte("Already exists"),
}

func isHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f') || (b >= 'A' && b <= 'F')
}
