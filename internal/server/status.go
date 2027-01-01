package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Optional GitHub feedback names only the fetched commit and the outcome.
// A status outage cannot undo a successful deployment.
func (s server) report(ctx context.Context, repo, name, sha, state string) {
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	if dir == "" {
		return
	}
	token, err := os.ReadFile(filepath.Join(dir, "github"))
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		fmt.Fprintln(s.out, "cannot read GitHub status credential")
		return
	}
	if err := s.post(ctx, strings.TrimSpace(string(token)), repo, name, sha, state); err != nil {
		s.say(name, "could not post the GitHub status "+state)
	}
}

func (s server) post(ctx context.Context, token, repo, name, sha, state string) error {
	body, err := json.Marshal(map[string]string{"state": state, "context": "herald/" + s.id + "/" + name})
	if err != nil {
		return err
	}
	url := s.github + "/repos/" + repo + "/statuses/" + sha
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		return fmt.Errorf("GitHub status HTTP %d", res.StatusCode)
	}
	return nil
}

func (j journal) releaseRequest(name string) string {
	if req, open := j.Pending[name]; open {
		return req.Revision
	}
	if j.Records[name].Outcome == "awaiting approval" {
		return j.Owed.Allowed[name]
	}
	return ""
}

// Infrastructure can change the repository or remove a stack. Resolve
// displaced requests against the old approved tree while it is still known.
func (s server) supersedeReleases(ctx context.Context, j journal) {
	if os.Getenv("CREDENTIALS_DIRECTORY") == "" || j.Approved == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	stacks, err := s.verify(ctx, j.Approved)
	if err != nil {
		return
	}
	for name, spec := range stacks {
		if sha := j.releaseRequest(name); sha != "" && spec.Repo != "" {
			s.report(ctx, spec.Repo, name, sha, "failure")
		}
	}
}
