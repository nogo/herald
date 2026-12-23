package deployer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/nogo/herald/internal/config"
)

// Record is what Herald did with one stack: <deploy dir>/record.json. It holds
// one attempt and no history, so it never grows. What the app does right now is
// not in it; ask the runtime for that.
type Record struct {
	// Approved is when a person deployed the stack on this server. Zero means that
	// no push may deploy it: nobody did yet, or `herald down` took it back.
	Approved time.Time       `json:"approved,omitzero"`
	Deployed *DeployedRecord `json:"deployed,omitempty"` // the last version that worked
	Attempt  *Attempt        `json:"attempt,omitempty"`  // the last try
	// Broken is the trigger of the last deploy that failed since Deployed. The app
	// may run that version, or none, until a deploy works. Attempt alone does not
	// say so: a later one that was blocked replaces it.
	Broken Trigger `json:"broken,omitempty"`
}

// DeployedRecord is the last version that worked.
type DeployedRecord struct {
	Version string `json:"version"` // "<ref>@<commit>", "path@<server repo commit>" or "native@<sha256>"
	// Entry is the config.yml entry it was deployed with. Nil for a deploy from
	// before 6.0 whose entry has changed since; EntryHash stands in for it.
	Entry     *config.Stack `json:"entry,omitempty"`
	EntryHash string        `json:"entry_hash,omitempty"`
	At        time.Time     `json:"at"`
}

// Attempt is one try. Herald writes it before each step, so an attempt without
// Ended is running or was interrupted.
type Attempt struct {
	Trigger Trigger   `json:"trigger"`
	Version string    `json:"version,omitempty"`
	Commit  string    `json:"commit,omitempty"` // the pushed commit that waits for the answer
	Step    string    `json:"step,omitempty"`
	Outcome Outcome   `json:"outcome,omitempty"`
	Message string    `json:"message,omitempty"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended,omitzero"`
}

// Stopped reports whether `herald down` stopped the stack. A stack that nobody
// has deployed yet has no approval either, but also no history.
func (r *Record) Stopped() bool {
	return r.Approved.IsZero() && (r.Deployed != nil || r.Attempt != nil)
}

// maxMessage bounds the error text a record keeps.
const maxMessage = 4000

const (
	recordFile = "record.json"
	lockFile   = "deploy.lock"

	// What Herald 5 wrote instead of a record.
	oldRefStamp    = "deployed_ref"    // "<ref>@<commit>"
	oldConfigStamp = "deployed_config" // config.Stack.Hash of the deployed entry
)

// Record reads the stack's record. A stack without one gets an empty record,
// and one that Herald 5 deployed counts as approved.
func (i Instance) Record() (*Record, error) {
	data, err := os.ReadFile(filepath.Join(i.Dir, recordFile))
	if errors.Is(err, fs.ErrNotExist) {
		return i.oldRecord(), nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the stack's record: %w", err)
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("reading %s: %w; delete the file to start over, the app keeps running", filepath.Join(i.Dir, recordFile), err)
	}
	return &rec, nil
}

func (i Instance) oldRecord() *Record {
	path := filepath.Join(i.Dir, oldRefStamp)
	ref, err := os.ReadFile(path)
	info, statErr := os.Stat(path)
	if err != nil || statErr != nil {
		return &Record{}
	}
	hash, _ := os.ReadFile(filepath.Join(i.Dir, oldConfigStamp))
	at := info.ModTime().UTC()
	return &Record{Approved: at, Deployed: &DeployedRecord{
		Version:   strings.TrimSpace(string(ref)),
		EntryHash: strings.TrimSpace(string(hash)),
		At:        at,
	}}
}

// save replaces the record. Only the herald user can read it, because an error
// can hold output of the app. Callers hold the stack's lock.
func (i Instance) save(rec *Record) error {
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding the stack's record: %w", err)
	}
	path := filepath.Join(i.Dir, recordFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return fmt.Errorf("writing the stack's record: %w", err)
	}
	i.giveToOwner(tmp)
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("writing the stack's record: %w", err)
	}
	// They would bring an old approval back if the record is ever deleted.
	os.Remove(filepath.Join(i.Dir, oldRefStamp))
	os.Remove(filepath.Join(i.Dir, oldConfigStamp))
	return nil
}

// AdoptOldRecord turns what Herald 5 wrote about a stack into a record, with the
// entry when it has not changed since. Without the entry, a later mistake in
// config.yml could not fall back to it.
func (i Instance) AdoptOldRecord(stack config.Stack) error {
	if _, err := os.Stat(filepath.Join(i.Dir, recordFile)); err == nil || i.oldRecord().Deployed == nil {
		return nil
	}
	unlock, ok, err := i.tryLock()
	if err != nil || !ok {
		return err // a deploy is running and writes the record itself
	}
	defer unlock()
	rec, err := i.Record()
	if err != nil || rec.Deployed == nil {
		return err
	}
	if rec.Deployed.EntryHash == stack.Hash() {
		rec.Deployed.Entry, rec.Deployed.EntryHash = &stack, ""
	}
	return i.save(rec)
}

