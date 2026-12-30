package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nogo/herald/internal/config"
)

var (
	namePattern   = regexp.MustCompile("^[a-z][a-z0-9-]{0,47}$")
	objectPattern = regexp.MustCompile("^[a-f0-9]{40}$")
	sourcePattern = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9_][A-Za-z0-9_.-]{0,99}$")
	branchPattern = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._/-]{0,199}$")
)

func nameOK(name string) bool { return namePattern.MatchString(name) }
func (s server) repo() string { return filepath.Join(s.dir, "server.git") }

func (s server) init(ctx context.Context) error {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return err
	}
	if err := os.Mkdir(s.repo(), 0700); err != nil {
		return fmt.Errorf("creating a fresh server repo: %w", err)
	}
	if err := command(ctx, "git", "init", "--bare", "--object-format=sha1", "-b", "main", s.repo()).Run(); err != nil {
		return err
	}
	// Keep reviewable definitions textual even when a proposal sets Git attributes.
	if err := save(filepath.Join(s.repo(), "info", "attributes"), []byte("server.json diff\nstacks/*/compose.yml diff\nstacks/*/app.container diff\nstacks/*/image diff\nstacks/*/app -diff\n"), 0600); err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	quote := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\\''") + "'" }
	prefix := "#!/bin/sh\nexport HERALD_DIR=" + quote(s.dir) + " HERALD_SERVER=" + quote(s.id) + " HERALD_ORIGIN=" + quote(s.origin) + " HERALD_PENDING=" + quote(s.reviews.Inbox) + " HERALD_DECISIONS=" + quote(s.reviews.Decisions) + " HERALD_ROUTES=" + quote(s.routes) + "\nexec " + quote(binary) + " "
	for hook, action := range map[string]string{"pre-receive": "check-push", "post-receive": "receive"} {
		if err := save(filepath.Join(s.repo(), "hooks", hook), []byte(prefix+action+"\n"), 0700); err != nil {
			return err
		}
	}
	fmt.Fprintln(s.out, s.repo())
	return nil
}

func (s server) git(ctx context.Context, args ...string) *exec.Cmd {
	c := command(ctx, "git", append([]string{"--git-dir=" + s.repo()}, args...)...)
	for _, key := range []string{"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_QUARANTINE_PATH"} {
		if val := os.Getenv(key); val != "" {
			c.Env = append(c.Env, key+"="+val)
		}
	}
	return c
}

