// Package helper is the root half of herald. It holds the secret store and
// performs the privileged steps of a deploy: creating a stack's Unix user,
// installing its units, handing it its secrets. The herald daemon reaches it
// over a Unix socket and is trusted only as far as the policy here allows.
//
// Run it as `herald helper serve` under systemd socket activation
// (herald-helper.socket); see scripts/install.sh.
package helper

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"syscall"

	"github.com/nogo/herald/internal/secrets"
	"github.com/nogo/herald/internal/sockhttp"
)

// caller is who is on the other end of a connection, from SO_PEERCRED.
type caller int

const (
	callerOther  caller = iota // anyone else: refused
	callerRoot                 // the operator through `sudo herald ...`
	callerDaemon               // the herald user: daemon and its CLI
)

func (c caller) String() string {
	switch c {
	case callerRoot:
		return "root"
	case callerDaemon:
		return "herald"
	}
	return "unknown user"
}

// Server answers the helper's operations.
type Server struct {
	Store     *secrets.Store // the root-owned store; must be local, not remote
	DaemonUID int            // uid of the herald user
	// DaemonHasDocker reports whether the herald user may talk to Docker.
	// Such a user is root-equivalent, so withholding secret values from it
	// protects nothing; on a server without Docker it must return false.
	DaemonHasDocker func() bool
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
	case s.DaemonUID:
		return callerDaemon
	}
	return callerOther
}

// peerUID reads the uid of the process on the other end of a Unix socket, or
// -1 if it cannot.
func peerUID(c net.Conn) int {
	uc, ok := c.(*net.UnixConn)
	if !ok {
		return -1
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return -1
	}
	uid := -1
	_ = raw.Control(func(fd uintptr) {
		if cred, err := syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED); err == nil {
			uid = int(cred.Uid)
		}
	})
	return uid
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
		secrets.OpMissing:     s.secretMissing,
		secrets.OpResolve:     s.secretResolve,
		secrets.OpHealth:      s.secretHealth,
	} {
		mux.HandleFunc("POST "+op, handle(s.Logger, op, fn))
	}
	s.runtimeRoutes(mux)
	return mux
}

// handle decodes the call, refuses unknown callers, runs fn and writes the
// reply. A policy refusal is 403 and logged with the caller, so a probing
// daemon shows up in the journal.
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
			sockhttp.WriteError(w, http.StatusForbidden, err.Error())
		case err != nil:
			sockhttp.WriteError(w, http.StatusInternalServerError, err.Error())
		default:
			sockhttp.WriteJSON(w, http.StatusOK, out)
		}
	}
}

// daemonKeyPrefix marks the secrets that belong to the daemon itself: GitHub
// token, webhook secret, DNS token, ACME account backup. Every other key
// belongs to a stack, named <stack>/<name>.
const daemonKeyPrefix = "herald/"

// mayReadValue reports whether c may see the value of key. The daemon reads
// its own keys; a stack's values it reads only when it is root-equivalent
// through Docker anyway.
func (s *Server) mayReadValue(c caller, key string) error {
	if c == callerRoot || strings.HasPrefix(key, daemonKeyPrefix) {
		return nil
	}
	if s.DaemonHasDocker != nil && s.DaemonHasDocker() {
		return nil
	}
	return refuse("the herald user may not read %q; stack secrets go only to the stack", key)
}

// mayWrite reports whether c may change key. The daemon changes only its own
// keys: a stack secret it could overwrite is one it could swap for a value it
// knows.
func mayWrite(c caller, key string) error {
	if c == callerRoot || strings.HasPrefix(key, daemonKeyPrefix) {
		return nil
	}
	return refuse("the herald user may not change %q; set it with: sudo herald secret set %s", key, key)
}

func (s *Server) secretGet(c caller, in secrets.Call) (secrets.Reply, error) {
	if err := s.mayReadValue(c, in.Key); err != nil {
		return secrets.Reply{}, err
	}
	v, err := s.Store.Get(in.Key)
	return secrets.Reply{Value: v}, err
}

func (s *Server) secretSet(c caller, in secrets.Call) (secrets.Reply, error) {
	if err := mayWrite(c, in.Key); err != nil {
		return secrets.Reply{}, err
	}
	return secrets.Reply{}, s.Store.Set(in.Key, in.Value)
}

func (s *Server) secretSetIfAbsent(c caller, in secrets.Call) (secrets.Reply, error) {
	if err := mayWrite(c, in.Key); err != nil {
		return secrets.Reply{}, err
	}
	written, err := s.Store.SetIfAbsent(in.Key, in.Value)
	return secrets.Reply{Written: written}, err
}

func (s *Server) secretDelete(c caller, in secrets.Call) (secrets.Reply, error) {
	if err := mayWrite(c, in.Key); err != nil {
		return secrets.Reply{}, err
	}
	return secrets.Reply{}, s.Store.Delete(in.Key)
}

func (s *Server) secretList(c caller, in secrets.Call) (secrets.Reply, error) {
	keys, err := s.Store.List()
	return secrets.Reply{Keys: keys}, err
}

func (s *Server) secretMissing(c caller, in secrets.Call) (secrets.Reply, error) {
	missing, err := s.Store.MissingRequired(in.Refs)
	return secrets.Reply{Missing: missing}, err
}

// secretResolve hands out values, and generates the missing ones that may
// be generated. It serves compose deploys, which write the values into .env
// files the daemon reads.
func (s *Server) secretResolve(c caller, in secrets.Call) (secrets.Reply, error) {
	for _, ref := range in.Refs {
		if err := s.mayReadValue(c, ref.Key); err != nil {
			return secrets.Reply{}, err
		}
	}
	env, docker, err := s.Store.Resolve(in.Refs)
	return secrets.Reply{Env: env, Docker: docker}, err
}

func (s *Server) secretHealth(c caller, in secrets.Call) (secrets.Reply, error) {
	return secrets.Reply{}, s.Store.HealthCheck()
}
