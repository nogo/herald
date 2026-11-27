package preview

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/deployer"
)

func TestSubdomainFromBranch(t *testing.T) {
	// The subdomain is "<normalized-label>-<8 hex>.<domain>". We assert the stable
	// prefix and the domain suffix; the hash segment guarantees uniqueness.
	tests := []struct {
		branch     string
		domain     string
		wantPrefix string
	}{
		{"feature/checkout-redesign", "*.preview.basalt.solutions", "feature-checkout-redesign-"},
		{"fix/BUG-123", "*.preview.basalt.solutions", "fix-bug-123-"},
		{"refs/heads/main", "*.preview.basalt.solutions", "main-"},
		{"main", "*.preview.basalt.solutions", "main-"},
		{"feature/my_special.branch", "*.preview.basalt.solutions", "feature-my-special-branch-"},
	}

	for _, tt := range tests {
		got := SubdomainFromBranch(tt.branch, tt.domain)
		wantSuffix := ".preview.basalt.solutions"
		label, ok := strings.CutSuffix(got, wantSuffix)
		if !ok {
			t.Errorf("SubdomainFromBranch(%q) = %q, want suffix %q", tt.branch, got, wantSuffix)
			continue
		}
		if !strings.HasPrefix(label, tt.wantPrefix) {
			t.Errorf("SubdomainFromBranch(%q) label = %q, want prefix %q", tt.branch, label, tt.wantPrefix)
		}
		// The segment after the prefix must be an 8-char lowercase hex hash.
		hash := strings.TrimPrefix(label, tt.wantPrefix)
		if len(hash) != 8 {
			t.Errorf("SubdomainFromBranch(%q): hash segment = %q, want 8 hex chars", tt.branch, hash)
		}
	}

	// refs/heads/main and main are the same ref → identical slug (idempotent).
	if SubdomainFromBranch("refs/heads/main", "*.x.com") != SubdomainFromBranch("main", "*.x.com") {
		t.Error("refs/heads/main and main should produce the same subdomain")
	}
}

func TestBranchSlugUniqueness(t *testing.T) {
	// Distinct branches that normalise to the same label must not collide.
	a := branchSlug("feature/x")
	b := branchSlug("feature-x")
	if a == b {
		t.Errorf("colliding slugs for distinct branches: %q == %q", a, b)
	}
	// Same branch must be stable.
	if branchSlug("feature/x") != a {
		t.Error("branchSlug is not stable for the same branch")
	}
}

func TestBranchSlugTruncation(t *testing.T) {
	long := "very-long-branch-name-that-exceeds-sixty-three-characters-limit-here"
	slug := branchSlug(long)
	if len(slug) > 63 {
		t.Errorf("slug len = %d, want <= 63", len(slug))
	}
}

func TestBranchSlugLowercase(t *testing.T) {
	slug := branchSlug("Fix/BUG-123")
	if !strings.HasPrefix(slug, "fix-bug-123-") {
		t.Errorf("got %q, want prefix %q", slug, "fix-bug-123-")
	}
}

func TestBranchSlugNoLeadingTrailingHyphens(t *testing.T) {
	slug := branchSlug("///feature///")
	if len(slug) > 0 && (slug[0] == '-' || slug[len(slug)-1] == '-') {
		t.Errorf("slug has leading/trailing hyphen: %q", slug)
	}
}

func TestMakeID(t *testing.T) {
	id := makeID("basalt-app", "feature/checkout")
	if !strings.HasPrefix(id, "basalt-app-feature-checkout-") {
		t.Errorf("got %q, want prefix %q", id, "basalt-app-feature-checkout-")
	}
}

func TestStateRoundtrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "previews.json")

	// Load empty state (file does not exist).
	state, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Previews) != 0 {
		t.Errorf("expected empty state, got %d previews", len(state.Previews))
	}

	// Save a preview entry and reload.
	state.Previews = append(state.Previews, PreviewInfo{
		ID:        "test-id",
		AppName:   "test-app",
		Branch:    "feature/test",
		Domain:    "feature-test.preview.example.com",
		CreatedAt: time.Now().UTC().Truncate(time.Second),
	})
	if err := saveState(path, state); err != nil {
		t.Fatal(err)
	}

	state2, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(state2.Previews) != 1 {
		t.Fatalf("expected 1 preview, got %d", len(state2.Previews))
	}
	if state2.Previews[0].ID != "test-id" {
		t.Errorf("expected ID 'test-id', got %q", state2.Previews[0].ID)
	}
	if state2.Previews[0].Domain != "feature-test.preview.example.com" {
		t.Errorf("unexpected domain: %q", state2.Previews[0].Domain)
	}
}

func TestStateAtomicWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "previews.json")

	state := &previewState{
		Previews: []PreviewInfo{{ID: "a"}, {ID: "b"}},
	}
	if err := saveState(path, state); err != nil {
		t.Fatal(err)
	}

	// Overwrite with a different state.
	state2 := &previewState{
		Previews: []PreviewInfo{{ID: "c"}},
	}
	if err := saveState(path, state2); err != nil {
		t.Fatal(err)
	}

	loaded, err := loadState(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Previews) != 1 || loaded.Previews[0].ID != "c" {
		t.Errorf("unexpected state after overwrite: %+v", loaded.Previews)
	}
}

