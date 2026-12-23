package deployer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/helper"
)

type fakeNative struct {
	RootHelper // nil: a native stack calls nothing else
	uploaded   []byte
	applied    []helper.NativeApply
	downed     []string
}

func (f *fakeNative) MayDeploy(context.Context, string) error { return nil }

func (f *fakeNative) UploadNative(_ context.Context, _ string, r io.Reader) (string, error) {
	data, err := io.ReadAll(r)
	f.uploaded = data
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), err
}

func (f *fakeNative) ApplyNative(_ context.Context, in helper.NativeApply) error {
	f.applied = append(f.applied, in)
	return nil
}

func (f *fakeNative) DownNative(_ context.Context, stack string) error {
	f.downed = append(f.downed, stack)
	return nil
}

func targz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		tw.Write([]byte(content))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// nativeEnv serves release at /anvil_linux_<arch>.tar.gz and returns a
// deployer with a native stack "anvil" pinned to pin.
func nativeEnv(t *testing.T, release []byte, pin string) (*Deployer, *fakeNative, *int) {
	t.Helper()
	e := newPipelineEnv(t)
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if !strings.HasPrefix(r.URL.Path, "/anvil_linux_") {
			http.NotFound(w, r)
			return
		}
		w.Write(release)
	}))
	t.Cleanup(srv.Close)
	saved := releaseClient
	releaseClient = srv.Client()
	t.Cleanup(func() { releaseClient = saved })

	d := e.deployer(map[string]config.Stack{"anvil": {
		Runtime: config.RuntimeNative,
		Native: &config.NativeConfig{
			URL: srv.URL + "/anvil_linux_{arch}.tar.gz", SHA256: pin, Binary: "anvil",
			Args: []string{"--listen", "127.0.0.1:8640"}, Allow: []string{"100.64.0.5"},
		},
		Secrets: []config.SecretRef{{Key: "anvil/session", Type: "env", Target: "ANVIL_SESSION_SECRET", Generate: "hex"}},
	}})
	fn := &fakeNative{}
	d.Helper = fn
	return d, fn, &hits
}

func TestDeploy_NativeStack(t *testing.T) {
	release := targz(t, map[string]string{"README.md": "x", "anvil": "ELF anvil v1"})
	d, fn, hits := nativeEnv(t, release, sha(release))

	if err := deploy(d, "anvil"); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if string(fn.uploaded) != "ELF anvil v1" {
		t.Errorf("uploaded %q, want the binary from the archive", fn.uploaded)
	}
	if len(fn.applied) != 1 {
		t.Fatalf("applies = %d", len(fn.applied))
	}
	got := fn.applied[0]
	if got.Binary != sha([]byte("ELF anvil v1")) || strings.Join(got.Args, " ") != "--listen 127.0.0.1:8640" || strings.Join(got.Allow, ",") != "100.64.0.5" {
		t.Errorf("apply = %+v", got)
	}
	if len(got.Secrets) != 1 || got.Secrets[0].Key != "anvil/session" {
		t.Errorf("secrets = %+v; references only", got.Secrets)
	}

	// A redeploy of the same pin reuses the downloaded release.
	if err := deploy(d, "anvil"); err != nil {
		t.Fatalf("second Deploy: %v", err)
	}
	if *hits != 1 {
		t.Errorf("downloads = %d, want 1", *hits)
	}
}

func TestDeploy_NativeChecksumMismatchNeverReachesHelper(t *testing.T) {
	release := targz(t, map[string]string{"anvil": "tampered"})
	d, fn, _ := nativeEnv(t, release, strings.Repeat("0", 64))
	err := deploy(d, "anvil")
	if err == nil || !strings.Contains(err.Error(), "config.yml pins") {
		t.Fatalf("Deploy error = %v, want a checksum mismatch", err)
	}
	if fn.uploaded != nil || len(fn.applied) != 0 {
		t.Error("a mismatched release reached the helper")
	}
}

func TestDeploy_NativeMissingBinaryInArchive(t *testing.T) {
	release := targz(t, map[string]string{"other": "x"})
	d, fn, _ := nativeEnv(t, release, sha(release))
	err := deploy(d, "anvil")
	if err == nil || !strings.Contains(err.Error(), `no file "anvil"`) {
		t.Fatalf("Deploy error = %v", err)
	}
	if len(fn.applied) != 0 {
		t.Error("applied without a binary")
	}
}

func TestDeploy_NativeWithoutHelperFails(t *testing.T) {
	release := targz(t, map[string]string{"anvil": "x"})
	d, _, _ := nativeEnv(t, release, sha(release))
	d.Helper = nil
	if err := deploy(d, "anvil"); !errors.Is(err, helper.ErrNoHelper) {
		t.Fatalf("Deploy error = %v, want ErrNoHelper", err)
	}
}

func TestDown_NativeStack(t *testing.T) {
	release := targz(t, map[string]string{"anvil": "x"})
	d, fn, _ := nativeEnv(t, release, sha(release))
	if err := d.Down(context.Background(), "anvil", false); err != nil {
		t.Fatal(err)
	}
	if strings.Join(fn.downed, ",") != "anvil" {
		t.Errorf("downed = %v", fn.downed)
	}
	if err := d.Down(context.Background(), "anvil", true); err == nil {
		t.Error("removing volumes of a native stack should be refused")
	}
}
