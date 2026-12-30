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
	"time"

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
	At                                time.Time `json:",omitzero"`  // when the outcome came, zero in older journals
	Reason                            string    `json:",omitempty"` // why it failed
}

const maxReason = 1 << 10

// result notes how an operation ended, when and why.
func (r *record) result(outcome string, err error) {
	r.Outcome, r.At, r.Reason = outcome, time.Now().UTC(), ""
	if err != nil {
		// A terminal will print this. It may quote the output of other programs.
		text := visible(err.Error())
		r.Reason = strings.ToValidUTF8(text[:min(len(text), maxReason)], "")
	}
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

// noStack helps with a mistyped name.
func noStack[V any](name string, known map[string]V) error {
	if len(known) == 0 {
		return fmt.Errorf("there is no stack %s, this server has none yet", name)
	}
	return fmt.Errorf("there is no stack %s, this server has %s", name, strings.Join(slices.Sorted(maps.Keys(known)), ", "))
}

func (s server) down(ctx context.Context, name string) error {
	j, err := s.load()
	if err != nil {
		return err
	}
	r, ok := j.Records[name]
	if !ok {
		return noStack(name, j.Records)
	}
	// A failed stop must not re-enable automatic deployment.
	delete(j.Pending, name)
	delete(j.Owed.Allowed, name)
	r.Held = true
	r.result("stop pending", nil)
	j.Records[name] = r
	if err := s.write(j); err != nil {
		return err
	}
	s.say(name, "stopping")
	work, cancel := context.WithTimeout(ctx, s.limit)
	defer cancel()
	if err = s.late(work, s.stop(work, name, r.Runtime)); err != nil {
		r.result("stop failed", err)
		err = Shown{err}
	} else {
		r.result("stopped", nil)
	}
	j.Records[name] = r
	s.tell(recordNews(name, r, true))
	return withShown(err, s.write(j), s.publish(j), s.writeRoutes(j))
}

// late says so when a step failed only because the stack ran out of time.
func (s server) late(work context.Context, err error) error {
	if err != nil && errors.Is(work.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("not done after %s: %w", span(s.limit), err)
	}
	return err
}

// withShown returns shown alone when nothing else failed. Otherwise the caller
// has to print the errors that the output does not explain.
func withShown(shown error, others ...error) error {
	if err := errors.Join(others...); err != nil {
		return err
	}
	return shown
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
			return errors.New("approve the infrastructure first, sudo herald shows the request")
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
			return noStack(target, cfg.Stacks)
		}
	}
	for name := range cfg.Stacks {
		if target == "" {
			s.width = max(s.width, len(name)) // align the lines of all stacks
		}
	}
	var failures, others []error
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
			r := j.Records[name]
			r.result("failed", err)
			s.tell(recordNews(name, r, true))
			failures = append(failures, fmt.Errorf("%s: %w", name, err))
		}
	}
	if target == "" && ctx.Err() == nil {
		j.Owed = owed{}
		others = append(others, s.write(j))
	}
	if full {
		for _, name := range slices.Sorted(maps.Keys(j.Records)) {
			if _, ok := cfg.Stacks[name]; !ok {
				s.say(name, "not in the infrastructure any more, left alone")
			}
		}
	}
	var failed error
	if len(failures) > 0 {
		failed = Shown{errors.Join(failures...)}
	}
	return withShown(failed, append(others, s.publish(j), s.writeRoutes(j))...)
}

// release decides whether a stack changes, and to which exact version. Only
// apply touches the runtime, and it gets that version without a say in it.
func (s server) release(ctx context.Context, j *journal, name string, spec stack, manual, push bool, allowed string) error {
	r := j.Records[name]
	// Only an explicit deploy opens a request for a held stack, so an approval
	// may resume it. Until then the hold stays and no route is published.
	if r.Held && !manual && allowed == "" {
		s.say(name, "stays stopped, sudo herald deploy "+name+" resumes it")
		return nil
	}
	if spec.Release == "manual" && !manual {
		s.say(name, "waits for sudo herald deploy "+name)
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
		s.say(name, "unchanged")
		return nil
	}
	work, cancel := context.WithTimeout(ctx, s.limit)
	defer cancel()
	lastSuccess := r.Version
	r.Runtime = spec.Runtime
	version, err := s.resolve(work, j.Approved, name, spec)
	if err != nil {
		err = s.late(work, err)
		// The event or approval that led here is already consumed. Without this
		// record, status would show the old outcome and sync would not retry.
		r.result("failed", err)
		j.Records[name] = r
		return errors.Join(err, s.write(*j))
	}
	if settled && version == r.Version {
		s.say(name, "unchanged")
		delete(j.Pending, name)
		return s.write(*j)
	}
	if spec.Release == "approval" && version != allowed {
		if !manual && version == r.Rejected {
			delete(j.Pending, name)
			if r.Outcome != "rejected" { // keep the time of the decision
				r.result("rejected", nil)
			}
			j.Records[name] = r
			return s.write(*j)
		}
		return s.requestRelease(ctx, j, name, spec, r, version, manual)
	}

	r.Held = false
	r.result("pending", nil)
	j.Records[name] = r
	if err := s.write(*j); err != nil {
		return err
	}
	s.say(name, "deploying "+short(version))
	started := time.Now()
	report := push || allowed != ""
	if report {
		s.report(ctx, spec.Repo, name, version, "pending")
	}
	err = s.late(work, s.apply(work, j.Approved, name, spec, version, lastSuccess))
	state := "success"
	if err != nil {
		state = "failure"
		r.result("failed", err)
	} else {
		r.result("deployed", nil)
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
	if err == nil {
		s.say(name, "deployed "+short(version)+" in "+time.Since(started).Round(time.Second).String())
	}
	return err
}

// requestRelease asks the operator to approve one exact app commit.
func (s server) requestRelease(ctx context.Context, j *journal, name string, spec stack, r record, version string, manual bool) error {
	if manual {
		r.Rejected = ""
	}
	r.result("awaiting approval", nil)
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
	b.WriteString("# Written by Herald.\n")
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
