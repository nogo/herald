package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nogo/herald/internal/approval"
)

type journal struct {
	Approved, Rejected string
	Pending            map[string]approval.Request
	Records            map[string]record
	Owed               owed
}

// owed is work that a push or a decision asked for. The journal has it before
// the marker goes, and keeps it until a pass over all stacks ends. A worker
// that dies in between loses nothing: the next drain or sync continues.
type owed struct {
	All     bool              // approved infrastructure that no pass has finished
	Events  map[string]bool   // pushed app branches, see eventKey
	Allowed map[string]string // stack name to the app commit the operator approved
}

func (o owed) any() bool { return o.All || len(o.Events)+len(o.Allowed) > 0 }

type record struct {
	Runtime, Inputs, Version, Outcome string
	Held                              bool
	Rejected, Domain                  string
	Port                              int
}

func (s server) load() (journal, error) {
	j := journal{Pending: map[string]approval.Request{}, Records: map[string]record{}}
	f, err := os.Open(filepath.Join(s.dir, "journal.json"))
	if errors.Is(err, os.ErrNotExist) {
		return j, nil
	}
	if err != nil {
		return j, err
	}
	defer f.Close()
	if err := json.NewDecoder(f).Decode(&j); err != nil {
		return j, err
	}
	if j.Pending == nil || j.Records == nil {
		return j, errors.New("invalid journal")
	}
	return j, nil
}

func (s server) write(j journal) error {
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	return save(filepath.Join(s.dir, "journal.json"), data, 0600)
}

func (s server) status() error {
	j, err := s.load()
	if err != nil {
		return err
	}
	fmt.Fprintln(s.out, "approved", j.Approved)
	if j.Owed.any() {
		fmt.Fprintln(s.out, "unfinished work, run sync if no worker is active")
	}
	for _, req := range j.Pending {
		fmt.Fprintln(s.out, req.Stack, "pending", req.Revision, s.reviewLink(req))
	}
	for _, name := range slices.Sorted(maps.Keys(j.Records)) {
		r := j.Records[name]
		fmt.Fprintf(s.out, "%s %s %s last-success=%s held=%t\n", name, r.Runtime, r.Outcome, r.Version, r.Held)
	}
	return nil
}

func (s server) down(ctx context.Context, name string) error {
	j, err := s.load()
	if err != nil {
		return err
	}
	r, ok := j.Records[name]
	if !ok {
		return errors.New("unknown stack")
	}
	// A failed stop must not re-enable automatic deployment.
	delete(j.Pending, name)
	delete(j.Owed.Allowed, name)
	r.Held = true
	r.Outcome = "stop pending"
	j.Records[name] = r
	if err := s.write(j); err != nil {
		return err
	}
	err = s.stop(ctx, name, r.Runtime)
	r.Outcome = "stopped"
	if err != nil {
		r.Outcome = "stop failed"
	}
	j.Records[name] = r
	fmt.Fprintln(s.out, name, r.Outcome)
	return errors.Join(err, s.write(j), s.publish(j), s.writeRoutes(j))
}

func (s server) reconcile(ctx context.Context, operation, target string) error {
	j, err := s.load()
	if err != nil {
		return err
	}
	if operation == "drain" {
		if err := s.takeEvents(&j); err != nil {
			return err
		}
	}
	tip, err := read(s.git(ctx, "rev-parse", "refs/heads/main"), 64)
	if err != nil {
		return errors.New("push infrastructure to main first")
	}
	tip = strings.TrimSpace(tip)
	if operation == "receive" {
		return s.propose(ctx, &j, tip)
	}
	if operation == "sync" && tip != j.Approved {
		if err := s.propose(ctx, &j, tip); err != nil {
			return err
		}
	}
	if operation == "drain" {
		if err := s.decisions(ctx, &j, tip); err != nil {
			return err
		}
	}
	if j.Approved == "" {
		if target != "" {
			return errors.New("infrastructure needs approval")
		}
		j.Owed = owed{}
		return s.write(j)
	}
	full := operation == "sync" || target == "" && j.Owed.All
	cfg, err := s.verify(ctx, j.Approved)
	if err != nil {
		return err
	}
	if target != "" {
		if _, ok := cfg.Stacks[target]; !ok {
			return errors.New("stack absent from approved infrastructure")
		}
	}
	var failures []error
	for _, name := range slices.Sorted(maps.Keys(cfg.Stacks)) {
		spec := cfg.Stacks[name]
		if target != "" && name != target {
			continue
		}
		pushed := spec.Repo != "" && j.Owed.Events[eventKey(spec.Repo, spec.ref())]
		allowed := j.Owed.Allowed[name]
		if !full && target == "" && !pushed && allowed == "" {
			continue
		}
		if err := s.release(ctx, &j, name, spec, target != "", pushed, allowed); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", name, err))
		}
	}
	// A pass that ran out of time did not reach every stack.
	if target == "" && ctx.Err() == nil {
		j.Owed = owed{}
		failures = append(failures, s.write(j))
	}
	if full {
		for _, name := range slices.Sorted(maps.Keys(j.Records)) {
			if _, ok := cfg.Stacks[name]; !ok {
				fmt.Fprintln(s.out, name, "orphan, left alone")
			}
		}
	}
	return errors.Join(errors.Join(failures...), s.publish(j), s.writeRoutes(j))
}

