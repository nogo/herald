package server

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// A marker names a signed source, never a command, ref to check out or path.
// Multiple deliveries for one branch collapse into one refresh.
func eventKey(repo, branch string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.ToLower(repo)+"\n"+branch)))
}

// systemd supplies one accepted Unix connection on standard input.
func (s server) webhook() error {
	conn, err := net.FileConn(os.Stdin)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(8 * time.Second)); err != nil {
		return err
	}
	dir := os.Getenv("CREDENTIALS_DIRECTORY")
	if dir == "" {
		return errors.New("missing systemd credential directory")
	}
	key, err := os.ReadFile(filepath.Join(dir, "webhook"))
	if err != nil {
		return err
	}
	key = []byte(strings.TrimSuffix(string(key), "\n"))
	if len(key) < 32 {
		return errors.New("webhook secret needs at least 32 bytes")
	}
	return s.respond(conn, key)
}

func (s server) respond(conn io.ReadWriter, key []byte) error {
	// Bound the request line, headers, chunk framing and body together.
	req, err := http.ReadRequest(bufio.NewReader(io.LimitReader(conn, 2<<20)))
	code := http.StatusBadRequest
	if err == nil {
		code = s.accept(req, key)
	}
	_, err = fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nConnection: close\r\nContent-Length: 0\r\n\r\n", code, http.StatusText(code))
	return err
}

func (s server) accept(req *http.Request, key []byte) int {
	if req.Method != "POST" || req.URL.Path != "/webhook" {
		return http.StatusNotFound
	}
	sig, ok := strings.CutPrefix(req.Header.Get("X-Hub-Signature-256"), "sha256=")
	expected, err := hex.DecodeString(sig)
	if !ok || err != nil || len(expected) != sha256.Size {
		return http.StatusForbidden
	}
	body, err := io.ReadAll(io.LimitReader(req.Body, (1<<20)+1))
	if err != nil || len(body) > 1<<20 {
		return http.StatusRequestEntityTooLarge
	}
	mac := hmac.New(sha256.New, key)
	mac.Write(body)
	if !hmac.Equal(mac.Sum(nil), expected) {
		return http.StatusForbidden
	}
	if req.Header.Get("X-GitHub-Event") != "push" {
		return http.StatusNoContent
	}
	var payload struct {
		Ref        string
		Deleted    bool
		Repository struct {
			Name string `json:"full_name"`
		}
	}
	if json.Unmarshal(body, &payload) != nil {
		return http.StatusBadRequest
	}
	branch, ok := strings.CutPrefix(payload.Ref, "refs/heads/")
	if tag, isTag := strings.CutPrefix(payload.Ref, "refs/tags/"); isTag && versionTag.MatchString(tag) && !payload.Deleted && sourcePattern.MatchString(payload.Repository.Name) {
		return s.enqueue(eventKey(payload.Repository.Name, "refs/tags/*"))
	}
	if payload.Deleted || !ok {
		return http.StatusNoContent
	}
	repo := payload.Repository.Name
	if !sourcePattern.MatchString(repo) || !branchPattern.MatchString(branch) {
		return http.StatusBadRequest
	}
	return s.enqueue(eventKey(repo, branch))
}

const maxEvents = 256

// Serialize producers so a burst cannot overfill the inbox. Removing a
// marker before fetching lets another push schedule the next refresh.
func (s server) enqueue(key string) int {
	f, err := os.Open(s.inbox)
	if err != nil {
		return http.StatusServiceUnavailable
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return http.StatusServiceUnavailable
	}
	path := filepath.Join(s.inbox, key)
	if _, err := os.Stat(path); err == nil {
		return http.StatusAccepted
	}
	names, err := f.Readdirnames(maxEvents)
	if err != nil && !errors.Is(err, io.EOF) || len(names) >= maxEvents {
		return http.StatusServiceUnavailable
	}
	if err := os.Mkdir(path, 0700); err != nil {
		return http.StatusServiceUnavailable
	}
	return http.StatusAccepted
}

// takeEvents moves the markers into the journal. They go before any fetch, so
// that a push in the meantime leaves a new one.
func (s server) takeEvents(j *journal) error {
	f, err := os.Open(s.inbox)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	names, err := f.Readdirnames(maxEvents)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(names) == 0 {
		return nil
	}
	if j.Owed.Events == nil {
		j.Owed.Events = map[string]bool{}
	}
	for _, name := range names {
		if _, err := hex.DecodeString(name); err != nil || len(name) != 64 {
			return errors.New("unexpected inbox entry")
		}
		j.Owed.Events[name] = true
	}
	if err := s.write(*j); err != nil {
		return err
	}
	for _, name := range names {
		if err := os.Remove(filepath.Join(s.inbox, name)); err != nil {
			return err
		}
	}
	return nil
}