// entryDiffers reports whether the entry changed since the deploy. A deploy from
// before Herald kept a hash cannot tell, which counts as no.
func (r *DeployedRecord) entryDiffers(stack config.Stack) bool {
	if r.Entry != nil {
		return r.Entry.Hash() != stack.Hash()
	}
	return r.EntryHash != "" && r.EntryHash != stack.Hash()
}

// end closes the attempt.
func (r *Record) end(outcome Outcome, message string) {
	a := r.Attempt
	switch outcome {
	case Failed:
		r.Broken = a.Trigger
	case Deployed:
		r.Broken = ""
	}
	if len(message) > maxMessage {
		message = strings.ToValidUTF8(message[:maxMessage], "") + " …"
	}
	a.Outcome, a.Message, a.Ended = outcome, message, time.Now().UTC()
}

// giveToOwner hands a file that root wrote to whoever owns the services dir, or
// the daemon could not replace it after a `sudo herald deploy`. Best-effort: an
// owner that stays wrong shows as an error of the next deploy.
func (i Instance) giveToOwner(path string) {
	if os.Geteuid() != 0 {
		return
	}
	info, err := os.Stat(filepath.Dir(i.Dir))
	if err != nil {
		return
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		_ = os.Lchown(path, int(st.Uid), int(st.Gid))
	}
}

// createDir makes the deploy dir.
func (i Instance) createDir() error {
	if _, err := os.Stat(i.Dir); err == nil {
		return nil
	}
	if err := os.MkdirAll(i.Dir, 0755); err != nil {
		return fmt.Errorf("creating deploy dir: %w", err)
	}
	i.giveToOwner(i.Dir)
	return nil
}

// tryLock takes the stack's lock, or reports false when a deploy holds it. The
// lock is on a file, so it also works between the daemon and a command, and the
// kernel drops it when the process dies.
func (i Instance) tryLock() (unlock func(), ok bool, err error) {
	path := filepath.Join(i.Dir, lockFile)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false, fmt.Errorf("locking the stack: %w", err)
	}
	i.giveToOwner(path)
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return func() { f.Close() }, true, nil
	}
	f.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("locking the stack: %w", err)
}

// lock waits for the stack's lock. busy is called once if it has to wait.
func (i Instance) lock(ctx context.Context, busy func()) (unlock func(), err error) {
	for first := true; ; first = false {
		unlock, ok, err := i.tryLock()
		if err != nil || ok {
			return unlock, err
		}
		if first {
			busy()
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("another deploy of this stack is still running: %w", ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Deploying reports whether a deploy of the stack runs right now, in whatever
// process.
func (i Instance) Deploying() bool {
	f, err := os.Open(filepath.Join(i.Dir, lockFile))
	if err != nil {
		return false
	}
	defer f.Close()
	// Shared, so that two readers do not see each other as a deploy.
	return errors.Is(syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
}

// Interrupted is a deploy whose process ended before it did.
type Interrupted struct {
	Stack   string
	Attempt Attempt
}

// EndInterrupted closes every attempt that nobody works on any more as failed,
// and returns them, so that the daemon can answer their pushes.
func EndInterrupted(servicesDir string) ([]Interrupted, error) {
	entries, err := os.ReadDir(servicesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("looking for interrupted deploys: %w", err)
	}
	var found []Interrupted
	var errs []error
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		inst := Instance{Dir: filepath.Join(servicesDir, e.Name())}
		if rec, err := inst.Record(); err != nil || rec.Attempt == nil || !rec.Attempt.Ended.IsZero() {
			errs = append(errs, err)
			continue
		}
		attempt, err := inst.endInterrupted()
		errs = append(errs, err)
		if attempt != nil {
			found = append(found, Interrupted{Stack: e.Name(), Attempt: *attempt})
		}
	}
	return found, errors.Join(errs...)
}

func (i Instance) endInterrupted() (*Attempt, error) {
	unlock, ok, err := i.tryLock()
	if err != nil || !ok {
		return nil, err // locked: somebody still works on it
	}
	defer unlock()
	rec, err := i.Record() // it may have ended before the lock was free
	if err != nil || rec.Attempt == nil || !rec.Attempt.Ended.IsZero() {
		return nil, err
	}
	rec.end(Failed, "Herald stopped during this step")
	return rec.Attempt, i.save(rec)
}
