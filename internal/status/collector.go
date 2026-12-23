package status

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nogo/herald/internal/caddy"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/deployer"
	githelper "github.com/nogo/herald/internal/git"
	"github.com/nogo/herald/internal/helper"
)

// StatusCollector gathers live status from Docker, config, and state files.
type StatusCollector struct {
	Config  *config.Live
	DataDir string
	Logger  *slog.Logger
	Caddy   *caddy.CaddyManager
}

// ServerStatus holds a complete snapshot of the server's runtime state.
type ServerStatus struct {
	ServerRepoCommit string          `json:"server_repo_commit,omitzero"`
	ServerName       string          `json:"server_name"`
	Caddy            CaddyStatus     `json:"caddy"`
	Stacks           []StackStatus   `json:"stacks,omitempty"`
	Webhooks         []WebhookStatus `json:"webhooks,omitempty"`
	WebhookSyncedAt  time.Time       `json:"webhook_synced_at,omitzero"`
}

// CaddyStatus describes the current state of the Caddy reverse proxy.
type CaddyStatus struct {
	// Needed is false when nothing in config has a domain: then no Caddy runs,
	// and a stopped Caddy is not a problem.
	Needed      bool   `json:"needed"`
	Running     bool   `json:"running"`
	Uptime      string `json:"uptime,omitzero"`
	Email       string `json:"email,omitzero"`
	DomainCount int    `json:"domain_count,omitzero"`
}

// StackStatus describes the runtime state of a configured stack.
type StackStatus struct {
	Name            string `json:"name"`
	Domain          string `json:"domain"`
	Source          string `json:"source"`                // "repo", "path" or "native"
	DeployedRef     string `json:"deployed_ref,omitzero"` // the last version that worked
	LastCommit      string `json:"last_commit,omitzero"`
	State           string `json:"state"` // "running", "degraded", "stopped", "not deployed", "error"
	ContainersUp    int    `json:"containers_up,omitzero"`
	ContainersTotal int    `json:"containers_total,omitzero"`
	// LastDeploy is the last try, whether it worked or not. State says nothing
	// about it: after a blocked deploy the old version runs on.
	LastDeploy *deployer.Attempt `json:"last_deploy,omitempty"`
}

// WebhookStatus describes the webhook registration state for a repo.
type WebhookStatus struct {
	Repo       string `json:"repo"`
	Registered bool   `json:"registered"`
	ID         int64  `json:"id,omitzero"`
	Unknown    bool   `json:"unknown,omitzero"` // true if webhooks.json doesn't exist or is unparseable
}

// WebhookEntry is a single repo entry in webhooks.json.
type WebhookEntry struct {
	ID         int64 `json:"id"`
	Registered bool  `json:"registered"`
}

// WebhookState is the full webhooks.json structure.
type WebhookState struct {
	SyncedAt time.Time               `json:"synced_at"`
	Repos    map[string]WebhookEntry `json:"repos"`
}

// NewWebhookState is the state after a sync that left these hooks: repo → hook ID.
func NewWebhookState(ids map[string]int64) *WebhookState {
	s := &WebhookState{SyncedAt: time.Now().UTC(), Repos: make(map[string]WebhookEntry, len(ids))}
	for repo, id := range ids {
		s.Repos[repo] = WebhookEntry{ID: id, Registered: true}
	}
	return s
}

// IDs returns the known hooks: repo → hook ID.
func (s *WebhookState) IDs() map[string]int64 {
	ids := make(map[string]int64, len(s.Repos))
	for repo, e := range s.Repos {
		ids[repo] = e.ID
	}
	return ids
}

// WebhookStatePath returns the path to webhooks.json.
func WebhookStatePath(dataDir string) string {
	return filepath.Join(dataDir, "webhooks.json")
}

// LoadWebhookState reads webhooks.json. Returns an empty state (not an error) if
// the file does not exist, so callers can treat "never synced" as "no known hooks".
func LoadWebhookState(path string) (*WebhookState, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return &WebhookState{Repos: map[string]WebhookEntry{}}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading webhook state: %w", err)
	}
	var state WebhookState
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parsing webhook state: %w", err)
	}
	if state.Repos == nil {
		state.Repos = map[string]WebhookEntry{}
	}
	return &state, nil
}

// SaveWebhookState writes the webhook state to disk atomically.
func SaveWebhookState(path string, state *WebhookState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling webhook state: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return fmt.Errorf("writing webhook state: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp) //nolint:errcheck
		return fmt.Errorf("renaming webhook state: %w", err)
	}
	return nil
}

