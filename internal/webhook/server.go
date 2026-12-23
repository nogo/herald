package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/sockhttp"
	"github.com/nogo/herald/internal/web"
)

const maxBodySize = 10 << 20 // 10 MB

// rateLimiter implements a simple per-endpoint rate limiter using a token bucket.
type rateLimiter struct {
	mu       sync.Mutex
	tokens   float64
	maxBurst float64
	rate     float64 // tokens per second
	last     time.Time
}

func newRateLimiter(ratePerSec float64, burst int) *rateLimiter {
	return &rateLimiter{
		tokens:   float64(burst),
		maxBurst: float64(burst),
		rate:     ratePerSec,
		last:     time.Now(),
	}
}

func (rl *rateLimiter) Allow() bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	now := time.Now()
	elapsed := now.Sub(rl.last).Seconds()
	rl.last = now
	rl.tokens += elapsed * rl.rate
	if rl.tokens > rl.maxBurst {
		rl.tokens = rl.maxBurst
	}
	if rl.tokens < 1 {
		return false
	}
	rl.tokens--
	return true
}

func (rl *rateLimiter) idleBefore(cutoff time.Time) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.last.Before(cutoff)
}

// keyedRateLimiter maintains one token-bucket limiter per key (client IP), so a
// flood from one source cannot starve others. Idle buckets are evicted to bound
// memory.
type keyedRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*rateLimiter
	rate    float64
	burst   int
	ttl     time.Duration
}

func newKeyedRateLimiter(ratePerSec float64, burst int) *keyedRateLimiter {
	return &keyedRateLimiter{
		buckets: make(map[string]*rateLimiter),
		rate:    ratePerSec,
		burst:   burst,
		ttl:     10 * time.Minute,
	}
}

func (k *keyedRateLimiter) Allow(key string) bool {
	k.mu.Lock()
	rl, ok := k.buckets[key]
	if !ok {
		// Opportunistically evict idle buckets before adding a new one.
		cutoff := time.Now().Add(-k.ttl)
		for kk, b := range k.buckets {
			if b.idleBefore(cutoff) {
				delete(k.buckets, kk)
			}
		}
		rl = newRateLimiter(k.rate, k.burst)
		k.buckets[key] = rl
	}
	k.mu.Unlock()
	return rl.Allow()
}

// clientIP returns the host portion of RemoteAddr for rate-limit keying.
func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}

// DeployRequest carries the information needed to trigger a deploy.
type DeployRequest struct {
	StackName string
	Repo      string
	Ref       string // full ref to deploy: branch name or "refs/tags/v1.2.3"
	Commit    string
}

// Server is the webhook HTTP server.
type Server struct {
	Config       *config.Live
	Secret       string
	Verbose      bool
	Web          *web.WebHandler     // optional status page handler; nil disables status page
	OnDeploy     func(DeployRequest) // called for each matched app; must be non-nil
	ServerRepo   string              // GitHub full name of the server repo, e.g. "nogo/srv2"
	OnServerPush func()              // called when a push to ServerRepo is received; may be nil

	// OnSync runs a sync for POST /sync and returns the reply's
	// JSON body: what became of the push. Nil refuses the route.
	OnSync func() any

	seen seenBodies // signed bodies already handled; a repeat is a replay
}

// Handler returns the configured ServeMux with rate limiting.
func (s *Server) Handler() http.Handler {
	// Only failed signatures count against the limit: 30/minute per client IP,
	// burst of 10. Behind Caddy every request shares Caddy's address, so
	// counting all requests would let an unsigned flood lock GitHub out.
	failedSigRL := newKeyedRateLimiter(0.5, 10)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhook", func(w http.ResponseWriter, r *http.Request) {
		s.handleWebhook(w, r, failedSigRL)
	})
	mux.HandleFunc("GET /health", s.handleHealth)
	if s.Web != nil {
		s.Web.RegisterRoutes(mux)
	}
	return mux
}

// ControlHandler serves the operator's control routes: POST /sync, which the
// bare repo's post-receive hook calls through `herald sync`. Serve it only on
// the control socket (ListenControl), never on the public listener: the socket's
// file mode is the whole access check, so nothing here inspects the caller.
func (s *Server) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sync", s.handleSync)
	return mux
}

// handleSync answers once the sync has ended, deploys included, so `git push` can
// show their result. The sync outlives the request: a pusher who gives up
// waiting does not stop a deploy halfway.
func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	if s.OnSync == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "sync is not configured"})
		return
	}
	reply := make(chan any, 1)
	go func() { reply <- s.OnSync() }()
	select {
	case v := <-reply:
		writeJSON(w, http.StatusOK, v)
	case <-r.Context().Done():
		// The pusher left, or the daemon is stopping (its base context ends).
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "herald is stopping; check the deploy with herald status"})
	}
}

