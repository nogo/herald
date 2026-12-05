package secrets

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/sockhttp"
)

// The root helper serves the store over a Unix socket. Each operation is
// POST <op path> with a Call body, answered by a Reply. The helper decides
// from the caller's uid what it may do; this side only carries the call.
const (
	OpGet         = "/v1/secrets/get"
	OpSet         = "/v1/secrets/set"
	OpSetIfAbsent = "/v1/secrets/set-if-absent"
	OpDelete      = "/v1/secrets/delete"
	OpList        = "/v1/secrets/list"
	OpMissing     = "/v1/secrets/missing"
	OpResolve     = "/v1/secrets/resolve"
	OpHealth      = "/v1/secrets/health"
)

// Call is the body of a secrets operation.
type Call struct {
	Key   string             `json:"key,omitempty"`
	Value string             `json:"value,omitempty"`
	Refs  []config.SecretRef `json:"refs,omitempty"`
}

// Reply is the answer to a secrets operation. Error is set, with a non-2xx
// status, when the operation failed or was refused.
type Reply struct {
	Value   string            `json:"value,omitempty"`
	Written bool              `json:"written,omitempty"`
	Keys    []string          `json:"keys,omitempty"`
	Missing []string          `json:"missing,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Docker  map[string]string `json:"docker,omitempty"`
	Error   string            `json:"error,omitempty"`
}

// NewRemoteStore returns a Store whose calls go to the helper listening on
// socket. Use it wherever the helper runs: it, not this process, holds the
// key and decides which values this caller may see.
func NewRemoteStore(socket string) *Store {
	return &Store{remote: &remote{client: sockhttp.Client(socket, 30*time.Second)}}
}

// NewRemoteStoreClient is NewRemoteStore over a ready client, for tests and
// callers that share one client.
func NewRemoteStoreClient(client *http.Client) *Store {
	return &Store{remote: &remote{client: client}}
}

type remote struct {
	client *http.Client
}

func (r *remote) call(op string, in Call) (Reply, error) {
	out, err := sockhttp.Post[Call, Reply](context.Background(), r.client, op, in)
	if err != nil {
		return out, fmt.Errorf("herald helper: %w", err)
	}
	return out, nil
}
