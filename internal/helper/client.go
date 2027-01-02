package helper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/sockhttp"
)

// Default paths of a helper set up by herald install.
const (
	DefaultSocket     = "/run/herald/helper.sock"
	DefaultDir        = "/var/lib/herald"
	DefaultQuadletDir = "/etc/containers/systemd/herald"
)

// Client calls the helper's runtime operations. The worker and the pin
// commands use it. Root changes secrets in the store itself, without a call.
type Client struct {
	http *http.Client
}

// ErrNoHelper is returned by Dial when no helper listens.
var ErrNoHelper = errors.New("the herald helper does not listen; check herald-helper.socket")

// Dial returns a client for the helper at socket, or ErrNoHelper if the
// socket does not exist.
func Dial(socket string) (*Client, error) {
	if _, err := os.Stat(socket); err != nil {
		return nil, ErrNoHelper
	}
	// Restarting a stack may pull images; the helper bounds each command.
	return &Client{http: sockhttp.Client(socket, 30*time.Minute)}, nil
}

func call[In any, Out any](ctx context.Context, c *Client, op string, in In) (Out, error) {
	out, err := sockhttp.Post[In, Out](ctx, c.http, op, in)
	if err != nil {
		return out, fmt.Errorf("herald helper: %w", err)
	}
	return out, nil
}

// ResolveSecrets returns the values of a Compose stack by name. The helper
// refuses it to a worker without Docker access.
func (c *Client) ResolveSecrets(ctx context.Context, stack string, wanted config.Secrets) (map[string]string, error) {
	out, err := call[SecretsCall, SecretValues](ctx, c, OpSecretsResolve, SecretsCall{Stack: stack, Secrets: wanted})
	return out.Env, err
}

// PrepareQuadlet runs every check of ApplyQuadlet and pulls the images, and
// leaves the installed units alone.
func (c *Client) PrepareQuadlet(ctx context.Context, in QuadletApply) error {
	_, err := call[QuadletApply, Done](ctx, c, OpQuadletPrepare, in)
	return err
}

// ApplyQuadlet installs a stack's units and secrets as its own user and
// restarts it.
func (c *Client) ApplyQuadlet(ctx context.Context, in QuadletApply) error {
	_, err := call[QuadletApply, Done](ctx, c, OpQuadletApply, in)
	return err
}

// DownQuadlet stops a stack and removes its units. Its user, volumes and
// secrets stay.
func (c *Client) DownQuadlet(ctx context.Context, stack string) error {
	_, err := call[StackCall, Done](ctx, c, OpQuadletDown, StackCall{Stack: stack})
	return err
}

// Pin sets whether the worker may change the stack. Root only. It stores a pin
// for a stack that is not installed too, because that one may be stopped.
func (c *Client) Pin(ctx context.Context, stack string, pinned bool) (PinState, error) {
	return call[PinCall, PinState](ctx, c, OpPin, PinCall{Stack: stack, Pinned: pinned})
}

// UploadNative sends a native stack's binary and returns the SHA-256 the
// helper stored it under.
func (c *Client) UploadNative(ctx context.Context, stack string, binary io.Reader) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://socket"+OpNativeBinary+"?stack="+url.QueryEscape(stack), binary)
	if err != nil {
		return "", fmt.Errorf("herald helper: %w", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("herald helper: uploading binary: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("herald helper: reading reply: %w", err)
	}
	var out struct {
		SHA256 string `json:"sha256"`
		Error  string `json:"error"`
	}
	_ = json.Unmarshal(data, &out)
	if resp.StatusCode/100 != 2 {
		if out.Error == "" {
			out.Error = resp.Status
		}
		return "", fmt.Errorf("herald helper: uploading binary: %s", out.Error)
	}
	return out.SHA256, nil
}

// ApplyNative installs or updates a native stack's service and credentials
// and restarts it.
func (c *Client) ApplyNative(ctx context.Context, in NativeApply) error {
	_, err := call[NativeApply, Done](ctx, c, OpNativeApply, in)
	return err
}

// DownNative stops and disables a native stack's service and removes its
// unit. Its state, credentials and binaries stay.
func (c *Client) DownNative(ctx context.Context, stack string) error {
	_, err := call[StackCall, Done](ctx, c, OpNativeDown, StackCall{Stack: stack})
	return err
}