// Collect gathers live status from all sources concurrently.
// It completes within 10 seconds even with many services.
func (c *StatusCollector) Collect(ctx context.Context) *ServerStatus {
	cfg := c.Config.Load()
	s := &ServerStatus{
		ServerName: cfg.Server.Name,
	}

	// The server clone is the source of truth after a sync.
	s.ServerRepoCommit, _ = readGitHead(ctx, config.DataDir(c.DataDir).Repo())

	// Caddy status. A server where nothing has a domain runs no Caddy, so
	// there is nothing to ask (and maybe no Docker to ask).
	s.Caddy.Needed = cfg.NeedsProxy()
	if c.Caddy != nil && s.Caddy.Needed {
		cs, err := c.Caddy.Status(ctx)
		if err != nil {
			c.Logger.Warn("could not get caddy status", "error", err)
		} else {
			s.Caddy = CaddyStatus{
				Needed:      true,
				Running:     cs.Running,
				Uptime:      cs.Uptime,
				Email:       cs.Email,
				DomainCount: len(cs.Domains),
			}
		}
	}

	// Stack statuses (concurrent).
	stackNames := slices.Sorted(maps.Keys(cfg.Stacks))
	stackStatuses := make([]StackStatus, len(stackNames))
	var wg sync.WaitGroup
	for i, name := range stackNames {
		wg.Go(func() {
			stackStatuses[i] = c.collectStackStatus(ctx, name, cfg.Stacks[name])
		})
	}
	wg.Wait()
	s.Stacks = stackStatuses

	// Webhook statuses.
	s.Webhooks, s.WebhookSyncedAt = c.collectWebhookStatuses()

	return s
}

func (c *StatusCollector) collectStackStatus(ctx context.Context, name string, stack config.Stack) StackStatus {
	s := StackStatus{
		Name:   name,
		Domain: stack.Domain,
		Source: "path",
	}
	switch {
	case stack.Repo != "":
		s.Source = "repo"
	case stack.IsNative():
		s.Source = "native"
	}

	inst := deployer.StackInstance(c.Config.Load(), name)
	rec, err := inst.Record()
	if err != nil {
		c.Logger.Warn("reading the stack's record failed", "stack", name, "error", err)
		rec = &deployer.Record{}
	}
	if rec.Deployed != nil {
		s.DeployedRef = rec.Deployed.Version
	}
	s.LastDeploy = rec.Attempt
	if stack.Repo != "" {
		if commit, err := readGitHead(ctx, inst.RepoDir()); err == nil {
			s.LastCommit = commit
		}
	}

	up, total, state, err := StackState(ctx, stack, inst, name)
	switch {
	case rec.Deployed == nil && rec.Attempt == nil && (err != nil || state == "stopped"):
		// Without a record the runtime still has the last word: a record can be
		// lost while the app runs.
		s.State = "not deployed"
		return s
	case err != nil:
		c.Logger.Warn("reading stack state failed", "stack", name, "error", err)
		s.State = "error"
		return s
	}
	s.ContainersUp = up
	s.ContainersTotal = total
	s.State = state
	return s
}

func (c *StatusCollector) collectWebhookStatuses() ([]WebhookStatus, time.Time) {
	repos := c.Config.Load().GitHubRepos("")
	state, err := LoadWebhookState(WebhookStatePath(c.DataDir))
	if err != nil {
		c.Logger.Warn("could not read webhooks.json", "error", err)
	}
	if err != nil || state.SyncedAt.IsZero() {
		statuses := make([]WebhookStatus, len(repos))
		for i, repo := range repos {
			statuses[i] = WebhookStatus{Repo: repo, Unknown: true}
		}
		return statuses, time.Time{}
	}

	statuses := make([]WebhookStatus, len(repos))
	for i, repo := range repos {
		entry, ok := state.Repos[repo]
		statuses[i] = WebhookStatus{
			Repo:       repo,
			Registered: ok && entry.Registered,
			ID:         entry.ID,
		}
	}
	return statuses, state.SyncedAt
}

// containerPS holds the container state fields from `docker compose ps --format json`.
type containerPS struct {
	State string `json:"State"`
}

