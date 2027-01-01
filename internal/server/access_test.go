package server

// Access changes (revocation, deletion, new QR code, sign-out, "Lock
// admin") take effect at once, whatever requests are under way.

import (
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pycloux/cbshare/internal/config"
	"github.com/pycloux/cbshare/internal/store"
)

// unlockedAdmin signs in as the admin and unlocks admin rights.
func (h *harness) unlockedAdmin() *client {
	h.t.Helper()
	admin := h.login(adminName)
	admin.expect(admin.do("POST", "/api/admin/login", map[string]string{"password": "admin-pass"}), 200)
	return admin
}

// waitForAccessChange waits until a request is waiting to lock accessMu,
// which the caller holds shared.
func (h *harness) waitForAccessChange() {
	h.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if !h.srv.accessMu.TryRLock() {
			return
		}
		h.srv.accessMu.RUnlock()
	}
	h.t.Fatal("no request is waiting to change access")
}

// A sign-in that is being checked while the account changes must not leave
// a session open, whichever of the two comes first.
func TestSignInDuringAccessChange(t *testing.T) {
	changes := map[string]struct {
		method, path string
		status       string // of the account afterwards; "" if it is deleted
	}{
		"revoke": {"POST", "/api/admin/users/%d/revoke", store.StatusRevoked},
		"delete": {"DELETE", "/api/admin/users/%d", ""},
		"new QR": {"POST", "/api/admin/users/%d/qr", store.StatusPending},
		"rotate": {"POST", "/api/admin/rotate/confirm", store.StatusActive},
	}
	for name, ch := range changes {
		for _, signInFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/signInFirst=%v", name, signInFirst), func(t *testing.T) {
				h, _ := newAdminHarness(t)
				admin := h.unlockedAdmin()
				user, path := adminName, ch.path
				if name == "rotate" {
					admin.expect(admin.do("POST", "/api/admin/rotate", nil), 200)
				} else {
					user = "bob"
					h.addUser(user)
				}
				u, err := h.st.UserByName(t.Context(), user)
				if err != nil {
					t.Fatal(err)
				}
				if user != adminName {
					path = fmt.Sprintf(path, u.ID)
				}
				code := h.code(h.secret(user))

				run := func(r *http.Request) (wait func() *httptest.ResponseRecorder) {
					w, done := httptest.NewRecorder(), make(chan struct{})
					go func() {
						defer close(done)
						h.srv.Handler().ServeHTTP(w, r)
					}()
					return func() *httptest.ResponseRecorder { <-done; return w }
				}
				signIn := func() func() *httptest.ResponseRecorder {
					return run(h.client().request("POST", "/api/login", strings.NewReader(fmt.Sprintf(`{"username":%q,"code":%q}`, user, code))))
				}
				change := func() func() *httptest.ResponseRecorder { return run(admin.request(ch.method, path, nil)) }

				// Hold both at the point where they take effect: the code
				// has been checked against the account as it was.
				first, second := signIn, change
				if !signInFirst {
					first, second = change, signIn
				}
				h.srv.accessMu.RLock()
				waitFirst := first()
				h.waitForAccessChange()
				waitSecond := second()
				time.Sleep(50 * time.Millisecond) // the second gets there too
				h.srv.accessMu.RUnlock()
				w1, w2 := waitFirst(), waitSecond()
				changed := w2
				if !signInFirst {
					changed = w1
				}
				if changed.Code != 200 {
					t.Fatalf("change: HTTP %d: %s", changed.Code, changed.Body)
				}

				if n := h.srv.sessions.CountUser(u.ID); n != 0 {
					t.Fatalf("%d session(s) survived the change", n)
				}
				after, err := h.st.UserByID(t.Context(), u.ID)
				if ch.status == "" {
					if err != store.ErrNoUser {
						t.Fatalf("deleted user: %+v, %v", after, err)
					}
				} else if err != nil || after.Status != ch.status {
					t.Fatalf("account %+v, %v; want status %s", after, err, ch.status)
				}
				if name == "new QR" && after.EnrolExpiresAt == nil {
					t.Fatal("the new QR code lost its time limit")
				}
			})
		}
	}
}

