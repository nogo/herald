// Package sockhttp carries JSON calls over HTTP on a Unix socket: the herald
// daemon and CLI use it to reach the root helper. It knows nothing about
// what the calls mean.
package sockhttp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

// ErrRefused is wrapped by the error for a 403 reply: the server understood
// the call and the caller may not make it.
var ErrRefused = errors.New("refused")

// Connect runs every dial. The server sees who connects, so a command that root
// started and that works as another user becomes root here for the dial alone.
var Connect = func(dial func() (net.Conn, error)) (net.Conn, error) { return dial() }

// Client returns an HTTP client that sends every request to the Unix socket
// at path, whatever the URL's host. Proxies never apply.
func Client(path string, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
			// Callers dial a client per call or keep one for months. An idle
			// connection of a dropped client would stay open for ever.
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return Connect(func() (net.Conn, error) { return d.DialContext(ctx, "unix", path) })
			},
		},
	}
}

// Post sends in as JSON to op (a path such as "/v1/secrets/get") and decodes
// the reply into Out. A non-2xx reply becomes an error carrying the server's
// {"error": ...} message; a 403 wraps ErrRefused.
func Post[In any, Out any](ctx context.Context, client *http.Client, op string, in In) (Out, error) {
	var out Out
	body, err := json.Marshal(in)
	if err != nil {
		return out, fmt.Errorf("encoding call %s: %w", op, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://socket"+op, bytes.NewReader(body))
	if err != nil {
		return out, fmt.Errorf("creating call %s: %w", op, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return out, fmt.Errorf("calling %s: %w", op, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return out, fmt.Errorf("reading reply to %s: %w", op, err)
	}
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = resp.Status
		}
		if resp.StatusCode == http.StatusForbidden {
			return out, fmt.Errorf("%w: %s", ErrRefused, e.Error)
		}
		return out, errors.New(e.Error)
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return out, fmt.Errorf("decoding reply to %s: %w", op, err)
	}
	return out, nil
}

// WriteJSON answers with v as JSON and the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError answers with {"error": msg} and the given status.
func WriteError(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, map[string]string{"error": msg})
}

// ReadJSON decodes a request body of at most 16 MB into v.
func ReadJSON(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 16<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("decoding call: %w", err)
	}
	return nil
}
