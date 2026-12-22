package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/nogo/herald/internal/caddy"
	"github.com/nogo/herald/internal/config"
	"github.com/nogo/herald/internal/deployer"
	"github.com/nogo/herald/internal/doctor"
	bootstrap "github.com/nogo/herald/internal/init"
	"github.com/nogo/herald/internal/status"
	"github.com/nogo/herald/internal/ui"
	"github.com/spf13/cobra"
)

var statusJSON bool

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show what needs action, then every stack and its health",
	Args:  cobra.NoArgs,
	Long: `Check this server and show the problems first, each with the command that fixes
it, then every stack. It asks Docker, systemd and GitHub, and changes nothing.

The exit code is 1 when something needs action. --verbose adds the healthy
checks and how each stack is wired.`,
	RunE: runStatus,
}

// doctorCmd is the old name of the checks.
var doctorCmd = &cobra.Command{
	Use:    "doctor",
	Short:  "Old name of status",
	Args:   cobra.NoArgs,
	Hidden: true,
	RunE:   runStatus,
}

// statusReport is what `herald status --json` prints.
type statusReport struct {
	*status.ServerStatus
	NeedsAction bool           `json:"needs_action"`
	Problems    []doctor.Check `json:"problems"`
}

func runStatus(cmd *cobra.Command, args []string) error {
	ctx, w := cmd.Context(), cmd.OutOrStdout()

	// A config that does not load is a problem to show, not a reason to stop. No
	// config at all means that this server is not set up, or the wrong user.
	cfg, cfgErr := LoadConfigWithToken(resolveConfigPath(), dataDir)
	if cfgErr != nil && !cmd.Flags().Changed("config") && !bootstrap.NothingPushed(ctx, dataDir) &&
		(errors.Is(cfgErr, fs.ErrPermission) || (errors.Is(cfgErr, fs.ErrNotExist) && !haveServerRepo())) {
		return notReady(ctx, cmd.CommandPath())
	}

	deps := doctor.Deps{
		DataDir:    dataDir,
		Config:     cfg,
		ConfigErr:  cfgErr,
		Secrets:    openStore(dataDir),
		ServerRepo: getServerRepo(dataDir),
		HeraldPort: config.DefaultPort,
		Logger:     quietLogger(),
	}
	snapshot := &status.ServerStatus{}
	if cfg != nil {
		deps.HeraldPort, deps.Token = cfg.Server.Port, cfg.Server.GithubToken
		collector := &status.StatusCollector{
			Config:  config.NewLive(cfg),
			DataDir: dataDir,
			Logger:  quietLogger(),
			Caddy:   &caddy.CaddyManager{Config: cfg, Logger: quietLogger(), HeraldPort: cfg.Server.Port},
		}
		var err error
		if snapshot, err = collector.Collect(ctx); err != nil {
			return err
		}
	} else if token, err := deps.Secrets.Get("herald/github_token"); err == nil {
		deps.Token = token
	}
	checks := doctor.Run(ctx, deps)

	if statusJSON {
		problems := checks.Problems()
		if problems == nil {
			problems = []doctor.Check{}
		}
		if err := printJSON(w, statusReport{snapshot, checks.NeedsAction(), problems}); err != nil {
			return err
		}
	} else {
		var stats map[string]containerStats
		if cfg != nil && cfg.HasComposeStacks() {
			stats = collectContainerStats(ctx)
		}
		printStatus(w, cfg, snapshot, checks, stats)
	}
	if checks.NeedsAction() {
		return reported(cmd)
	}
	return nil
}

// haveServerRepo reports whether the server repo is cloned here.
func haveServerRepo() bool {
	_, err := os.Stat(filepath.Join(config.DataDir(dataDir).Repo(), ".git"))
	return err == nil
}

// resolveConfigPath is --config when given, otherwise config.yml of the server
// repo's clone.
func resolveConfigPath() string {
	if rootCmd.PersistentFlags().Changed("config") {
		return cfgFile
	}
	return config.DataDir(dataDir).ConfigFile()
}

// containerStats holds CPU and memory aggregated across a stack's containers.
type containerStats struct {
	cpuPercent float64
	memBytes   int64
}