// Requests opened before access ended write nothing once their body comes.
func TestHeldRequestsAfterAccessEnds(t *testing.T) {
	const upload = "--b\r\nContent-Disposition: form-data; name=\"file\"; filename=\"f.txt\"\r\n\r\nlate\r\n--b--\r\n"
	h, _ := newAdminHarness(t)
	admin := h.unlockedAdmin()
	h.addUser("bob")
	bob, _ := h.st.UserByName(t.Context(), "bob")

	// Each way of ending a session, with the browser it happens to.
	ends := map[string]func(c *client){
		"revoked": func(c *client) {
			admin.expect(admin.do("POST", fmt.Sprintf("/api/admin/users/%d/revoke", bob.ID), nil), 200)
		},
		"signed out": func(c *client) { c.expect(c.do("POST", "/api/logout", nil), 200) },
	}
	for name, end := range ends {
		exp := h.now().Add(time.Hour)
		if err := h.st.SetUserSecret(t.Context(), bob.ID, h.secret("bob"), &exp); err != nil {
			t.Fatal(err)
		}
		c := h.login("bob")
		m := c.expect(c.do("POST", "/api/messages", map[string]string{"text": "original"}), 201)
		requests := []struct{ method, path, contentType, body string }{
			{"POST", "/api/messages", "application/json", `{"text":"late"}`},
			{"PUT", fmt.Sprintf("/api/messages/%.0f", m.body["id"]), "application/json", `{"text":"late"}`},
			{"POST", "/api/files", "multipart/form-data; boundary=b", upload},
		}
		var finish []func(string) *httptest.ResponseRecorder
		for _, r := range requests {
			finish = append(finish, h.heldRequest(c, r.method, r.path, r.contentType))
		}
		end(c)
		before := h.messages()
		for i, r := range requests {
			if w := finish[i](r.body); w.Code != 401 || !strings.Contains(w.Body.String(), "unauthenticated") {
				t.Errorf("%s: %s %s: HTTP %d: %s", name, r.method, r.path, w.Code, w.Body)
			}
		}
		bodies := func(ms []store.Message) (b []string) {
			for _, m := range ms {
				b = append(b, m.Body)
			}
			return b
		}
		if a, b := bodies(before), bodies(h.messages()); !slices.Equal(a, b) {
			t.Errorf("%s: the chat changed from %q to %q", name, a, b)
		}
	}
}

// The same for what the admin does: signed out, or admin locked again.
func TestHeldAdminRequests(t *testing.T) {
	h, _ := newAdminHarness(t)
	alice := h.login("alice")
	m := alice.expect(alice.do("POST", "/api/messages", map[string]string{"text": "original"}), 201)
	edit := fmt.Sprintf("/api/messages/%.0f", m.body["id"])

	for _, tc := range []struct {
		end      string
		code     int
		editCode int
	}{
		{"/api/admin/logout", 403, 403}, // "Lock admin": still signed in
		{"/api/logout", 401, 401},
	} {
		admin := h.unlockedAdmin()
		create := h.heldRequest(admin, "POST", "/api/admin/users", "application/json")
		moderate := h.heldRequest(admin, "PUT", edit, "application/json")
		unlock := h.heldRequest(admin, "POST", "/api/admin/login", "application/json")
		admin.expect(admin.do("POST", tc.end, nil), 200)

		if w := create(`{"name":"backdoor"}`); w.Code != tc.code {
			t.Errorf("%s: create user: HTTP %d: %s", tc.end, w.Code, w.Body)
		}
		if w := moderate(`{"text":"late"}`); w.Code != tc.editCode {
			t.Errorf("%s: edit: HTTP %d: %s", tc.end, w.Code, w.Body)
		}
		// Unlocking again is fine while signed in, not afterwards.
		want := 200
		if tc.code == 401 {
			want = 401
		}
		checked := false
		verify := h.srv.verifyPassword
		h.srv.verifyPassword = func(password, hash string) bool { checked = true; return verify(password, hash) }
		if w := unlock(`{"password":"admin-pass"}`); w.Code != want || checked != (want == 200) {
			t.Errorf("%s: unlock: HTTP %d, password checked: %v: %s", tc.end, w.Code, checked, w.Body)
		}
		h.srv.verifyPassword = verify
	}
	if _, err := h.st.UserByName(t.Context(), "backdoor"); err != store.ErrNoUser {
		t.Fatalf("the user was created: %v", err)
	}
	if got, _ := h.st.Message(t.Context(), int64(m.body["id"].(float64))); got.Body != "original" {
		t.Fatalf("the message was edited: %q", got.Body)
	}
}

// A code used before a restart is refused after it.
func TestUsedCodeRefusedAfterRestart(t *testing.T) {
	h := newHarness(t, nil)
	h.setup()
	secret := h.addUser("alice")
	code := h.code(secret)
	c := h.client()
	c.expect(h.tryLogin(c, "alice", code), 200)

	srv, err := New(h.srv.cfg, h.st, log.New(io.Discard, "", 0), "test")
	if err != nil {
		t.Fatal(err)
	}
	srv.now = h.now
	try := func(code string) int {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, h.client().request("POST", "/api/login", strings.NewReader(`{"username":"alice","code":"`+code+`"}`)))
		return w.Code
	}
	if got := try(code); got != 401 {
		t.Fatalf("used code: HTTP %d, want 401", got)
	}
	if got := try(h.code(secret)); got != 200 {
		t.Fatalf("next code: HTTP %d, want 200", got)
	}
}

// Of many sign-ins with the same code at once, one succeeds.
func TestSameCodeInParallel(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.MaxFailedAttempts, c.MaxServerFailures = 100, 100 })
	h.setup()
	secret := h.addUser("alice")
	counts := burst(t, h.client(), 20, "POST", "/api/login", map[string]string{"username": "alice", "code": h.code(secret)})
	if counts[200] != 1 || counts[401] != 19 {
		t.Fatalf("responses %v, want one 200 and nineteen 401", counts)
	}
}