// ProjectState is the one definition of whether a compose project is up: it
// counts the containers `docker compose ps` lists (running and restarting, not
// exited) and returns "running" when all of them run, "degraded" when some do,
// "stopped" when none do, or "error" when the output cannot be parsed. Docker
// being unreachable, or the project not existing, counts as stopped.
func ProjectState(ctx context.Context, project string) (up, total int, state string, err error) {
	cmd := exec.CommandContext(ctx, "docker", "compose", "-p", project, "ps", "--format", "json")
	out, runErr := cmd.Output()
	if runErr != nil {
		// Docker not accessible or project not found → treat as stopped.
		return 0, 0, "stopped", nil
	}

	containers, parseErr := parseComposePSOutput(out)
	if parseErr != nil {
		return 0, 0, "error", parseErr
	}

	up, total, state = computeState(containers)
	return up, total, state, nil
}

// StackState is the one definition of whether a stack is up, whatever its
// runtime: a Quadlet stack asks the helper about the services of its own
// user, a native stack asks systemd about its service, every other stack asks
// docker compose about its project.
func StackState(ctx context.Context, stack config.Stack, inst deployer.Instance, name string) (up, total int, state string, err error) {
	var states map[string]string
	switch {
	case stack.IsNative():
		states, err = nativeState(ctx, name)
	case stack.IsQuadlet():
		states, err = quadletStates(ctx, name)
	default:
		return ProjectState(ctx, inst.Project)
	}
	if err != nil {
		return 0, 0, "error", fmt.Errorf("reading the stack's services: %w", err)
	}
	up, total, state = servicesState(states)
	return up, total, state, nil
}

// helperSocket is where the helper listens. Tests replace it.
var helperSocket = helper.DefaultSocket

// quadletStates maps a Quadlet stack's services to their ActiveState. The
// stack runs in another user's manager, which only the helper may query.
// Tests replace it.
var quadletStates = func(ctx context.Context, stack string) (map[string]string, error) {
	c, err := helper.Dial(helperSocket)
	if err != nil {
		return nil, err
	}
	return c.QuadletState(ctx, stack)
}

// nativeState maps a native stack's system service to its ActiveState. Any
// user may ask the system manager. Tests replace it.
var nativeState = func(ctx context.Context, stack string) (map[string]string, error) {
	svc := helper.NativeService(stack)
	out, err := exec.CommandContext(ctx, "systemctl", "show", "-p", "LoadState,ActiveState", "--value", svc).Output()
	if err != nil {
		return nil, fmt.Errorf("asking systemd about %s: %w", svc, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 || fields[0] == "not-found" {
		return nil, nil // not installed: stopped
	}
	return map[string]string{svc: fields[1]}, nil
}

// servicesState counts the services systemd reports "active", with the same
// state words as ProjectState. No services counts as stopped.
func servicesState(states map[string]string) (up, total int, state string) {
	if len(states) == 0 {
		return 0, 0, "stopped"
	}
	units := make([]containerPS, 0, len(states))
	for _, s := range slices.Sorted(maps.Keys(states)) {
		v := states[s]
		if v == "active" {
			v = "running"
		}
		units = append(units, containerPS{State: v})
	}
	return computeState(units)
}

// parseComposePSOutput parses `docker compose ps --format json` output.
// Docker Compose v2 outputs NDJSON (one object per line), but older versions
// may output a JSON array.
func parseComposePSOutput(out []byte) ([]containerPS, error) {
	output := strings.TrimSpace(string(out))
	if output == "" || output == "[]" || output == "null" {
		return nil, nil
	}

	// Try JSON array first.
	if strings.HasPrefix(output, "[") {
		var containers []containerPS
		if err := json.Unmarshal([]byte(output), &containers); err != nil {
			return nil, fmt.Errorf("parsing docker compose ps output: %w", err)
		}
		return containers, nil
	}

	// NDJSON: one JSON object per line.
	var containers []containerPS
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var c containerPS
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			continue // skip unparseable lines
		}
		containers = append(containers, c)
	}
	return containers, nil
}

// computeState derives the state string from a list of containers.
func computeState(containers []containerPS) (up, total int, state string) {
	total = len(containers)
	for _, c := range containers {
		if strings.EqualFold(c.State, "running") {
			up++
		}
	}
	switch {
	case total == 0:
		state = "stopped"
	case up == total:
		state = "running"
	case up == 0:
		state = "stopped"
	default:
		state = "degraded"
	}
	return up, total, state
}

// readGitHead reads the short commit hash from a git repository.
func readGitHead(ctx context.Context, repoDir string) (string, error) {
	if _, err := os.Stat(repoDir); err != nil {
		return "", err
	}
	out, err := githelper.CmdWithAuth(ctx, "", repoDir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
