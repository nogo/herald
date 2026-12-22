package deployer

import (
	"errors"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/helper"
)

// People copy the examples. Each must be a server repo Herald accepts: its
// config, the routes of its compose stacks and the units of its Quadlet stacks.
func TestExamplesAreDeployable(t *testing.T) {
	configs, err := filepath.Glob("../../examples/*/*/config.yml")
	if err != nil || len(configs) == 0 {
		t.Fatalf("no examples found: %v", err)
	}
	for _, path := range configs {
		repo := filepath.Dir(path)
		t.Run(repo, func(t *testing.T) {
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(slices.AppendSeq(slices.Collect(maps.Values(cfg.InvalidStacks)), maps.Values(cfg.InvalidRoutes))...); err != nil {
				t.Error(err)
			}
			for name, stack := range cfg.Stacks {
				source, stage := filepath.Join(repo, stack.Path), t.TempDir()
				if stack.Path != "" && stack.IsCompose() {
					if err := checkPathRoute(stack, source); err != nil {
						t.Error(err)
					}
				}
				if !stack.IsQuadlet() {
					continue
				}
				units, err := checkQuadletFiles(source, name)
				if err != nil {
					t.Fatal(err)
				}
				// Runs Quadlet's own dry run where Podman is installed.
				if err := stageQuadlet(t.Context(), discardLogger(), source, stage, units); err != nil {
					t.Error(err)
				}
				contents, err := readUnits(stage, units)
				if err != nil {
					t.Fatal(err)
				}
				if err := helper.CheckQuadlet(name, contents); err != nil {
					t.Error(err)
				}
			}
		})
	}
}