func makeTestComposeFile(t *testing.T, dir string) string {
	t.Helper()
	composeContent := "services:\n  app:\n    image: myapp:latest\n    expose: [\"3000\"]\n"
	path := filepath.Join(dir, "compose.yml")
	if err := os.WriteFile(path, []byte(composeContent), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func makeTestOverrideData(t *testing.T, dir, composeFile, inlineOverride string) []byte {
	t.Helper()
	data, err := deployer.GenerateOverride(deployer.OverrideParams{
		DeployDir:      dir,
		StackName:      "myapp",
		Domain:         "feature-test.preview.example.com",
		ComposeFile:    composeFile,
		EnvFilePaths:   []string{filepath.Join(dir, ".env")},
		InternalNet:    "herald-preview-myapp-feature-test-internal",
		InlineOverride: inlineOverride,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// applyPreviewLabel replicates the label post-processing in Deploy().
// installFakeDocker puts a fake "docker" binary at the front of PATH. It exits
// 1 when HERALD_TEST_DOCKER_FAIL=1 is set in the environment, and 0 otherwise,
// so tests can flip compose down between failing and succeeding without a real
// Docker daemon. When HERALD_TEST_DOCKER_LOG names a file, every call's
// arguments are appended to it, one call per line.
func installFakeDocker(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	script := "#!/bin/sh\nif [ -n \"$HERALD_TEST_DOCKER_LOG\" ]; then echo \"$*\" >> \"$HERALD_TEST_DOCKER_LOG\"; fi\nif [ \"$HERALD_TEST_DOCKER_FAIL\" = \"1\" ]; then\n\techo fake docker failure >&2\n\texit 1\nfi\ncase \" $* \" in *\" config \"*) echo '{\"services\":{}}' ;; esac\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// installFakeGit puts a fake "git" binary at the front of PATH so gitSync
// succeeds without network access. It only understands enough of the
// CloneOrFetch command shapes to make the "repo" directory appear: on "clone"
// it creates the destination directory; "fetch" and "reset" are no-ops.
func installFakeGit(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	script := `#!/bin/sh
mode=""
last=""
for a in "$@"; do
	case "$a" in
	clone) mode=clone ;;
	esac
	last="$a"
done
if [ "$mode" = "clone" ]; then
	mkdir -p "$last"
fi
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// installGatedFakeDocker is like installFakeDocker, but a "compose ... up ..."
// invocation additionally touches reachedPath as soon as it starts (proving the
// caller has reached the compose-up step, and so is holding that preview's
// opLock) and then blocks until gatePath exists. Other subcommands (network
// inspect, image prune, compose down) return immediately. This gives tests a
// deterministic way to hold a Deploy mid-flight without relying on sleeps.
func installGatedFakeDocker(t *testing.T, reachedPath, gatePath string) {
	t.Helper()
	bin := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
if [ "$HERALD_TEST_DOCKER_FAIL" = "1" ]; then
	echo fake docker failure >&2
	exit 1
fi
case " $* " in
*" config "*)
	echo '{"services":{}}'
	;;
*" up "*)
	: > %q
	while [ ! -f %q ]; do
		sleep 0.02
	done
	;;
esac
exit 0
`, reachedPath, gatePath)
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// waitForFile polls until path exists or t deadline-ish timeout elapses.
func waitForFile(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s to appear", path)
}

// previewTestApp returns a config.Config with a single preview-enabled stack
// "app", whose compose file is an absolute path so Deploy never needs to read
// anything out of the (fake-cloned, empty) repo directory.
func previewTestApp(t *testing.T, servicesDir string) *config.Config {
	t.Helper()
	composeFile := makeTestComposeFile(t, t.TempDir())
	return &config.Config{
		Server: config.Server{ServicesDir: servicesDir},
		Stacks: map[string]config.Stack{
			"app": {
				Repo:    "example/app",
				Branch:  "main",
				Domain:  "app.example.com",
				Compose: composeFile,
				Preview: &config.PreviewConfig{Enabled: true, Domain: "*.preview.example.com"},
			},
		},
	}
}

func newTestManager(t *testing.T) *PreviewManager {
	t.Helper()
	return &PreviewManager{
		DataDir: t.TempDir(),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// newTestPreviewDir creates a preview directory with the "repo" subdirectory
// runComposeDown chdirs into, plus a marker file so tests can assert the
// directory survives (or is removed).
func newTestPreviewDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "repo"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "marker"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Images compose built for a preview carry no preview label (service labels
// land on containers, not images), so teardown must remove them through compose
// itself or every preview push leaks an image.
func TestRemove_RemovesImagesComposeBuilt(t *testing.T) {
	installFakeDocker(t)
	t.Setenv("HERALD_TEST_DOCKER_FAIL", "0")
	dockerLog := filepath.Join(t.TempDir(), "docker.log")
	t.Setenv("HERALD_TEST_DOCKER_LOG", dockerLog)

	mgr := newTestManager(t)
	info := PreviewInfo{ID: "app-branch", AppName: "app", Branch: "branch", Directory: newTestPreviewDir(t), ComposeProject: "proj", ComposeFile: "compose.yml"}
	if err := saveState(statePath(mgr.DataDir), &previewState{Previews: []PreviewInfo{info}}); err != nil {
		t.Fatal(err)
	}

	if err := mgr.Remove(context.Background(), info.ID); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	data, err := os.ReadFile(dockerLog)
	if err != nil {
		t.Fatal(err)
	}
	var down string
	for _, call := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.Contains(" "+call+" ", " down ") {
			down = call
		}
	}
	if !strings.Contains(down, "--rmi local") {
		t.Errorf("compose down = %q, want it to remove locally built images with --rmi local", down)
	}
}

func TestRemove_ComposeDownFailurePreservesState(t *testing.T) {
	installFakeDocker(t)
	t.Setenv("HERALD_TEST_DOCKER_FAIL", "1")

	mgr := newTestManager(t)
	previewDir := newTestPreviewDir(t)
	marker := filepath.Join(previewDir, "marker")

	info := PreviewInfo{ID: "app-branch", AppName: "app", Branch: "branch", Directory: previewDir, ComposeProject: "proj", ComposeFile: "compose.yml"}
	if err := saveState(statePath(mgr.DataDir), &previewState{Previews: []PreviewInfo{info}}); err != nil {
		t.Fatal(err)
	}

	if err := mgr.Remove(context.Background(), info.ID); err == nil {
		t.Fatal("expected error from failed compose down, got nil")
	}

	if _, err := os.Stat(marker); err != nil {
		t.Errorf("preview directory was removed despite compose down failure: %v", err)
	}

	state, err := loadState(statePath(mgr.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Previews) != 1 || state.Previews[0].ID != info.ID {
		t.Errorf("expected state entry to survive failed removal, got %+v", state.Previews)
	}
}

func TestRemove_FilesystemCleanupFailurePreservesState(t *testing.T) {
	installFakeDocker(t)
	t.Setenv("HERALD_TEST_DOCKER_FAIL", "0")

	mgr := newTestManager(t)
	previewDir := newTestPreviewDir(t)

	// Strip write permission on a subdirectory so os.RemoveAll cannot unlink the
	// file inside it, forcing a real filesystem cleanup failure. Restored before
	// t.TempDir's own cleanup runs (t.Cleanup is LIFO).
	blocked := filepath.Join(previewDir, "blocked")
	if err := os.MkdirAll(blocked, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "file"), []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocked, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(blocked, 0755) }) //nolint:errcheck

	info := PreviewInfo{ID: "app-branch", AppName: "app", Branch: "branch", Directory: previewDir, ComposeProject: "proj", ComposeFile: "compose.yml"}
	if err := saveState(statePath(mgr.DataDir), &previewState{Previews: []PreviewInfo{info}}); err != nil {
		t.Fatal(err)
	}

	if err := mgr.Remove(context.Background(), info.ID); err == nil {
		t.Fatal("expected error from failed directory cleanup, got nil")
	}

	if _, err := os.Stat(previewDir); err != nil {
		t.Errorf("preview directory should survive a failed cleanup: %v", err)
	}

	state, err := loadState(statePath(mgr.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Previews) != 1 || state.Previews[0].ID != info.ID {
		t.Errorf("expected state entry to survive failed cleanup, got %+v", state.Previews)
	}
}

func TestRemove_RetrySucceedsAfterComposeDownFailure(t *testing.T) {
	installFakeDocker(t)
	t.Setenv("HERALD_TEST_DOCKER_FAIL", "1")

	mgr := newTestManager(t)
	previewDir := newTestPreviewDir(t)

	info := PreviewInfo{ID: "app-branch", AppName: "app", Branch: "branch", Directory: previewDir, ComposeProject: "proj", ComposeFile: "compose.yml"}
	if err := saveState(statePath(mgr.DataDir), &previewState{Previews: []PreviewInfo{info}}); err != nil {
		t.Fatal(err)
	}

	if err := mgr.Remove(context.Background(), info.ID); err == nil {
		t.Fatal("expected first removal attempt to fail")
	}

	t.Setenv("HERALD_TEST_DOCKER_FAIL", "0")

	if err := mgr.Remove(context.Background(), info.ID); err != nil {
		t.Fatalf("retry after fixing compose down failed: %v", err)
	}

	if _, err := os.Stat(previewDir); !os.IsNotExist(err) {
		t.Errorf("expected preview directory to be removed after successful retry, stat err = %v", err)
	}

	state, err := loadState(statePath(mgr.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Previews) != 0 {
		t.Errorf("expected state entry to be removed after successful retry, got %+v", state.Previews)
	}
}

func TestPreviewOverridePreservesYAMLTags(t *testing.T) {
	// Regression: the old DeepMerge (map[string]any) discarded YAML tags like !override.
	// deployer.GenerateOverride uses DeepMergeYAML which preserves them.
	dir := t.TempDir()
	composeFile := makeTestComposeFile(t, dir)

	inlineOverride := "services:\n  app:\n    environment: !override\n      - FOO=bar\n"
	overrideData := makeTestOverrideData(t, dir, composeFile, inlineOverride)

	if !strings.Contains(string(overrideData), "!override") {
		t.Errorf("YAML !override tag was lost in merge:\n%s", overrideData)
	}
}

// TestDeploy_ConcurrentFirstDeploy_SingleStateEntry covers a branch push and a
// pull-request synchronization arriving for the same not-yet-deployed preview
// at once: both race Deploy for the same app+branch, and must still produce
// exactly one state entry rather than duplicates.
func TestDeploy_ConcurrentFirstDeploy_SingleStateEntry(t *testing.T) {
	installFakeGit(t)
	installFakeDocker(t)

	mgr := newTestManager(t)
	mgr.Config = config.NewLive(previewTestApp(t, filepath.Join(mgr.DataDir, "services")))

	const n = 5
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = mgr.Deploy(context.Background(), "app", "feature/race", "sha1")
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("deploy %d: unexpected error: %v", i, err)
		}
	}

	state, err := loadState(statePath(mgr.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	var matches []PreviewInfo
	for _, p := range state.Previews {
		if p.AppName == "app" && p.Branch == "feature/race" {
			matches = append(matches, p)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("expected exactly 1 state entry for the racing deploys, got %d: %+v", len(matches), matches)
	}
}

// TestDeploy_ConcurrentRequests_RespectPreviewLimit covers a burst of webhook
// deliveries for one app sitting one slot below maxPreviewsPerApp: several
// first-time deploys for distinct new branches race for the last slot, while
// an update to an already-deployed branch races alongside them. Exactly one
// new preview may be created, and the update must succeed regardless.
func TestDeploy_ConcurrentRequests_RespectPreviewLimit(t *testing.T) {
	installFakeGit(t)
	installFakeDocker(t)

	mgr := newTestManager(t)
	servicesDir := filepath.Join(mgr.DataDir, "services")
	mgr.Config = config.NewLive(previewTestApp(t, servicesDir))

	// Fill the app to one slot below the limit with pre-existing previews. One
	// of them ("filler-0") will also receive a concurrent update request.
	var fillers []PreviewInfo
	for i := range maxPreviewsPerApp - 1 {
		branch := fmt.Sprintf("filler-%d", i)
		fillers = append(fillers, PreviewInfo{
			ID: makeID("app", branch), AppName: "app", Branch: branch,
			Domain: "x", ComposeFile: "compose.yml",
		})
	}
	if err := saveState(statePath(mgr.DataDir), &previewState{Previews: fillers}); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup

	updateErr := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		updateErr <- mgr.Deploy(context.Background(), "app", "filler-0", "updated-sha")
	}()

	const newAttempts = 3
	newErrs := make([]error, newAttempts)
	for i := range newAttempts {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			branch := fmt.Sprintf("new-%d", i)
			newErrs[i] = mgr.Deploy(context.Background(), "app", branch, "sha")
		}(i)
	}
	wg.Wait()

	if err := <-updateErr; err != nil {
		t.Errorf("update of an existing preview at the limit should succeed, got: %v", err)
	}

	succeeded, failed := 0, 0
	for i, err := range newErrs {
		if err == nil {
			succeeded++
		} else {
			failed++
			if !strings.Contains(err.Error(), "max previews") {
				t.Errorf("new attempt %d: expected a max-previews error, got: %v", i, err)
			}
		}
	}
	if succeeded != 1 || failed != newAttempts-1 {
		t.Fatalf("expected exactly 1 of %d competing first-time deploys to succeed at the limit, got %d succeeded, %d failed", newAttempts, succeeded, failed)
	}

	state, err := loadState(statePath(mgr.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	var updated *PreviewInfo
	for _, p := range state.Previews {
		if p.AppName != "app" {
			continue
		}
		count++
		if p.Branch == "filler-0" {
			pp := p
			updated = &pp
		}
	}
	if count != maxPreviewsPerApp {
		t.Errorf("expected exactly %d previews for app after the race, got %d", maxPreviewsPerApp, count)
	}
	if updated == nil || updated.Commit != "updated-sha" {
		t.Errorf("expected filler-0's update to persist, got %+v", updated)
	}
}

// TestDeployThenTeardown_Serialized covers a teardown accepted while a deploy
// for the same preview is still in progress: it forces the deploy to be
// mid-flight (blocked inside "docker compose up", holding the preview's
// opLock) via a gate, then issues the teardown. The teardown must wait for the
// deploy to finish and, once it does, must see and remove the preview the
// deploy just committed.
func TestDeployThenTeardown_Serialized(t *testing.T) {
	installFakeGit(t)

	dir := t.TempDir()
	reached := filepath.Join(dir, "reached")
	gate := filepath.Join(dir, "gate")
	installGatedFakeDocker(t, reached, gate)

	mgr := newTestManager(t)
	mgr.Config = config.NewLive(previewTestApp(t, filepath.Join(mgr.DataDir, "services")))

	id := makeID("app", "feature/gate")

	deployErr := make(chan error, 1)
	go func() {
		deployErr <- mgr.Deploy(context.Background(), "app", "feature/gate", "sha1")
	}()

	// Wait until the deploy has reached "docker compose up": it now holds this
	// preview's opLock and has not yet committed a state entry.
	waitForFile(t, reached, 5*time.Second)

	removeErr := make(chan error, 1)
	go func() {
		removeErr <- mgr.Remove(context.Background(), id)
	}()

	// Release the deploy. If Remove raced ahead instead of waiting on the
	// preview's opLock, it would already have failed with "not found" above,
	// since the deploy cannot have committed a state entry before this point.
	if err := os.WriteFile(gate, nil, 0644); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-deployErr:
		if err != nil {
			t.Fatalf("deploy failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for deploy")
	}

	select {
	case err := <-removeErr:
		if err != nil {
			t.Fatalf("teardown accepted during an in-progress deploy should run after it and succeed, got: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for teardown")
	}

	state, err := loadState(statePath(mgr.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range state.Previews {
		if p.ID == id {
			t.Fatalf("preview %q still present after successful teardown", id)
		}
	}
}

func TestDeploy_CreatesPreviewInstance(t *testing.T) {
	installFakeDocker(t)
	installFakeGit(t)
	t.Setenv("HERALD_TEST_DOCKER_FAIL", "0")
	dockerLog := filepath.Join(t.TempDir(), "docker.log")
	t.Setenv("HERALD_TEST_DOCKER_LOG", dockerLog)

	servicesDir := t.TempDir()
	mgr := newTestManager(t)
	mgr.Config = config.NewLive(previewTestApp(t, servicesDir))

	if err := mgr.Deploy(context.Background(), "app", "feature/x", "sha1"); err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	id := makeID("app", "feature/x")
	project := "herald-preview-" + id
	dir := filepath.Join(servicesDir, "previews", id)
	previews, err := mgr.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(previews) != 1 || previews[0].Directory != dir || previews[0].ComposeProject != project || previews[0].Commit != "sha1" {
		t.Fatalf("state = %+v, want one preview in %s as %s at sha1", previews, dir, project)
	}

	// Previews get no secrets: the .env exists only so the override can reference it.
	if env, err := os.ReadFile(filepath.Join(dir, ".env")); err != nil || len(env) != 0 {
		t.Errorf(".env = %q (%v), want an empty file", env, err)
	}
	override, err := os.ReadFile(filepath.Join(dir, "compose.override.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"caddy: " + SubdomainFromBranch("feature/x", "*.preview.example.com"), project + "-internal"} {
		if !strings.Contains(string(override), want) {
			t.Errorf("override missing %q:\n%s", want, override)
		}
	}

	log, err := os.ReadFile(dockerLog)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "--project-name "+project+" ") || !strings.Contains(string(log), " up -d --build --remove-orphans") {
		t.Errorf("no compose up for %s in docker calls:\n%s", project, log)
	}
}
