// Package approval lets one operator review changes. Only the worker can
// publish requests. Only the passkey service writes decisions.
package approval

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Request struct {
	ID, Kind, Stack, Revision, Base, Detail string
	Expires                                 time.Time
}

func New(kind, stack, rev, base, detail string) Request {
	return Request{ID: rand.Text(), Kind: kind, Stack: stack, Revision: rev, Base: base, Detail: detail, Expires: time.Now().UTC().Add(24 * time.Hour)}
}

type Paths struct {
	State, Inbox, Decisions string
}

func (p Paths) List() ([]Request, error) {
	f, err := os.Open(p.Inbox)
	if errors.Is(err, os.ErrNotExist) {
		return []Request{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var items []Request
	if err := json.NewDecoder(io.LimitReader(f, 2<<20)).Decode(&items); err != nil {
		return nil, err
	}
	current := make([]Request, 0, len(items))
	for _, item := range items {
		if time.Now().Before(item.Expires) {
			current = append(current, item)
		}
	}
	return current, nil
}

// Decide publishes a complete decision with one mkdir. No URL parameter
// ever becomes a path. The worker independently checks the ID and revision.
func (p Paths) Decide(req Request, action string) error {
	if action != "approve" && action != "reject" {
		return errors.New("invalid action")
	}
	items, err := p.List()
	if err != nil {
		return err
	}
	for _, item := range items {
		if item.ID == req.ID && item.Revision == req.Revision && item.Base == req.Base && filepath.Base(item.ID) == item.ID {
			// The portal serializes decisions. A second browser may still
			// have a valid review ticket until the worker republishes.
			for _, suffix := range []string{".approve", ".reject"} {
				if _, err := os.Lstat(filepath.Join(p.Decisions, item.ID+suffix)); !errors.Is(err, os.ErrNotExist) {
					return errors.New("decision already queued or inaccessible")
				}
			}
			return os.Mkdir(filepath.Join(p.Decisions, item.ID+"."+action), 0700)
		}
	}
	return errors.New("review expired or superseded")
}

func (p Paths) Enrollment(w io.Writer) error {
	if _, err := os.Stat(filepath.Join(p.State, "operator.json")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("operator already enrolled or inaccessible")
	}
	code := rand.Text()
	if err := writeState(p.State, "enroll", []byte(enrollmentDigest(code))); err != nil {
		return err
	}
	fmt.Fprintln(w, "One-time passkey enrollment code (10 minutes)", code)
	return nil
}

func (p Paths) validCode(code string) bool {
	path := filepath.Join(p.State, "enroll")
	info, err := os.Stat(path)
	if err != nil || time.Since(info.ModTime()) >= 10*time.Minute {
		return false
	}
	digest, err := os.ReadFile(path)
	return err == nil && string(digest) == enrollmentDigest(code)
}

func enrollmentDigest(code string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.TrimSpace(code))))
}

func writeState(dir, name string, data []byte) error {
	f, err := os.CreateTemp(dir, ".next-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync() // an empty operator.json after a power cut would lock the operator out
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}
