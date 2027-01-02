package approval

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

//go:embed index.html app.js style.css
var assets embed.FS

type operator struct {
	ID          []byte
	Credentials []webauthn.Credential
}

func (o operator) WebAuthnID() []byte                         { return o.ID }
func (o operator) WebAuthnName() string                       { return "operator" }
func (o operator) WebAuthnDisplayName() string                { return "Herald operator" }
func (o operator) WebAuthnCredentials() []webauthn.Credential { return o.Credentials }

type challenge struct {
	action     string
	request    Request
	session    webauthn.SessionData
	expires    time.Time
	enrollment string
}

// loginTicket is a login that waits for the passkey. Anyone can start one, so
// the browser keeps it and a flood of logins takes no memory here.
type loginTicket struct {
	Session webauthn.SessionData
	Expires time.Time
}

type portal struct {
	paths   Paths
	origin  string
	auth    *webauthn.WebAuthn
	key     []byte     // signs login tickets, and a restart ends them all
	mu      sync.Mutex // guards user, pending and used, and serializes decisions
	user    operator
	pending map[string]challenge // by ticket, never an anonymous login
	used    map[string]time.Time // expiry of each finished login, by its challenge
}

func Handler(paths Paths, origin string) (http.Handler, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || origin != "https://"+u.Host {
		return nil, errors.New("set HERALD_ORIGIN to an HTTPS origin without a path")
	}
	wa, err := webauthn.New(&webauthn.Config{RPDisplayName: "Herald", RPID: u.Hostname(), RPOrigins: []string{origin}, AuthenticatorSelection: protocol.AuthenticatorSelection{UserVerification: protocol.VerificationRequired}})
	if err != nil {
		return nil, err
	}
	p := &portal{paths: paths, origin: origin, auth: wa, key: make([]byte, 32), pending: map[string]challenge{}, used: map[string]time.Time{}}
	rand.Read(p.key)
	data, err := os.ReadFile(filepath.Join(paths.State, "operator.json"))
	if errors.Is(err, os.ErrNotExist) {
		p.user.ID = []byte(rand.Text())
	} else if err != nil {
		return nil, err
	} else if err := json.Unmarshal(data, &p.user); err != nil {
		return nil, err
	}
	return p, nil
}

type input struct {
	Action, Code, Ticket, ID string
	Response                 json.RawMessage
}

