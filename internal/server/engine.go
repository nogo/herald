package server

import (
	"context"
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
	"github.com/nogo/herald/internal/atomicfile"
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
	Runtime, Version, Outcome string
	Inputs                    string // the stack directory that all containers run with, empty when some may not
	Held                      bool
	Redeploy                  bool `json:",omitempty"` // the pending release came from an explicit deploy
	Rejected                  string
	Routes                    map[string]route `json:",omitempty"` // what the last good version serves, by domain
	At                        time.Time        `json:",omitzero"`  // when the outcome came, zero in older journals
	LogCommand                string           `json:",omitempty"`
	Reason                    string           `json:",omitempty"` // why it failed
}

const maxReason = 1 << 10

// result notes how an operation ended, when and why.
func (r *record) result(outcome string, err error) {
	r.Redeploy = false
	r.Outcome, r.At, r.Reason, r.LogCommand = outcome, time.Now().UTC(), "", ""
	if err != nil {
		// A terminal will print this. It may quote the output of other programs.
		if failure, ok := errors.AsType[*runtimeFailure](err); ok {
			r.LogCommand = failure.command
		}
		text := visible(err.Error())
		r.Reason = strings.ToValidUTF8(text[:min(len(text), maxReason)], "")
	}
}

// keepsRuntime refuses another runtime for a stack that has one. Nothing would
// stop what the old one started.
func (r record) keepsRuntime(spec stack) error {
	if r.Runtime != "" && r.Runtime != spec.Runtime {
		return fmt.Errorf("it was deployed with %s, use a new name to change the runtime", r.Runtime)
	}
	return nil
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
	return atomicfile.Write(filepath.Join(s.dir, "journal.json"), data, 0600)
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
	stopErr := s.late(work, s.stop(work, name, r.Runtime))
	if err = errors.Join(stopErr, s.writeRoutes(ctx, j)); err != nil {
		r.result("stop failed", err)
		err = Shown{err}
	} else {
		r.Routes = nil
		r.result("stopped", nil)
	}
	j.Records[name] = r
	_, gone := s.approved(ctx, j)
	s.tell(recordNews(name, r, true, gone(name)))
	return withShown(err, s.write(j), s.publish(j))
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
	stacks, err := s.verify(ctx, j.Approved)
	if err != nil {
		return err
	}
	if target != "" {
		if _, ok := stacks[target]; !ok {
			return noStack(target, stacks)
		}
	}
	for name := range stacks {
		if target == "" {
			s.width = max(s.width, len(name)) // align the lines of all stacks
		}
	}
	var failures, others []error
	for _, name := range slices.Sorted(maps.Keys(stacks)) {
		spec := stacks[name]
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
			s.tell(recordNews(name, r, true, false))
			failures = append(failures, fmt.Errorf("%s: %w", name, err))
		}
	}
	if target == "" && ctx.Err() == nil {
		j.Owed = owed{}
		others = append(others, s.write(j))
	}
	if full {
		for _, name := range slices.Sorted(maps.Keys(j.Records)) {
			if _, ok := stacks[name]; !ok {
				s.say(name, "not in the infrastructure any more, left alone")
			}
		}
	}
	var failed error
	if len(failures) > 0 {
		failed = Shown{errors.Join(failures...)}
	}
	return withShown(failed, append(others, s.publish(j), s.writeRoutes(ctx, j))...)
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
	if err := r.keepsRuntime(spec); err != nil {
		// The push check refuses this, but the first deploy may end after it. The
		// record keeps the old runtime, because down has to stop that one.
		r.result("failed", err)
		j.Records[name] = r
		return errors.Join(err, s.write(*j))
	}
	// A fresh deploy starts every container of the stack anew, because Compose and
	// systemd do not notice a changed file or secret. An app release is not fresh:
	// the database next to the app runs on.
	fresh := manual || spec.tree != r.Inputs
	settled := !fresh && r.Outcome == "deployed"
	if settled && !push && allowed == "" {
		s.say(name, "unchanged")
		return nil
	}
	work, cancel := context.WithTimeout(ctx, s.limit)
	defer cancel()
	lastSuccess := r.Version
	r.Runtime = spec.Runtime
	version, err := s.resolve(work, j.Approved, spec)
	if err != nil {
		err = s.late(work, err)
		// The event or approval that led here is already consumed. Without this
		// record, status would show the old outcome and sync would not retry.
		r.result("failed", err)
		j.Records[name] = r
		return errors.Join(err, s.write(*j))
	}
	// A decision may already have moved the request into owed work
	// when a newer commit displaces it.
	if spec.Release == "approval" {
		if previous := j.releaseRequest(name); previous != "" && previous != version {
			s.report(work, spec.Repo, name, previous, "failure")
		}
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

	if allowed == version && r.Redeploy {
		fresh = true
	}
	if fresh {
		r.Inputs = "" // a failure leaves a mix, and the next deploy starts fresh again
	}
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
	// Bad routes must show before the app restarts, and as a failure of this stack.
	records, text, err := s.addRoutes(work, *j, name, spec)
	if err == nil {
		err = s.apply(work, name, spec, version, lastSuccess, fresh)
	}
	if err == nil {
		err = s.publishRoutes(text)
	}
	err = s.late(work, err)
	state := "success"
	if err != nil {
		state = "failure"
		r.result("failed", err)
	} else {
		j.Records = records
		r.Held = false
		r.result("deployed", nil)
		r.Inputs = spec.tree
		r.Version = version
		r.Rejected = ""
		r.Routes = records[name].Routes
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
	pending := j.Pending[name]
	// Sync can revisit the same request before the operator decides.
	redeploy := manual || r.Redeploy && pending.Revision == version && pending.Base == j.Approved && time.Now().Before(pending.Expires)
	r.result("awaiting approval", nil)
	r.Redeploy = redeploy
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
func (s server) resolve(ctx context.Context, rev string, spec stack) (string, error) {
	switch {
	case spec.Runtime == "podman":
		return s.image(ctx, spec)
	case spec.Repo != "":
		return spec.commit(ctx)
	}
	return rev, nil
}
