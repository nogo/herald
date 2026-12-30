package helper

import (
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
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
	mux.HandleFunc("POST "+OpImageApply, handle(s.Logger, OpImageApply, func(ctx context.Context, c caller, in ImageApply) (Done, error) {
		return Done{}, rt.guard(ctx, c, in.Stack, func() error { return rt.image(ctx, in, false) })
	}))
	mux.HandleFunc("POST "+OpImageDown, handle(s.Logger, OpImageDown, func(ctx context.Context, c caller, in StackCall) (Done, error) {
		return Done{}, rt.guard(ctx, c, in.Stack, func() error { return rt.image(ctx, ImageApply{Stack: in.Stack}, true) })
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
		return errors.New(unit + " failed; " + OutputHint + "sudo journalctl -u " + unit)
	}
	if in.Image != current {
		rt.pruneHostImages(ctx, repo, current)
	}
	return nil
}

// pruneHostImages removes older untagged images of repo. It keeps the previous
// one and every image a stack pins, because the units start with --pull=never.
// Tagged images belong to the operator. Best effort: a leftover image must not
// fail a running deployment.
func (rt *Runtime) pruneHostImages(ctx context.Context, repo, previous string) {
	ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	keep := []string{previous}
	pins, _ := filepath.Glob(filepath.Join(filepath.Dir(rt.PinFile), "images", "*.env"))
	for _, pin := range pins {
		data, err := os.ReadFile(pin)
		if err != nil {
			return
		}
		image, _ := strings.CutPrefix(strings.TrimSpace(string(data)), "HERALD_IMAGE=")
		if strings.HasPrefix(image, repo+"@") {
			keep = append(keep, image)
		}
	}
	// Compare IDs. Podman may list another digest than the one it pulled,
	// because an index and its platform image have one each.
	for i, image := range keep {
		id, err := exec.CommandContext(ctx, "podman", "image", "inspect", "--format", "{{.Id}}", image).Output()
		if err != nil {
			return
		}
		keep[i] = strings.TrimSpace(string(id))
	}
	out, err := exec.CommandContext(ctx, "podman", "image", "ls", "--no-trunc", "--filter", "reference="+repo, "--format", "{{.ID}} {{.Repository}} {{.Tag}}").Output()
	if err != nil {
		return
	}
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) != 3 || f[1] != repo || f[2] != "<none>" {
			continue
		}
		if id := strings.TrimPrefix(f[0], "sha256:"); !slices.Contains(keep, id) {
			_ = run(ctx, "podman", "image", "rm", id)
		}
	}
}
