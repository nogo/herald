package deployer

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/helper"
	"github.com/nogo/herald/internal/ui"
)

// A native stack is a released binary that runs as the system service
// herald-<stack> under DynamicUser, in a sandbox the helper writes. The
// daemon downloads the release and checks its SHA-256 against config.yml;
// the helper stores the binary root-owned and installs the service.

// NativeRuntime is the helper's part of a native deploy. *helper.Client
// implements it.
type NativeRuntime interface {
	UploadNative(ctx context.Context, stack string, binary io.Reader) (string, error)
	ApplyNative(ctx context.Context, in helper.NativeApply) error
	DownNative(ctx context.Context, stack string) error
}

// maxRelease bounds a downloaded release file.
const maxRelease = 512 << 20

// releaseClient downloads releases. Tests replace it.
var releaseClient = &http.Client{Timeout: 10 * time.Minute}

// releaseURL fills in the server's architecture.
func releaseURL(n *config.NativeConfig) string {
	return strings.ReplaceAll(n.URL, "{arch}", runtime.GOARCH)
}

func (d *Deployer) nativeRuntime() (NativeRuntime, error) {
	if d.Native == nil {
		return nil, helper.ErrNoHelper
	}
	return d.Native, nil
}

// upNative is the native runtime's deploy: fetch and verify the release,
// pick the binary, hand it to the helper with the unit's values.
func (d *Deployer) upNative(ctx context.Context, u ui.UI, stackName string, stack config.Stack, inst Instance) error {
	rt, err := d.nativeRuntime()
	if err != nil {
		return err
	}
	n := stack.Native
	var release string
	if err := runStep(u, "Download release", func() error {
		release, err = fetchRelease(ctx, inst.Dir, releaseURL(n), n.SHA256)
		return err
	}); err != nil {
		return err
	}
	var sum string
	if err := runStep(u, "Hand binary to helper", func() error {
		bin, closeBin, err := openBinary(release, n.Binary)
		if err != nil {
			return err
		}
		defer closeBin()
		sum, err = rt.UploadNative(ctx, stackName, bin)
		return err
	}); err != nil {
		return err
	}
	allow := append([]string(nil), n.Allow...)
	if stack.Domain != "" && !d.Config.Load().Server.ProxyIsQuadlet() {
		// The Docker Caddy reaches the host from its bridge network, which the
		// service's address filter would otherwise drop.
		subnet, err := caddySubnet(ctx)
		if err != nil {
			return err
		}
		allow = append(allow, subnet)
	}
	return runStep(u, "Apply as "+helper.NativeService(stackName), func() error {
		return rt.ApplyNative(ctx, helper.NativeApply{
			Stack: stackName, Binary: sum, Args: n.Args, Env: n.Env,
			Allow: allow, Interfaces: n.Interfaces, Secrets: stack.Secrets, Limits: stack.Limits,
		})
	})
}

// fetchRelease downloads url into dir as release-<sha256> and checks its
// hash, unless that file is already there from an earlier deploy. Older
// release files are removed. It returns the file's path.
func fetchRelease(ctx context.Context, dir, url, want string) (string, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("creating %s: %w", dir, err)
	}
	dst := filepath.Join(dir, "release-"+want)
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", url, err)
	}
	resp, err := releaseClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading %s: %s", url, resp.Status)
	}
	f, err := os.CreateTemp(dir, ".release-")
	if err != nil {
		return "", fmt.Errorf("storing release: %w", err)
	}
	defer os.Remove(f.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, maxRelease+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("downloading %s: %w", url, err)
	}
	if n > maxRelease {
		return "", fmt.Errorf("downloading %s: larger than %d MB", url, maxRelease>>20)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return "", fmt.Errorf("release %s has SHA-256 %s, config.yml pins %s; nothing changed", url, got, want)
	}
	if err := os.Rename(f.Name(), dst); err != nil {
		return "", fmt.Errorf("storing release: %w", err)
	}
	if old, _ := filepath.Glob(filepath.Join(dir, "release-*")); len(old) > 0 {
		for _, p := range old {
			if p != dst {
				os.Remove(p)
			}
		}
	}
	return dst, nil
}

// openBinary returns the executable of a release: the file itself when
// inArchive is empty, else that entry of the .tar.gz.
func openBinary(release, inArchive string) (io.Reader, func(), error) {
	f, err := os.Open(release)
	if err != nil {
		return nil, nil, fmt.Errorf("opening release: %w", err)
	}
	if inArchive == "" {
		return f, func() { f.Close() }, nil
	}
	gz, err := gzip.NewReader(f)
	if err != nil {
		f.Close()
		return nil, nil, fmt.Errorf("release is not a .tar.gz (set native.binary only for archives): %w", err)
	}
	tr := tar.NewReader(gz)
	want := path.Clean(inArchive)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			f.Close()
			return nil, nil, fmt.Errorf("release has no file %q", inArchive)
		}
		if err != nil {
			f.Close()
			return nil, nil, fmt.Errorf("reading release archive: %w", err)
		}
		if h.Typeflag == tar.TypeReg && path.Clean(strings.TrimPrefix(h.Name, "./")) == want {
			return tr, func() { f.Close() }, nil
		}
	}
}

// caddySubnet is the subnet of the Docker network that carries the Docker
// Caddy's traffic.
func caddySubnet(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", "network", "inspect", "caddy", "--format", "{{range .IPAM.Config}}{{.Subnet}} {{end}}").Output()
	if err != nil {
		return "", fmt.Errorf("reading the caddy network's subnet (the Docker Caddy must reach the native stack): %w", err)
	}
	for _, s := range strings.Fields(string(out)) {
		if !strings.Contains(s, ":") { // the IPv4 range Caddy uses
			return s, nil
		}
	}
	return "", errors.New("the caddy network has no IPv4 subnet")
}

// downNative stops the stack's service and removes its unit.
func (d *Deployer) downNative(ctx context.Context, u ui.UI, stackName string) error {
	rt, err := d.nativeRuntime()
	if err != nil {
		return err
	}
	return runStep(u, "Stop service", func() error { return rt.DownNative(ctx, stackName) })
}