func read(c *exec.Cmd, limit int64) (string, error) {
	r, err := c.StdoutPipe()
	if err != nil {
		return "", err
	}
	if err = c.Start(); err != nil {
		return "", err
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	r.Close()
	waitErr := c.Wait()
	if int64(len(data)) > limit {
		return "", errors.New("input exceeds size limit")
	}
	if err != nil {
		return "", err
	}
	return string(data), waitErr
}

func (s server) checkPush(ctx context.Context, r io.Reader) error {
	data, err := io.ReadAll(io.LimitReader(r, 513))
	if err != nil {
		return err
	}
	fields := strings.Fields(string(data))
	if len(data) > 512 || len(fields) != 3 || fields[2] != "refs/heads/main" || !objectPattern.MatchString(fields[0]) || !objectPattern.MatchString(fields[1]) || fields[1] == strings.Repeat("0", 40) {
		return errors.New("push one update to main without deleting it")
	}
	if fields[0] != strings.Repeat("0", 40) && s.git(ctx, "merge-base", "--is-ancestor", fields[0], fields[1]).Run() != nil {
		return errors.New("main only accepts fast-forward updates")
	}
	cfg, err := s.verify(ctx, fields[1])
	if err != nil {
		return err
	}
	if err = s.checkFiles(ctx, fields[1], cfg); err != nil {
		return err
	}
	j, err := s.load()
	if err != nil {
		return err
	}
	_, err = s.reviewDiff(ctx, j.Approved, fields[1])
	return err
}

type manifest struct {
	Server string           `json:"server"`
	Stacks map[string]stack `json:"stacks"`
}
type stack struct {
	Runtime string             `json:"runtime"`
	Repo    string             `json:"repo,omitempty"`
	Branch  string             `json:"branch,omitempty"`
	Release string             `json:"release,omitempty"`
	Domain  string             `json:"domain,omitempty"`
	Port    int                `json:"port,omitempty"`
	Secrets []config.SecretRef `json:"secrets,omitempty"`
}

var domainPattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

func validOrigin(origin string) bool {
	return strings.HasPrefix(origin, "https://") && domainPattern.MatchString(strings.TrimPrefix(origin, "https://"))
}

func (s server) verify(ctx context.Context, rev string) (manifest, error) {
	var cfg manifest
	if !objectPattern.MatchString(rev) {
		return cfg, errors.New("invalid commit")
	}
	raw, err := read(s.git(ctx, "cat-file", "blob", rev+":server.json"), 256<<10)
	if err != nil {
		return cfg, fmt.Errorf("reading server.json: %w", err)
	}
	if !reviewable(raw) {
		return cfg, fmt.Errorf("server.json: %w", errHidden)
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("reading server.json: %w", err)
	}
	if dec.Decode(new(any)) != io.EOF || cfg.Server != s.id || cfg.Stacks == nil || len(cfg.Stacks) > 256 {
		return cfg, errors.New("server.json needs the local server name and at most 256 stacks")
	}
	domains := map[string]bool{strings.TrimPrefix(s.origin, "https://"): true}
	for name, spec := range cfg.Stacks {
		if !nameOK(name) || !config.ValidStackName(name) || len(name) > 25 {
			return cfg, fmt.Errorf("invalid stack name %q", name)
		}
		if spec.Domain != "" {
			if s.local() {
				return cfg, errors.New("local approvals have no Caddy routes")
			}
			if !domainPattern.MatchString(spec.Domain) || domains[spec.Domain] || spec.Port < 1024 || spec.Port > 65535 {
				return cfg, fmt.Errorf("%s: use a distinct domain and a loopback port between 1024 and 65535", name)
			}
			domains[spec.Domain] = true
		} else if spec.Port != 0 {
			return cfg, fmt.Errorf("%s: port requires domain", name)
		}
		for i, ref := range spec.Secrets {
			if err := ref.ValidateGeneration("stack", name, i); err != nil {
				return cfg, err
			}
			if !strings.HasPrefix(ref.Key, name+"/") || !config.ValidSecretKey(ref.Key) || ref.Target == "" {
				return cfg, fmt.Errorf("%s: invalid secret reference", name)
			}
			if spec.Runtime == "compose" && (ref.Type != "env" || !envName.MatchString(ref.Target)) {
				return cfg, fmt.Errorf("%s: Compose requires env secrets with uppercase targets", name)
			}
		}
		if err := spec.validate(); err != nil {
			return cfg, fmt.Errorf("%s: %w", name, err)
		}
	}
	return cfg, nil
}

var errHidden = errors.New("use UTF-8 text with LF line ends and without control or invisible characters")

// reviewable refuses text that a browser shows differently from how a parser
// reads it. YAML ends a comment at a carriage return, NEL or U+2028, while the
// approval page keeps the hidden line inside the comment. Bidirectional and
// zero-width characters reorder or hide what the operator approves.
func reviewable(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsFunc(text, hidden)
}

func hidden(r rune) bool {
	return r != '\n' && r != '\t' && unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
}

// visible spells out what reviewable refuses. A stack directory may hold a
// README with CRLF or emoji, and the diff must still show and delete it.
func visible(text string) string {
	var b strings.Builder
	for len(text) > 0 {
		r, size := utf8.DecodeRuneInString(text)
		switch {
		case r == utf8.RuneError && size == 1:
			fmt.Fprintf(&b, "<0x%02X>", text[0])
		case hidden(r):
			fmt.Fprintf(&b, "<%U>", r)
		default:
			b.WriteString(text[:size])
		}
		text = text[size:]
	}
	return b.String()
}

var envName = regexp.MustCompile(`^APP_[A-Z0-9_]+$`)

func (spec stack) validate() error {
	switch spec.Release {
	case "", "continuous", "approval", "manual", "tagged":
	default:
		return errors.New("release must be continuous, tagged, approval or manual")
	}
	if spec.Repo == "" && spec.Release != "" && spec.Release != "manual" {
		return errors.New("only repo stacks have an independent release policy")
	}
	if spec.Release == "tagged" {
		if spec.Branch != "" {
			return errors.New("tagged follows version tags, omit branch")
		}
		spec.Branch = "tagged"
	}
	switch spec.Runtime {
	case "podman":
		if spec.Repo != "" || spec.Branch != "" || len(spec.Secrets) != 0 || spec.Domain != "" {
			return errors.New("podman uses an infrastructure-owned service and a pinned image only")
		}
		return nil
	case "compose", "quadlet", "native":
	default:
		return errors.New("runtime must be compose, quadlet, native or podman")
	}
	if spec.Repo == "" && spec.Branch == "" {
		return nil
	}
	if spec.Runtime == "native" {
		return errors.New("native requires an approved binary in the server repo")
	}
	if !sourcePattern.MatchString(spec.Repo) || !branchPattern.MatchString(spec.Branch) || strings.Contains(spec.Branch, "..") || strings.Contains(spec.Branch, "//") {
		return errors.New("supply a GitHub owner/repo and branch")
	}
	return nil
}
