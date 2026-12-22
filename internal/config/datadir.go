package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// DataDir is the layout of Herald's data dir (--data-dir): the server repo
// clone and, on a bare-initialised server, the bare repo the operator pushes
// to. Ask it for these paths instead of joining "repo" or "server.git" onto
// the data dir. The age store's files belong to internal/secrets.
type DataDir string

// Repo is the server repo clone the daemon pulls and reads config.yml from.
func (d DataDir) Repo() string { return filepath.Join(string(d), "repo") }

// ConfigFile is config.yml inside the server repo clone.
func (d DataDir) ConfigFile() string { return filepath.Join(d.Repo(), "config.yml") }

// BareRepo is the bare repo `herald init` creates when the server repo lives
// on this server instead of GitHub.
func (d DataDir) BareRepo() string { return filepath.Join(string(d), "server.git") }

// ControlSocket is the Unix socket the daemon serves operator routes on
// (POST /sync). Only the herald user can connect: the socket is mode 0600.
func (d DataDir) ControlSocket() string { return filepath.Join(string(d), "herald.sock") }

// PreReceiveHook is the hook in BareRepo that rejects a push the daemon would
// refuse.
func (d DataDir) PreReceiveHook() string {
	return filepath.Join(d.BareRepo(), "hooks", "pre-receive")
}

// PostReceiveHook is the hook in BareRepo that signals the daemon on a push.
func (d DataDir) PostReceiveHook() string {
	return filepath.Join(d.BareRepo(), "hooks", "post-receive")
}

func (d DataDir) routesFile() string { return filepath.Join(string(d), "routes.json") }

// SaveRoutes remembers the routes that are in use.
func (d DataDir) SaveRoutes(routes map[string]Route) error {
	data, err := json.MarshalIndent(routes, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding routes: %w", err)
	}
	tmp := d.routesFile() + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return fmt.Errorf("writing routes: %w", err)
	}
	return os.Rename(tmp, d.routesFile())
}

// RunningRoute returns the route that is in use under name, for Running. A file
// that cannot be read counts as no route: then a broken entry has nothing to
// fall back to.
func (d DataDir) RunningRoute(name string) (Route, bool) {
	data, err := os.ReadFile(d.routesFile())
	var routes map[string]Route
	if err != nil || json.Unmarshal(data, &routes) != nil {
		return Route{}, false
	}
	route, ok := routes[name]
	return route, ok
}