// ListenControl opens the control socket at path, readable and writable by
// the daemon's user alone.
func ListenControl(path string) (net.Listener, error) {
	return sockhttp.Listen("control", path, 0600)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request, failedSigRL *keyedRateLimiter) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)

	body, err := io.ReadAll(r.Body)
	if err != nil {
		slog.Error("reading webhook body", "error", err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid payload"})
		return
	}

	eventType := r.Header.Get("X-GitHub-Event")

	if !s.verifySignature(body, r.Header.Get("X-Hub-Signature-256")) {
		if !failedSigRL.Allow(clientIP(r)) {
			slog.Warn("webhook rate limited", "remote", r.RemoteAddr)
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "rate limited"})
			return
		}
		slog.Info("webhook rejected",
			"event", eventType,
			"result", "rejected: invalid signature",
		)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "invalid signature"})
		return
	}

	if !s.seen.firstTime(body) {
		slog.Warn("webhook replay ignored", "event", eventType, "delivery", r.Header.Get("X-GitHub-Delivery"))
		writeJSON(w, http.StatusOK, map[string]string{"message": "duplicate delivery ignored"})
		return
	}

	if eventType == "ping" {
		slog.Info("webhook", "event", "ping", "result", "pong")
		writeJSON(w, http.StatusOK, map[string]string{"message": "pong"})
		return
	}

	var repo, branch, commit string

	switch eventType {
	case "push":
		var p PushPayload
		if err := json.Unmarshal(body, &p); err != nil {
			slog.Error("parsing push payload", "error", err)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid payload"})
			return
		}
		repo = p.Repository.FullName
		commit = p.After
		isDelete := p.Deleted || strings.HasPrefix(p.After, "000000")

		if strings.HasPrefix(p.Ref, "refs/tags/") {
			tagName := strings.TrimPrefix(p.Ref, "refs/tags/")
			if !isDelete {
				s.handleTagPush(repo, tagName, commit)
			}
			writeJSON(w, http.StatusOK, map[string]string{"message": "tag push handled"})
			return
		}
		branch = strings.TrimPrefix(p.Ref, "refs/heads/")

	default:
		slog.Info("webhook", "event", eventType, "result", "event ignored")
		writeJSON(w, http.StatusOK, map[string]string{"message": "event ignored"})
		return
	}

	if s.Verbose {
		slog.Debug("webhook payload", "event", eventType, "repo", repo, "branch", branch, "bodyLen", len(body))
	}

	cfg := s.Config.Load()

	var matchedNames []string
	for name, stack := range cfg.Stacks {
		if stack.Repo == "" {
			continue
		}
		if strings.EqualFold(stack.Repo, repo) && stack.Branch == branch {
			matchedNames = append(matchedNames, name)
		}
	}

	// Check for server push (stacks auto-deploy).
	serverPush := s.ServerRepo != "" && strings.EqualFold(repo, s.ServerRepo) && s.OnServerPush != nil
	if serverPush {
		slog.Info("webhook",
			"event", eventType,
			"repo", repo,
			"result", "accepted: server push",
		)
		go s.OnServerPush()
	}

	if len(matchedNames) == 0 {
		if serverPush {
			writeJSON(w, http.StatusOK, map[string]string{"message": "accepted: server push"})
			return
		}
		slog.Info("webhook",
			"event", eventType,
			"repo", repo,
			"branch", branch,
			"result", "ignored: no matching stacks",
		)
		writeJSON(w, http.StatusOK, map[string]string{"message": "no matching stacks"})
		return
	}

	slices.Sort(matchedNames)

	slog.Info("webhook",
		"event", eventType,
		"repo", repo,
		"branch", branch,
		"result", fmt.Sprintf("accepted: %s", strings.Join(matchedNames, ",")),
	)

	for _, name := range matchedNames {
		req := DeployRequest{
			StackName: name,
			Repo:      repo,
			Ref:       branch,
			Commit:    commit,
		}
		go s.OnDeploy(req)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"message": "accepted",
		"stacks":  matchedNames,
	})
}

// handleTagPush matches a tag name against each stack's tag_pattern and dispatches deploys.
func (s *Server) handleTagPush(repo, tag, commit string) {
	cfg := s.Config.Load()
	var matched []string
	for name, stack := range cfg.Stacks {
		if stack.Repo == "" || !strings.EqualFold(stack.Repo, repo) || stack.TagPattern == "" {
			continue
		}
		ok, err := path.Match(stack.TagPattern, tag)
		if err != nil || !ok {
			continue
		}
		matched = append(matched, name)
	}
	if len(matched) == 0 {
		slog.Info("webhook", "event", "push", "tag", tag, "result", "ignored: no matching tag_pattern")
		return
	}
	slices.Sort(matched)
	slog.Info("webhook", "event", "push", "tag", tag,
		"result", fmt.Sprintf("accepted: %s", strings.Join(matched, ",")))
	for _, name := range matched {
		req := DeployRequest{
			StackName: name,
			Repo:      repo,
			Ref:       "refs/tags/" + tag,
			Commit:    commit,
		}
		go s.OnDeploy(req)
	}
}

func (s *Server) verifySignature(body []byte, sigHeader string) bool {
	if s.Secret == "" {
		return false
	}
	const prefix = "sha256="
	if !strings.HasPrefix(sigHeader, prefix) {
		return false
	}
	sigBytes, err := hex.DecodeString(sigHeader[len(prefix):])
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(s.Secret))
	mac.Write(body)
	return hmac.Equal(mac.Sum(nil), sigBytes)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}