func (p *portal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
	if "https://"+r.Host != p.origin {
		http.Error(w, "invalid host", http.StatusForbidden)
		return
	}
	if r.Method == "GET" {
		file := strings.TrimPrefix(r.URL.Path, "/")
		switch file {
		case "app.js":
			w.Header().Set("Content-Type", "text/javascript")
		case "style.css":
			w.Header().Set("Content-Type", "text/css")
		case "":
			file = "index.html"
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
		default:
			http.NotFound(w, r)
			return
		}
		data, _ := assets.ReadFile(file)
		w.Write(data)
		return
	}
	if r.Method != "POST" || r.Header.Get("Origin") != p.origin || r.Header.Get("Content-Type") != "application/json" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var in input
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in) != nil {
		http.Error(w, "bad request", 400)
		return
	}
	result, err := p.handle(r, in)
	if err != nil {
		// The browser learns nothing about the cause. A full disk or a
		// permission error must still show up in the journal.
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EROFS) {
			slog.Error("approval state is not accessible", "error", err)
		}
		http.Error(w, "request expired or denied", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

var errDenied = errors.New("denied")

func (p *portal) handle(r *http.Request, in input) (any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, c := range p.pending {
		if time.Now().After(c.expires) {
			delete(p.pending, key)
		}
	}
	for login, expires := range p.used {
		if time.Now().After(expires) {
			delete(p.used, login)
		}
	}
	switch r.URL.Path {
	case "/begin":
		return p.begin(in)
	case "/finish":
		c, ok := p.pending[in.Ticket]
		delete(p.pending, in.Ticket)
		if !ok {
			c, ok = p.open(in.Ticket)
		}
		if !ok || c.action == "review" {
			return nil, errDenied
		}
		r.Body = io.NopCloser(bytes.NewReader(in.Response))
		return p.finish(r, c)
	}
	return nil, errDenied
}

func (p *portal) mac(data []byte) []byte {
	m := hmac.New(sha256.New, p.key)
	m.Write(data)
	return m.Sum(nil)
}

// seal signs a login for the browser to keep. Nothing in it is encrypted.
func (p *portal) seal(t loginTicket) (string, error) {
	// Strangers can read a ticket. It must not tell more than the passkey
	// options beside it, so drop the operator ID and the server's time zone.
	t.Session.UserID = nil
	t.Expires = t.Expires.UTC()
	data, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(append(p.mac(data), data...)), nil
}

// open returns the login of a ticket that this process signed, that is still
// current and that nobody finished yet. A ticket only ever stands for a login.
func (p *portal) open(ticket string) (challenge, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(ticket)
	if err != nil || len(raw) < sha256.Size {
		return challenge{}, false
	}
	sum, data := raw[:sha256.Size], raw[sha256.Size:]
	if !hmac.Equal(sum, p.mac(data)) {
		return challenge{}, false
	}
	var t loginTicket
	if json.Unmarshal(data, &t) != nil || time.Now().After(t.Expires) {
		return challenge{}, false
	}
	if _, done := p.used[t.Session.Challenge]; done {
		return challenge{}, false
	}
	t.Session.UserID = p.user.ID
	return challenge{action: "login", session: t.Session, expires: t.Expires}, true
}

func (p *portal) begin(in input) (any, error) {
	c := challenge{action: in.Action, expires: time.Now().Add(2 * time.Minute)}
	var options any
	var session *webauthn.SessionData
	var err error
	switch in.Action {
	case "enroll":
		if len(p.user.Credentials) > 0 || !p.paths.validCode(in.Code) {
			return nil, errDenied
		}
		// Bind the challenge to this enrollment attempt without retaining the code.
		c.enrollment = enrollmentDigest(in.Code)
		options, session, err = p.auth.BeginRegistration(p.user)
		if err != nil {
			return nil, err
		}
	case "approve", "reject", "login":
		if in.Action != "login" {
			ticket, ok := p.pending[in.Ticket]
			if !ok || ticket.action != "review" {
				return nil, errDenied
			}
			items, err := p.paths.List()
			if err != nil {
				return nil, err
			}
			for _, item := range items {
				if item.ID == in.ID {
					c.request = item
					break
				}
			}
			if c.request.ID == "" {
				return nil, errDenied
			}
			delete(p.pending, in.Ticket)
		}
		options, session, err = p.auth.BeginLogin(p.user, webauthn.WithUserVerification(protocol.VerificationRequired))
		if err != nil {
			return nil, err
		}
	default:
		return nil, errDenied
	}
	c.session = *session
	if c.action == "login" {
		ticket, err := p.seal(loginTicket{Session: c.session, Expires: c.expires})
		if err != nil {
			return nil, err
		}
		return map[string]any{"ticket": ticket, "options": options}, nil
	}
	key := rand.Text()
	p.pending[key] = c
	return map[string]any{"ticket": key, "options": options}, nil
}

func (p *portal) finish(r *http.Request, c challenge) (any, error) {
	var credential *webauthn.Credential
	var err error
	if c.action == "enroll" {
		path := filepath.Join(p.paths.State, "enroll")
		info, err := os.Stat(path)
		if err != nil || time.Since(info.ModTime()) >= 10*time.Minute || len(p.user.Credentials) > 0 {
			return nil, errDenied
		}
		digest, err := os.ReadFile(path)
		if err != nil || string(digest) != c.enrollment {
			return nil, errDenied
		}
		credential, err = p.auth.FinishRegistration(p.user, c.session, r)
		if err != nil {
			return nil, err
		}
	} else {
		credential, err = p.auth.FinishLogin(p.user, c.session, r)
		if err != nil {
			return nil, err
		}
	}
	if credential.Authenticator.CloneWarning || !credential.Flags.UserVerified {
		return nil, errDenied
	}
	if c.action == "login" {
		// Base64 can spell one ticket in several ways, but its challenge is
		// unique. Only a valid passkey gets here, so strangers cannot fill this.
		p.used[c.session.Challenge] = c.expires
	}
	user := operator{ID: p.user.ID, Credentials: []webauthn.Credential{*credential}}
	data, err := json.Marshal(user)
	if err != nil {
		return nil, err
	}
	if err := writeState(p.paths.State, "operator.json", data); err != nil {
		return nil, err
	}
	p.user = user
	switch c.action {
	case "enroll":
		return true, os.Remove(filepath.Join(p.paths.State, "enroll"))
	case "login":
		items, err := p.paths.List()
		if err != nil {
			return nil, err
		}
		key := rand.Text()
		p.pending[key] = challenge{action: "review", expires: time.Now().Add(5 * time.Minute)}
		return map[string]any{"ticket": key, "items": items}, nil
	default:
		return true, p.paths.Decide(c.request, c.action)
	}
}
