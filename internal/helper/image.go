package helper

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// The host opts in one existing Podman unit at a time. Its root-owned
// environment file fixes the repository. Only the digest can change.
const (
	OpImageApply = "/v1/image/apply"
	OpImageDown  = "/v1/image/down"
)

type ImageApply struct {
	Stack string `json:"stack"`
	Image string `json:"image"`
}

var imagePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]+(/[a-z0-9][a-z0-9._-]*)+@sha256:[a-f0-9]{64}$`)

func ValidImage(image string) bool {
	registry, _, _ := strings.Cut(image, "/")
	return len(image) <= 320 && strings.Contains(registry, ".") && imagePattern.MatchString(image)
}

func (c *Client) ApplyImage(ctx context.Context, in ImageApply) error {
	_, err := call[ImageApply, Done](ctx, c, OpImageApply, in)
	return err
}

func (c *Client) DownImage(ctx context.Context, name string) error {
	_, err := call[StackCall, Done](ctx, c, OpImageDown, StackCall{Stack: name})
	return err
}

func (s *Server) imageRoutes(mux *http.ServeMux) {
	rt := s.Runtime
	mux.HandleFunc("POST "+OpImageApply, handle(s.Logger, OpImageApply, func(c caller, in ImageApply) (Done, error) {
		return Done{}, rt.guard(c, in.Stack, func() error { return rt.image(context.Background(), in, false) })
	}))
	mux.HandleFunc("POST "+OpImageDown, handle(s.Logger, OpImageDown, func(c caller, in StackCall) (Done, error) {
		return Done{}, rt.guard(c, in.Stack, func() error { return rt.image(context.Background(), ImageApply{Stack: in.Stack}, true) })
	}))
}

func (rt *Runtime) image(ctx context.Context, in ImageApply, down bool) error {
	unit := "herald.image-" + in.Stack + ".service"
	path := filepath.Join(filepath.Dir(rt.PinFile), "images", in.Stack+".env")
	for _, f := range []string{path, filepath.Join(rt.UnitDir, unit)} {
		info, err := os.Lstat(f)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
			return refuse("provision the protected environment file and %s first", unit)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	current, ok := strings.CutPrefix(strings.TrimSuffix(string(data), "\n"), "HERALD_IMAGE=")
	if !ok || !ValidImage(current) {
		return refuse("invalid host image for %s", unit)
	}
	if down {
		return run(ctx, "systemctl", "disable", "--now", unit)
	}
	repo, _, _ := strings.Cut(current, "@")
	if !ValidImage(in.Image) || !strings.HasPrefix(in.Image, repo+"@") {
		return refuse("image must pin the provisioned repository by digest")
	}
	pull, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	if exec.CommandContext(pull, "podman", "image", "exists", in.Image).Run() != nil && exec.CommandContext(pull, "podman", "pull", in.Image).Run() != nil {
		return errors.New("cannot fetch pinned image, existing service unchanged")
	}
	if err := writeFileAtomic(path, []byte("HERALD_IMAGE="+in.Image+"\n"), 0600); err != nil {
		return err
	}
	if err := run(ctx, "systemctl", "enable", unit); err != nil {
		return err
	}
	if err := rt.start(ctx, unit); err != nil {
		return errors.New(unit + " failed, inspect the service journal on the host")
	}
	return nil
}