// collectContainerStats returns live CPU/memory aggregated per production stack,
// keyed by stack name. It is best-effort: any failure yields a nil map and
// the caller renders no CPU/mem rather than failing the status command. Two
// docker calls total, independent of stack count: `docker ps` to map each
// container to its compose project, then `docker stats --no-stream`.
func collectContainerStats(ctx context.Context) map[string]containerStats {
	if _, err := exec.LookPath("docker"); err != nil {
		return nil
	}
	psOut, err := exec.CommandContext(ctx, "docker", "ps",
		"--format", "{{.ID}}\t{{.Label \"com.docker.compose.project\"}}").Output()
	if err != nil {
		return nil
	}
	idToProject := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(string(psOut)), "\n") {
		id, project, ok := strings.Cut(line, "\t")
		if !ok || project == "" {
			continue
		}
		idToProject[id] = project
	}
	if len(idToProject) == 0 {
		return nil
	}

	statsOut, err := exec.CommandContext(ctx, "docker", "stats", "--no-stream",
		"--format", "{{.ID}}\t{{.CPUPerc}}\t{{.MemUsage}}").Output()
	if err != nil {
		return nil
	}
	agg := make(map[string]containerStats)
	for _, line := range strings.Split(strings.TrimSpace(string(statsOut)), "\n") {
		fields := strings.SplitN(line, "\t", 3)
		if len(fields) != 3 {
			continue
		}
		project, ok := idToProject[fields[0]]
		if !ok {
			continue
		}
		name, ok := deployer.StackNameOf(project)
		if !ok {
			continue
		}
		cur := agg[name]
		cur.cpuPercent += parseCPUPerc(fields[1])
		cur.memBytes += parseMemUsage(fields[2])
		agg[name] = cur
	}
	return agg
}

// parseCPUPerc parses docker stats CPUPerc like "12.34%" into 12.34.
func parseCPUPerc(s string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(s), "%"), 64)
	if err != nil {
		return 0
	}
	return v
}

// parseMemUsage parses the used side of docker stats MemUsage like
// "45.6MiB / 1.9GiB" into bytes.
func parseMemUsage(s string) int64 {
	used, _, _ := strings.Cut(s, "/")
	return parseSize(strings.TrimSpace(used))
}

// parseSize parses a docker size string like "45.6MiB" or "512B" into bytes.
func parseSize(s string) int64 {
	units := []struct {
		suffix string
		mult   float64
	}{
		{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10},
		{"GB", 1e9}, {"MB", 1e6}, {"kB", 1e3}, {"B", 1},
	}
	for _, u := range units {
		if num, ok := strings.CutSuffix(s, u.suffix); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
			if err != nil {
				return 0
			}
			return int64(v * u.mult)
		}
	}
	return 0
}

// humanizeBytes formats a byte count as a compact binary size, e.g. "45.6MiB".
func humanizeBytes(b int64) string {
	switch {
	case b >= 1<<30:
		return fmt.Sprintf("%.1fGiB", float64(b)/(1<<30))
	case b >= 1<<20:
		return fmt.Sprintf("%.1fMiB", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.1fKiB", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%dB", b)
	}
}

// stackGlyph returns a monochrome state glyph (no color, by design).
func stackGlyph(state string) string {
	switch state {
	case "running":
		return "●"
	case "degraded":
		return "◐"
	case "error":
		return "✗"
	default: // stopped, not deployed
		return "○"
	}
}

// stackSummary is the one-line headline shown next to the server name.
func stackSummary(s *status.ServerStatus) string {
	if len(s.Stacks) == 0 {
		return ""
	}
	running := 0
	for _, st := range s.Stacks {
		if st.State == "running" {
			running++
		}
	}
	if running == len(s.Stacks) {
		return fmt.Sprintf("  ·  %d stacks, all running", len(s.Stacks))
	}
	return fmt.Sprintf("  ·  %d stacks, %d running", len(s.Stacks), running)
}

