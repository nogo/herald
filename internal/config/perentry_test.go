package config_test

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/nogo/herald/internal/config"
)

// loadAll loads a config that must be valid as a whole: a broken entry is an
// error, as a broken file is.
func loadAll(path string) (*config.Config, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	errs := slices.AppendSeq(slices.Collect(maps.Values(cfg.InvalidStacks)), maps.Values(cfg.InvalidRoutes))
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return cfg, nil
}

const serverHead = "server:\n  name: pi\n  services_dir: /srv\n  acme_email: ops@example.com\n"

// One mistake stops one stack, not the server.
func TestLoad_BrokenEntryLeavesTheOthersUsable(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, serverHead+`stacks:
  wiki: {path: wiki, domain: wiki.example.com}
  shop: {path: shop, repo: me/shop, domain: shop.example.com}
  list: {path: [a, b], domain: list.example.com}
routes:
  nas: {domain: nas.example.com, upstream: nonsense}
  tv: {domain: tv.example.com, upstream: "192.168.1.5:80"}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(cfg.Stacks)); !slices.Equal(got, []string{"wiki"}) {
		t.Errorf("usable stacks = %v", got)
	}
	if got := slices.Sorted(maps.Keys(cfg.InvalidStacks)); !slices.Equal(got, []string{"list", "shop"}) {
		t.Errorf("invalid stacks = %v", got)
	}
	if _, ok := cfg.Routes["tv"]; !ok || cfg.InvalidRoutes["nas"] == nil || len(cfg.Routes) != 1 {
		t.Errorf("routes = %v, invalid %v", cfg.Routes, cfg.InvalidRoutes)
	}
}

func TestLoad_ServerMistakeStopsEverything(t *testing.T) {
	for name, text := range map[string]string{
		"not YAML":          "server: [",
		"no services_dir":   "server:\n  name: pi\n  acme_email: a@b.c\n",
		"proxy cuts it off": serverHead + "  proxy: quadlet\nstacks:\n  wiki: {path: wiki, domain: wiki.example.com}\n",
	} {
		if _, err := config.Load(writeTempConfig(t, text)); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
}

// A broken entry must not look like a removed one: the app would become an
// orphan and lose its domain.
func TestLoadRunning_BrokenEntryKeepsWhatRuns(t *testing.T) {
	running := config.Running{
		Stack: func(_, name string) (config.Stack, bool) {
			return config.Stack{Path: "shop", Domain: "shop.example.com"}, name == "shop"
		},
		Route: func(name string) (config.Route, bool) {
			return config.Route{Domain: "nas.example.com", Upstream: "192.168.1.4:80"}, name == "nas"
		},
	}
	cfg, err := config.LoadRunning(writeTempConfig(t, serverHead+`stacks:
  shop: {path: shop, domain: new.example.com, port: http}
  thief: {path: thief, domain: shop.example.com}
routes:
  nas: {domain: nas.example.com, upstream: nonsense}
`), running)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stacks["shop"].Domain; got != "shop.example.com" || cfg.InvalidStacks["shop"] == nil {
		t.Errorf("shop has domain %q, invalid: %v", got, cfg.InvalidStacks["shop"])
	}
	if err := cfg.InvalidStacks["thief"]; err == nil || !strings.Contains(err.Error(), `already used by stack "shop"`) {
		t.Errorf("thief: %v, want it blocked by the stack that serves the domain", err)
	}
	if cfg.Routes["nas"].Upstream != "192.168.1.4:80" || cfg.InvalidRoutes["nas"] == nil {
		t.Errorf("route = %+v, %v", cfg.Routes["nas"], cfg.InvalidRoutes["nas"])
	}
}

// Without a stack that serves the domain already, Herald cannot know which one
// was meant.
func TestLoad_SharedDomainBlocksBothNewStacks(t *testing.T) {
	cfg, err := config.Load(writeTempConfig(t, serverHead+"stacks:\n  a: {path: a, domain: x.example.com}\n  b: {path: b, domain: x.example.com}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Stacks) != 0 || cfg.InvalidStacks["a"] == nil || cfg.InvalidStacks["b"] == nil {
		t.Errorf("stacks = %v, invalid = %v", cfg.Stacks, cfg.InvalidStacks)
	}
}

func TestSavedRoutes(t *testing.T) {
	d := config.DataDir(t.TempDir())
	if _, ok := d.RunningRoute("nas"); ok {
		t.Error("found a route nobody saved")
	}
	want := config.Route{Domain: "nas.example.com", Upstream: "192.168.1.4:80"}
	if err := d.SaveRoutes(map[string]config.Route{"nas": want}); err != nil {
		t.Fatal(err)
	}
	if got, ok := d.RunningRoute("nas"); !ok || got != want {
		t.Errorf("route = %+v, %v", got, ok)
	}
}
