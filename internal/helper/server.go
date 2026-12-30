// Package helper is the root half of herald. It holds the secret store and
// performs the privileged steps of a deploy: creating a stack's Unix user,
// installing its units, handing it its secrets. The herald worker reaches it
// over a Unix socket and is trusted only as far as the policy here allows.
//
// systemd starts `herald helper serve` through herald-helper.socket, which
// herald install sets up.
package helper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"

	"github.com/nogo/herald/internal/secrets"
	"github.com/nogo/herald/internal/sockhttp"
)

// caller is who is on the other end of a connection, from SO_PEERCRED.
type caller int

const (
	callerOther  caller = iota // anyone else: refused
	callerRoot                 // the operator through `sudo herald ...`
	callerWorker               // the herald user: the deploy worker
)

func (c caller) String() string {
	switch c {
	case callerRoot:
		return "root"
	case callerWorker:
		return "herald"
	}
	return "unknown user"
}

// Server answers the helper's operations.
type Server struct {
	Store     *secrets.Store // the root-owned store; must be local, not remote
	WorkerUID int            // uid of the herald user
	// WorkerHasDocker reports whether the herald user may talk to Docker.
	// Such a user is root-equivalent, so withholding secret values from it
	// protects nothing; on a server without Docker it must return false.
	WorkerHasDocker func() bool
	Runtime         *Runtime // privileged runtime steps; nil refuses runtime operations
	Logger          *slog.Logger
}

type callerKey struct{}

// ConnContext records the peer's identity on every request of a connection.
// Set it as http.Server.ConnContext.
func (s *Server) ConnContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, callerKey{}, s.identify(peerUID(c)))
}

func (s *Server) identify(uid int) caller {
	switch uid {
	case 0:
		return callerRoot
	case s.WorkerUID:
		return callerWorker
	}
	return callerOther
}

func callerOf(r *http.Request) caller {
	c, _ := r.Context().Value(callerKey{}).(caller)
	return c
}

// errRefused marks a call the policy forbids; it is answered with 403.
var errRefused = errors.New("refused")

func refuse(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errRefused, fmt.Sprintf(format, a...))
}

// Handler serves every operation.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for op, fn := range map[string]func(caller, secrets.Call) (secrets.Reply, error){
		secrets.OpGet:         s.secretGet,
		secrets.OpSet:         s.secretSet,
		secrets.OpSetIfAbsent: s.secretSetIfAbsent,
		secrets.OpDelete:      s.secretDelete,
		secrets.OpList:        s.secretList,
		secrets.OpResolve:     s.secretResolve,
	} {
		mux.HandleFunc("POST "+op, handle(s.Logger, op, fn))
	}
	s.runtimeRoutes(mux)
	return mux
}

// handle decodes the call, refuses unknown callers, runs fn and writes the
// reply. A policy refusal is 403 and logged with the caller, so a probing
// worker shows up in the journal.
func handle[In any, Out any](logger *slog.Logger, op string, fn func(caller, In) (Out, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c := callerOf(r)
		if c == callerOther {
			sockhttp.WriteError(w, http.StatusForbidden, "only root and the herald user may call the helper")
			return
		}
		var in In
		if err := sockhttp.ReadJSON(r, &in); err != nil {
			sockhttp.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		out, err := fn(c, in)
		switch {
		case errors.Is(err, errRefused):
			logger.Warn("helper refused a call", "op", op, "caller", c.String(), "reason", err)
			// The 403 says refused; the client adds the word back.
			sockhttp.WriteError(w, http.StatusForbidden, strings.TrimPrefix(err.Error(), errRefused.Error()+": "))
		case err != nil:
			sockhttp.WriteError(w, http.StatusInternalServerError, err.Error())
		default:
			sockhttp.WriteJSON(w, http.StatusOK, out)
		}
	}
}

// The secret store belongs to root. A worker that could change a stack secret
// could swap it for a value it knows. It may only resolve the secrets of a
// Compose stack, and only when it is root-equivalent through Docker anyway.
func rootOnly(c caller) error {
	if c == callerRoot {
		return nil
	}
	return refuse("only root may use the secret store; run sudo herald secret")
}

func (s *Server) secretGet(c caller, in secrets.Call) (secrets.Reply, error) {
	if err := rootOnly(c); err != nil {
		return secrets.Reply{}, err
	}
	v, err := s.Store.Get(in.Key)
	return secrets.Reply{Value: v}, err
}

func (s *Server) secretSet(c caller, in secrets.Call) (secrets.Reply, error) {
	if err := rootOnly(c); err != nil {
		return secrets.Reply{}, err
	}
	return secrets.Reply{}, s.Store.Set(in.Key, in.Value)
}

func (s *Server) secretSetIfAbsent(c caller, in secrets.Call) (secrets.Reply, error) {
	if err := rootOnly(c); err != nil {
		return secrets.Reply{}, err
	}
	written, err := s.Store.SetIfAbsent(in.Key, in.Value)
	return secrets.Reply{Written: written}, err
}

func (s *Server) secretDelete(c caller, in secrets.Call) (secrets.Reply, error) {
	if err := rootOnly(c); err != nil {
		return secrets.Reply{}, err
	}
	return secrets.Reply{}, s.Store.Delete(in.Key)
}

func (s *Server) secretList(c caller, in secrets.Call) (secrets.Reply, error) {
	if err := rootOnly(c); err != nil {
		return secrets.Reply{}, err
	}
	keys, err := s.Store.List()
	return secrets.Reply{Keys: keys}, err
}

// secretResolve hands out values, and generates the missing ones that may
// be generated. It serves Compose deploys, which pass the values to docker
// compose as environment variables.
func (s *Server) secretResolve(c caller, in secrets.Call) (secrets.Reply, error) {
	if c != callerRoot && (s.WorkerHasDocker == nil || !s.WorkerHasDocker()) {
		return secrets.Reply{}, refuse("the herald user may not read stack secrets without Docker access")
	}
	env, docker, err := s.Store.Resolve(in.Refs)
	return secrets.Reply{Env: env, Docker: docker}, err
}
