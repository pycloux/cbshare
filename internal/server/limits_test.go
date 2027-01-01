package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/pycloux/cbshare/internal/config"
)

// loginFrom sends a sign-in from another network address. httptest clients
// all connect from 127.0.0.1, so the request goes straight to the handler.
func (h *harness) loginFrom(ip, username, code string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/api/login",
		strings.NewReader(`{"username":"`+username+`","code":"`+code+`"}`))
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = ip + ":50000"
	w := httptest.NewRecorder()
	h.srv.Handler().ServeHTTP(w, r)
	return w
}

// Guessing from many addresses reaches the server-wide limit: then even the
// right code is refused, without being looked at, and people who are signed
// in are not affected.
func TestServerWideLimit(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.MaxFailedAttempts, c.MaxServerFailures = 2, 3 })
	secret := h.setup()
	alice := h.login("alice")

	for _, ip := range []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"} {
		if w := h.loginFrom(ip, "admin", "000000"); w.Code != 401 {
			t.Fatalf("%s: HTTP %d, want 401: %s", ip, w.Code, w.Body)
		}
	}
	code := h.code(secret)
	w := h.loginFrom("10.0.0.4", "admin", code)
	if w.Code != 429 || !strings.Contains(w.Body.String(), `"code":"server_limited"`) ||
		!strings.Contains(w.Body.String(), "Too many failed attempts on this server. Try again in ") {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body)
	}

	list := messageList(alice.expect(alice.do("GET", "/api/messages", nil), 200))
	alerts, paused := 0, 0
	for _, m := range list {
		if body := m["body"].(string); strings.HasPrefix(body, "Failed sign-in attempt") {
			alerts++
			if strings.HasSuffix(body, "Too many failed attempts on this server: all sign-ins are paused for up to 1 minute.") {
				paused++
			}
		}
	}
	if alerts != 3 || paused != 1 {
		t.Fatalf("%d alerts, %d announcing the limit; want 3 and 1 (refused requests post nothing): %v", alerts, paused, list)
	}
	alice.expect(alice.do("POST", "/api/messages", map[string]string{"text": "still here"}), 201)
}

// Signing in to one's own account does not buy more guesses at another.
func TestOwnSignInDoesNotResetGuesses(t *testing.T) {
	h := newHarness(t, nil)
	h.setup()
	h.addUser("mallory")
	c := h.client()
	for i := 0; i < 4; i++ {
		c.expect(h.tryLogin(c, "admin", "000000"), 401)
	}
	c.expect(h.tryLogin(c, "Mallory", h.code(h.secret("mallory"))), 200)
	r := c.expect(h.tryLogin(c, "admin", "000000"), 429)
	if r.body["code"] != "locked" {
		t.Fatalf("got %v, want a lockout", r.body)
	}
}

// Mistyping one's own code, whatever the case of the name, is forgiven.
func TestOwnSignInClearsOwnMistakes(t *testing.T) {
	h := newHarness(t, nil)
	h.setup()
	secret := h.addUser("alice")
	c := h.client()
	for i := 0; i < 4; i++ {
		c.expect(h.tryLogin(c, "ALICE", "000000"), 401)
	}
	c.expect(h.tryLogin(c, "alice", h.code(secret)), 200)
	if r := c.expect(h.tryLogin(c, "alice", "000000"), 401); r.body["remaining"] != float64(4) {
		t.Fatalf("remaining = %v, want 4", r.body["remaining"])
	}
}

// heldRequest starts a request from browser c whose body is only sent when
// finish is called. It returns once the handler is waiting for that body.
func (h *harness) heldRequest(c *client, method, path, contentType string) (finish func(body string) *httptest.ResponseRecorder) {
	h.t.Helper()
	pr, pw := io.Pipe()
	waiting := make(chan struct{})
	r := c.request(method, path, &notifyReader{r: pr, reading: waiting})
	r.Header.Set("Content-Type", contentType)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.srv.Handler().ServeHTTP(w, r)
	}()
	<-waiting
	return func(body string) *httptest.ResponseRecorder {
		io.WriteString(pw, body)
		pw.Close()
		<-done
		return w
	}
}

// request builds a request from browser c, to pass directly to the handler.
func (c *client) request(method, path string, body io.Reader) *http.Request {
	c.h.t.Helper()
	r := httptest.NewRequest(method, path, body)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-CSRF-Token", c.csrf)
	r.RemoteAddr = "10.0.0.9:50000"
	serverURL, err := url.Parse(c.h.ts.URL)
	if err != nil {
		c.h.t.Fatal(err)
	}
	for _, ck := range c.http.Jar.Cookies(serverURL) {
		r.AddCookie(ck)
	}
	return r
}

// notifyReader closes reading at the first Read.
type notifyReader struct {
	r       io.Reader
	reading chan struct{}
	started bool
}

func (n *notifyReader) Read(p []byte) (int, error) {
	if !n.started {
		n.started = true
		close(n.reading)
	}
	return n.r.Read(p)
}

// Requests whose body never arrives hold no attempt: a few of them must not
// keep everyone else from signing in.
func TestUnfinishedRequestsHoldNoAttempt(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.MaxFailedAttempts, c.MaxServerFailures = 2, 2 })
	secret := h.setup()
	for i := 0; i < 5; i++ {
		finish := h.heldRequest(h.client(), "POST", "/api/login", "application/json")
		defer finish("not JSON")
	}
	c := h.client()
	c.expect(h.tryLogin(c, "admin", h.code(secret)), 200)
}

// A PIN request held open until setup ends finds no PIN to match.
func TestSetupPINAfterSetup(t *testing.T) {
	h := newHarness(t, nil)
	finish := h.heldRequest(h.client(), "POST", "/api/setup/pin", "application/json")
	h.setup()
	if w := finish(`{"pin":""}`); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "Setup is already complete.") {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body)
	}
}

// A client that disconnects while its password is being checked still gets
// its failure announced.
func TestAlertSurvivesDisconnect(t *testing.T) {
	h, _ := newAdminHarness(t)
	admin := h.login("admin")
	ctx, disconnect := context.WithCancel(t.Context())
	answered := make(chan struct{})
	h.srv.verifyPassword = func(password, hash string) bool {
		disconnect()
		return false
	}
	r := admin.request("POST", "/api/admin/login", strings.NewReader(`{"password":"guess"}`)).WithContext(ctx)
	go func() {
		defer close(answered)
		h.srv.Handler().ServeHTTP(httptest.NewRecorder(), r)
	}()
	select {
	case <-answered:
	case <-time.After(10 * time.Second):
		t.Fatal("no answer")
	}
	msgs := h.messages()
	if len(msgs) == 0 || !strings.Contains(msgs[len(msgs)-1].Body, "wrong admin password") {
		t.Fatalf("no alert was posted: %+v", msgs)
	}
}
