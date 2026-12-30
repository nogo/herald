package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nogo/herald/internal/approval"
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
	return save(s.reviews.Inbox, data, 0640)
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
	fmt.Fprintf(s.out, "%s pending %s\n", r.Stack, s.reviewLink(r))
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
	diff, err := read(s.git(ctx, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames", "--full-index", base, tip, "--", "server.json", "stacks"), maxDiff)
	if err != nil {
		return "", fmt.Errorf("cannot display complete infrastructure diff, split the push: %w", err)
	}
	if diff = visible(diff); len(diff) > maxDiff {
		return "", errors.New("cannot display complete infrastructure diff with its hidden characters, split the push")
	}
	return diff, nil
}

func (s server) decisions(ctx context.Context, j *journal, tip string) (bool, map[string]string, error) {
	dir, err := os.Open(s.reviews.Decisions)
	if err != nil {
		return false, nil, err
	}
	defer dir.Close()
	files, err := dir.Readdirnames(514)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, nil, err
	}
	allowed := map[string]string{}
	approved := false
	for _, file := range files {
		// The path unit starts the worker while a marker exists. Every marker is
		// consumed, even an invalid one, or it would block all later decisions.
		id, action, _ := strings.Cut(file, ".")
		if action != "approve" && action != "reject" {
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
				fmt.Fprintln(s.out, r.Stack, "superseded")
			case action == "reject":
				fmt.Fprintln(s.out, r.Stack, "rejected")
				if key == "" {
					j.Rejected = r.Revision
				} else {
					rec := j.Records[key]
					rec.Outcome = "rejected"
					rec.Rejected = r.Revision
					j.Records[key] = rec
					if cfg, err := s.verify(ctx, j.Approved); err == nil {
						s.report(ctx, cfg.Stacks[key].Repo, key, r.Revision, "failure")
					}
				}
			case key == "":
				if _, err := s.verify(ctx, tip); err != nil {
					fmt.Fprintln(s.out, r.Stack, "approval not applied:", err)
					break
				}
				j.Approved = tip
				j.Rejected = ""
				clear(j.Pending)
				clear(allowed)
				approved = true
			default:
				allowed[key] = r.Revision
			}
			break
		}
		if err := s.write(*j); err != nil {
			return false, nil, err
		}
		if err := s.publish(*j); err != nil {
			return false, nil, err
		}
		if err := os.Remove(filepath.Join(s.reviews.Decisions, file)); err != nil {
			return false, nil, err
		}
	}
	return approved, allowed, s.publish(*j)
}
