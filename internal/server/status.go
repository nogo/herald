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
		fmt.Fprintln(s.out, name, "could not post GitHub status", state)
	}
}

func (s server) post(ctx context.Context, token, repo, name, sha, state string) error {
	body, err := json.Marshal(map[string]string{"state": state, "context": "herald/" + s.id + "/" + name})
	if err != nil {
		return err
	}
	url := "https://api.github.com/repos/" + repo + "/statuses/" + sha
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