// release decides whether a stack changes, and to which exact version. Only
// apply touches the runtime, and it gets that version without a say in it.
func (s server) release(ctx context.Context, j *journal, name string, spec stack, manual, push bool, allowed string) error {
	r := j.Records[name]
	// Only an explicit deploy opens a request for a held stack, so an approval
	// may resume it. Until then the hold stays and no route is published.
	if r.Held && !manual && allowed == "" {
		fmt.Fprintln(s.out, name, "held")
		return nil
	}
	if spec.Release == "manual" && !manual {
		fmt.Fprintln(s.out, name, "manual")
		return nil
	}
	if r.Runtime != "" && r.Runtime != spec.Runtime {
		return errors.New("use a new name to change runtime")
	}
	inputs, err := s.inputs(ctx, j.Approved, name, spec)
	if err != nil {
		return err
	}
	settled := !manual && inputs == r.Inputs && r.Outcome == "deployed"
	if settled && !push && allowed == "" {
		fmt.Fprintln(s.out, name, "unchanged")
		return nil
	}
	lastSuccess := r.Version
	r.Runtime = spec.Runtime
	version, err := s.resolve(ctx, j.Approved, name, spec)
	if err != nil {
		// The event or approval that led here is already consumed. Without this
		// record, status would show the old outcome and sync would not retry.
		r.Outcome = "failed"
		j.Records[name] = r
		return errors.Join(err, s.write(*j))
	}
	if settled && version == r.Version {
		fmt.Fprintln(s.out, name, "unchanged")
		delete(j.Pending, name)
		return s.write(*j)
	}
	if spec.Release == "approval" && version != allowed {
		if !manual && version == r.Rejected {
			delete(j.Pending, name)
			r.Outcome = "rejected"
			j.Records[name] = r
			return s.write(*j)
		}
		return s.requestRelease(ctx, j, name, spec, r, version, manual)
	}

	r.Held = false
	r.Outcome = "pending"
	j.Records[name] = r
	if err := s.write(*j); err != nil {
		return err
	}
	report := push || allowed != ""
	if report {
		s.report(ctx, spec.Repo, name, version, "pending")
	}
	err = s.apply(ctx, j.Approved, name, spec, version, lastSuccess)
	state := "success"
	if err != nil {
		state = "failure"
		r.Outcome = "failed"
	} else {
		r.Outcome = "deployed"
		r.Inputs = inputs
		r.Version = version
		r.Rejected = ""
		r.Domain, r.Port = spec.Domain, spec.Port
	}
	j.Records[name] = r
	if saveErr := s.write(*j); saveErr != nil {
		return errors.Join(err, saveErr)
	}
	if report {
		s.report(ctx, spec.Repo, name, version, state)
	}
	fmt.Fprintln(s.out, name, r.Outcome, version)
	return err
}

// requestRelease asks the operator to approve one exact app commit.
func (s server) requestRelease(ctx context.Context, j *journal, name string, spec stack, r record, version string, manual bool) error {
	if manual {
		r.Rejected = ""
	}
	r.Outcome = "awaiting approval"
	j.Records[name] = r
	detail := fmt.Sprintf("%s · %s\nPrevious release %s\nhttps://github.com/%s/commit/%s", spec.Repo, spec.Branch, r.Version, spec.Repo, version)
	if r.Version != "" {
		detail += "\nhttps://github.com/" + spec.Repo + "/compare/" + r.Version + "..." + version
	}
	if j.Pending[name].Revision != version {
		s.report(ctx, spec.Repo, name, version, "pending")
	}
	return s.request(j, name, "Application release", version, j.Approved, detail)
}

// resolve names what a release would run: an app commit, a pinned image or, for
// a stack without an app repository, the approved infrastructure commit.
func (s server) resolve(ctx context.Context, rev, name string, spec stack) (string, error) {
	switch {
	case spec.Runtime == "podman":
		return s.image(ctx, rev, name)
	case spec.Repo != "":
		return spec.commit(ctx)
	}
	return rev, nil
}

func (s server) inputs(ctx context.Context, rev, name string, spec stack) (string, error) {
	tree, err := read(s.git(ctx, "rev-parse", "--verify", rev+":stacks/"+name), 64)
	if err != nil {
		return "", errors.New("missing stack directory")
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%x", strings.TrimSpace(tree), sha256.Sum256(data)), nil
}

func (s server) writeRoutes(j journal) error {
	if s.routes == "" {
		return nil
	}
	var b strings.Builder
	b.WriteString("# Written by Herald. Caddy 2.6 refuses to import an empty file.\n")
	seen := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(j.Records)) {
		r := j.Records[name]
		if r.Held || r.Domain == "" {
			continue
		}
		if seen[r.Domain] || !domainPattern.MatchString(r.Domain) || r.Port < 1024 || r.Port > 65535 {
			return errors.New("invalid or duplicate live domain, check for orphan stacks")
		}
		seen[r.Domain] = true
		fmt.Fprintf(&b, "%s {\n reverse_proxy 127.0.0.1:%d\n}\n", r.Domain, r.Port)
	}
	if old, err := os.ReadFile(s.routes); err == nil && string(old) == b.String() {
		return nil
	}
	return save(s.routes, []byte(b.String()), 0640)
}
