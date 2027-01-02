package approval

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
)

const testOrigin = "https://review.example.com"

type exchange struct {
	Ticket  string
	Options struct{ PublicKey struct{ Challenge string } }
	Items   []Request
}

// A software authenticator exercises the library's real verification path.
// Only the public credential leaves memory.
func sign(t *testing.T, key *ecdsa.PrivateKey, c exchange, create, verified bool) input {
	t.Helper()
	encode := base64.RawURLEncoding.EncodeToString
	kind := "webauthn.get"
	if create {
		kind = "webauthn.create"
	}
	client, _ := json.Marshal(map[string]string{"type": kind, "challenge": c.Options.PublicKey.Challenge, "origin": testOrigin})
	rp := sha256.Sum256([]byte("review.example.com"))
	auth := append(rp[:], 1, 0, 0, 0, 0)
	if verified {
		auth[32] |= 4
	}
	id := []byte("test-credential")
	res := map[string]string{"clientDataJSON": encode(client)}
	if create {
		auth[32] |= 64
		auth = append(auth, make([]byte, 16)...)
		auth = append(auth, 0, byte(len(id)))
		auth = append(auth, id...)
		pub, err := webauthncbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: key.X.FillBytes(make([]byte, 32)), -3: key.Y.FillBytes(make([]byte, 32))})
		if err != nil {
			t.Fatal(err)
		}
		att, err := webauthncbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": append(auth, pub...)})
		if err != nil {
			t.Fatal(err)
		}
		res["attestationObject"] = encode(att)
	} else {
		digest := sha256.Sum256(client)
		message := sha256.Sum256(append(auth, digest[:]...))
		sig, err := ecdsa.SignASN1(rand.Reader, key, message[:])
		if err != nil {
			t.Fatal(err)
		}
		res["authenticatorData"] = encode(auth)
		res["signature"] = encode(sig)
	}
	data, _ := json.Marshal(map[string]any{"type": "public-key", "id": encode(id), "rawId": encode(id), "response": res})
	return input{Ticket: c.Ticket, Response: data}
}

// poster calls the portal as its own page does.
func poster(t *testing.T, h http.Handler) func(path string, in input, want int) exchange {
	return func(path string, in input, want int) exchange {
		t.Helper()
		data, _ := json.Marshal(in)
		r := httptest.NewRequest("POST", testOrigin+path, bytes.NewReader(data))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", testOrigin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: got HTTP %d want %d", path, in.Action, w.Code, want)
		}
		var result exchange
		if w.Code == 200 && w.Body.String() != "true\n" {
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}
}

func TestFreshPasskeyForEachDecision(t *testing.T) {
	paths := Paths{State: t.TempDir(), Inbox: filepath.Join(t.TempDir(), "pending.json"), Decisions: t.TempDir()}
	item := New("Infrastructure", "lab", "revision", "", "private diff")
	data, _ := json.Marshal([]Request{item})
	if err := os.WriteFile(paths.Inbox, data, 0600); err != nil {
		t.Fatal(err)
	}
	h, err := Handler(paths, testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	var code bytes.Buffer
	if err := paths.Enrollment(&code); err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(code.String())
	post := poster(t, h)
	page := httptest.NewRecorder()
	h.ServeHTTP(page, httptest.NewRequest("GET", testOrigin+"/", nil))
	if page.Code != 200 || strings.Contains(page.Body.String(), item.Detail) {
		t.Fatal("public page leaked review")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	post("/begin", input{Action: "enroll", Code: "wrong"}, 403)
	register := post("/begin", input{Action: "enroll", Code: fields[len(fields)-1]}, 200)
	post("/finish", sign(t, key, register, true, true), 200)
	if paths.Enrollment(&code) == nil {
		t.Fatal("operator could be replaced")
	}
	h, err = Handler(paths, testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	post = poster(t, h)
	login := post("/begin", input{Action: "login"}, 200)
	post("/finish", sign(t, key, login, false, false), 403)
	login = post("/begin", input{Action: "login"}, 200)
	proof := sign(t, key, login, false, true)
	inbox := post("/finish", proof, 200)
	if len(inbox.Items) != 1 || inbox.Items[0].Detail != item.Detail {
		t.Fatal("missing review")
	}
	post("/finish", proof, 403)
	action := input{Action: "approve", ID: item.ID, Ticket: inbox.Ticket}
	check := post("/begin", action, 200)
	post("/begin", action, 403)
	decision := sign(t, key, check, false, true)
	post("/finish", decision, 200)
	post("/finish", decision, 403)
	if paths.Decide(item, "reject") == nil {
		t.Fatal("second decision accepted while first was queued")
	}
	if _, err := os.Stat(filepath.Join(paths.Decisions, item.ID+".approve")); err != nil {
		t.Fatal(err)
	}
}

// Anyone can start a login. A flood must not lock the operator out, neither a
// login that waits for the passkey nor a review that is already open.
func TestLoginFloodKeepsOperatorWorking(t *testing.T) {
	paths := Paths{State: t.TempDir(), Inbox: filepath.Join(t.TempDir(), "pending.json"), Decisions: t.TempDir()}
	h, err := Handler(paths, testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	post := poster(t, h)
	var code bytes.Buffer
	if err := paths.Enrollment(&code); err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(code.String())
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	register := post("/begin", input{Action: "enroll", Code: fields[len(fields)-1]}, 200)
	post("/finish", sign(t, key, register, true, true), 200)

	mine := post("/begin", input{Action: "login"}, 200)
	for range 5000 {
		post("/begin", input{Action: "login"}, 200)
	}
	proof := sign(t, key, mine, false, true)
	post("/finish", proof, 200)
	post("/finish", proof, 403) // one login, one use
}

// The browser keeps the ticket of a login, so the portal must recognize its own.
func TestLoginTicket_RefusesForgedAndExpired(t *testing.T) {
	h, err := Handler(Paths{State: t.TempDir()}, testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	p := h.(*portal)
	ticket := func(expires time.Duration) string {
		t.Helper()
		text, err := p.seal(loginTicket{Expires: time.Now().Add(expires)})
		if err != nil {
			t.Fatal(err)
		}
		return text
	}
	good := ticket(time.Minute)
	if c, ok := p.open(good); !ok || c.action != "login" {
		t.Fatalf("refused its own ticket: %+v", c)
	}
	other, err := Handler(Paths{State: t.TempDir()}, testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := other.(*portal).open(good); ok {
		t.Error("accepted a ticket of another process")
	}
	changed := []byte(good)
	changed[len(changed)-3] ^= 1
	for name, text := range map[string]string{"expired": ticket(-time.Second), "changed": string(changed), "cut": good[:20], "empty": "", "no base64": "!" + good} {
		if _, ok := p.open(text); ok {
			t.Errorf("accepted a ticket that is %s", name)
		}
	}
}
