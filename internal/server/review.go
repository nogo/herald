package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nogo/herald/internal/approval"
	"github.com/nogo/herald/internal/atomicfile"
)

// The private journal is authoritative. The portal can read the projection
// and submit a decision ID. It cannot supply a revision or a stack name.
func (s server) publish(j journal) error {
	items := []approval.Request{}
	for _, name := range slices.Sorted(maps.Keys(j.Pending)) {
		req := j.Pending[name]
		if time.Now().Before(req.Expires) {
			items = append(items, req)
		}
	}
	data, err := json.Marshal(items)
	if err != nil {
		return err
	}
	return atomicfile.Write(s.reviews.Inbox, data, 0640)
}

func (s server) request(j *journal, key, kind, rev, base, detail string) error {
	r := j.Pending[key]
	if r.Revision != rev || r.Base != base || !time.Now().Before(r.Expires) {
		name := key
		if name == "" {
			name = s.id
		}
		r = approval.New(kind, name, rev, base, detail)
		j.Pending[key] = r
	}
	if err := s.write(*j); err != nil {
		return err
	}
	if err := s.publish(*j); err != nil {
		return err
	}
	s.tell(s.requestNews(r))
	return nil
}

func (s server) propose(ctx context.Context, j *journal, tip string) error {
	if tip == j.Approved || tip == j.Rejected {
		return nil
	}
	if j.Approved != "" && s.git(ctx, "merge-base", "--is-ancestor", j.Approved, tip).Run() != nil {
		return errors.New("main must descend from the approved revision")
	}
	if _, err := s.verify(ctx, tip); err != nil {
		return err
	}
	diff, err := s.reviewDiff(ctx, j.Approved, tip)
	if err != nil {
		return err
	}
	return s.request(j, "", infrastructure, tip, j.Approved, diff)
}

const maxDiff = 192 << 10

func (s server) reviewDiff(ctx context.Context, base, tip string) (string, error) {
	if base == "" {
		baseTree, err := read(s.git(ctx, "hash-object", "-t", "tree", "--stdin"), 64)
		if err != nil {
			return "", err
		}
		base = strings.TrimSpace(baseTree)
	}
	// A proposal can bring Git attributes that hide a change. This file wins over
	// them, and Git then shows every text as text and names every binary file.
	if err := atomicfile.Write(filepath.Join(s.repo(), "info", "attributes"), []byte("* !diff\n"), 0600); err != nil {
		return "", err
	}
	diff, err := read(s.git(ctx, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", "--full-index", base, tip, "--", "stacks"), maxDiff)
	if err != nil {
		return "", fmt.Errorf("cannot display complete infrastructure diff, split the push: %w", err)
	}
	if diff = visible(diff); len(diff) > maxDiff {
		return "", errors.New("cannot display complete infrastructure diff with its hidden characters, split the push")
	}
	return diff, nil
}

// DirectoryNotEmpty ignores dot files. Keep damaged entries on the same
// filesystem, outside the active queue, without traversing their contents.
const invalidMarker = ".invalid-"

func markers(dir *os.File, limit int) ([]os.DirEntry, error) {
	var entries []os.DirEntry
	for len(entries) < limit {
		batch, err := dir.ReadDir(limit - len(entries))
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range batch {
			if !strings.HasPrefix(entry.Name(), invalidMarker) {
				entries = append(entries, entry)
			}
		}
	}
	return entries, nil
}

func (s server) removeMarker(dir string, entry os.DirEntry) error {
	path := filepath.Join(dir, entry.Name())
	if entry.IsDir() {
		if err := os.Remove(path); !errors.Is(err, syscall.ENOTEMPTY) {
			return err
		}
	}
	aside := filepath.Join(dir, invalidMarker+rand.Text())
	if err := os.Rename(path, aside); err != nil {
		return err
	}
	fmt.Fprintln(s.out, "moved an invalid marker to", aside)
	return nil
}

func (s server) decisionMarkers(limit int) ([]os.DirEntry, error) {
	dir, err := os.Open(s.reviews.Decisions)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return markers(dir, limit)
}

func (s server) decisions(ctx context.Context, j *journal, tip string) error {
	files, err := s.decisionMarkers(514)
	if err != nil {
		return err
	}
	for _, file := range files {
		// The path unit starts the worker while a marker exists. Every marker is
		// consumed, even an invalid one, or it would block all later decisions.
		id, action, _ := strings.Cut(file.Name(), ".")
		if !file.IsDir() || action != "approve" && action != "reject" {
			fmt.Fprintln(s.out, "ignored an invalid decision marker")
			id = ""
		}
		for key, r := range j.Pending {
			if id == "" || r.ID != id {
				continue
			}
			delete(j.Pending, key)
			switch {
			case !time.Now().Before(r.Expires) || r.Base != j.Approved || key == "" && r.Revision != tip:
				if key != "" {
					rec := j.Records[key]
					rec.result("approval expired", nil)
					j.Records[key] = rec
				}
				s.say(r.Stack, "decision for "+short(r.Revision)+" ignored, the request expired or a newer one replaced it")
			case action == "reject":
				s.say(r.Stack, "rejected "+short(r.Revision))
				if key == "" {
					j.Rejected = r.Revision
				} else {
					rec := j.Records[key]
					rec.result("rejected", nil)
					rec.Rejected = r.Revision
					j.Records[key] = rec
					if stacks, err := s.verify(ctx, j.Approved); err == nil {
						s.report(ctx, stacks[key].Repo, key, r.Revision, "failure")
					}
				}
			case key == "":
				if _, err := s.verify(ctx, tip); err != nil {
					s.say(r.Stack, "approval of "+short(r.Revision)+" not applied: "+visible(err.Error()))
					break
				}
				s.supersedeReleases(ctx, *j)
				j.Approved = tip
				j.Rejected = ""
				// A manual or held stack can skip the next release entirely.
				for name, rec := range j.Records {
					if rec.Outcome == "awaiting approval" {
						rec.result("approval superseded", nil)
						j.Records[name] = rec
					}
				}
				clear(j.Pending)
				j.Owed.All, j.Owed.Allowed = true, nil
			default:
				if j.Owed.Allowed == nil {
					j.Owed.Allowed = map[string]string{}
				}
				j.Owed.Allowed[key] = r.Revision
			}
			break
		}
		if err := s.write(*j); err != nil {
			return err
		}
		if err := s.publish(*j); err != nil {
			return err
		}
		if err := s.removeMarker(s.reviews.Decisions, file); err != nil {
			return err
		}
		if err := atomicfile.SyncDir(s.reviews.Decisions); err != nil {
			return err
		}
	}
	return s.publish(*j)
}
