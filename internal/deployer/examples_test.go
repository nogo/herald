package deployer

import (
	"os"
	"path/filepath"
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
			if err := CheckPathRoutes(cfg, repo); err != nil {
				t.Error(err)
			}
			for name, stack := range cfg.Stacks {
				if !stack.IsQuadlet() {
					continue
				}
				inst := Instance{Dir: t.TempDir()}
				source, err := filepath.Abs(filepath.Join(repo, stack.Path))
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(source, inst.RepoDir()); err != nil {
					t.Fatal(err)
				}
				units, err := checkQuadletFiles(inst.RepoDir(), name)
				if err != nil {
					t.Fatal(err)
				}
				// Runs Quadlet's own dry run where Podman is installed.
				if err := stageQuadlet(t.Context(), discardLogger(), inst, units); err != nil {
					t.Error(err)
				}
				contents, err := readUnits(inst.QuadletStageDir(), units)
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