// printStatus writes the problems first: they are why somebody looks.
func printStatus(w io.Writer, cfg *config.Config, s *status.ServerStatus, checks *doctor.Diagnosis, stats map[string]containerStats) {
	fmt.Fprintf(w, "Herald — %s%s\n", cmp.Or(s.ServerName, "unknown server"), stackSummary(s))
	checks.RenderProblems(w)
	if cfg != nil {
		printStacks(w, s, stats)
		if cfg.Server.DeployDomain != "" {
			fmt.Fprintf(w, "\nStatus page: https://%s\n", cfg.Server.DeployDomain)
		}
	}
	if verbose {
		checks.RenderDetails(w)
	}
}

func printStacks(w io.Writer, s *status.ServerStatus, stats map[string]containerStats) {
	fmt.Fprintln(w)
	if s.ServerRepoCommit != "" {
		fmt.Fprintf(w, "Server repo  %s\n", s.ServerRepoCommit)
	}

	caddy := "○ stopped"
	if !s.Caddy.Needed {
		caddy = "– not needed (no domains)"
	} else if s.Caddy.Running {
		parts := []string{"● running"}
		if s.Caddy.Uptime != "" {
			parts = append(parts, "up "+s.Caddy.Uptime)
		}
		if s.Caddy.DomainCount > 0 {
			parts = append(parts, fmt.Sprintf("%d domains", s.Caddy.DomainCount))
		}
		if s.Caddy.Email != "" {
			parts = append(parts, s.Caddy.Email)
		}
		caddy = strings.Join(parts, " · ")
	}
	fmt.Fprintf(w, "Caddy    %s\n", caddy)

	// Stacks.
	if len(s.Stacks) > 0 {
		fmt.Fprintf(w, "\nStacks\n")
		tbl := ui.NewTable("  ", "NAME", "STATUS", "CONT", "CPU", "MEM", "LAST DEPLOY", "DOMAIN", "VERSION").
			RightAlign(2, 3, 4)
		for _, st := range s.Stacks {
			cont, cpu, mem := "-", "-", "-"
			if st.State != "not deployed" {
				cont = fmt.Sprintf("%d/%d", st.ContainersUp, st.ContainersTotal)
				if cs, ok := stats[st.Name]; ok {
					cpu = fmt.Sprintf("%.1f%%", cs.cpuPercent)
					mem = humanizeBytes(cs.memBytes)
				}
			}
			tbl.Row(st.Name, stackGlyph(st.State)+" "+st.State, cont, cpu, mem, lastDeploy(st.LastDeploy), cmp.Or(st.Domain, "-"), deployedVersion(st.DeployedRef))
		}
		tbl.Render(w)
	}

	// Webhooks.
	if len(s.Webhooks) > 0 {
		header := "\nWebhooks"
		if !s.WebhookSyncedAt.IsZero() {
			header += "   synced " + s.WebhookSyncedAt.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(w, "%s\n", header)
		tbl := ui.NewTable("  ", "REPO", "STATUS")
		for _, wh := range s.Webhooks {
			whStatus := "✗ not registered"
			switch {
			case wh.Unknown:
				whStatus = "? unknown"
			case wh.Registered:
				whStatus = "● registered"
			}
			tbl.Row(wh.Repo, whStatus)
		}
		tbl.Render(w)
	}
}

// lastDeploy is how the last try ended and when. An attempt without an end is
// either running or was interrupted; the checks above tell which.
func lastDeploy(a *deployer.Attempt) string {
	switch {
	case a == nil:
		return "-"
	case a.Ended.IsZero():
		return string(deployer.Deploying)
	}
	return string(a.Outcome) + " " + a.Ended.Local().Format("01-02 15:04")
}

// deployedVersion shortens a version for the table: a native stack's is a whole
// SHA-256.
func deployedVersion(v string) string {
	if tag, ok := strings.CutPrefix(v, "refs/tags/"); ok {
		v = "tag:" + tag
	}
	if source, sum, ok := strings.Cut(v, "@"); ok && len(sum) > 12 {
		v = source + "@" + sum[:12]
	}
	return cmp.Or(v, "-")
}

func init() {
	statusCmd.GroupID = "daemon"
	rootCmd.AddCommand(statusCmd, doctorCmd)
	statusCmd.Flags().BoolVar(&statusJSON, "json", false, "Output as JSON")
}
