package auth

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

// fail runs one failed attempt by ip on target, as a handler does.
func fail(t *testing.T, l *Limiter, ip, target string) Failure {
	t.Helper()
	a, _, why := l.Begin(ip, target)
	if why != Allowed {
		t.Fatalf("Begin(%q, %q) refused: %v", ip, target, why)
	}
	return a.Fail()
}

// succeed runs one successful attempt by ip on target.
func succeed(t *testing.T, l *Limiter, ip, target string) {
	t.Helper()
	a, _, why := l.Begin(ip, target)
	if why != Allowed {
		t.Fatalf("Begin(%q, %q) refused: %v", ip, target, why)
	}
	a.Succeed()
}

// check returns what a new attempt by ip would get, without making one.
func check(l *Limiter, ip string) (Reason, time.Duration) {
	a, wait, why := l.Begin(ip, "x")
	a.Cancel()
	return why, wait
}

// many is a server-wide limit that tests of the lockout never reach.
const many = 1000

func TestLimiterLocksAfterMaxFailures(t *testing.T) {
	c := &clock{t: time.Unix(1_000_000, 0)}
	l := NewLimiter(5, 5*time.Minute, many)
	l.now = c.now

	for i := 1; i <= 4; i++ {
		if f := fail(t, l, "10.0.0.1", "x"); f.Locked || f.Remaining != 5-i {
			t.Fatalf("attempt %d: %+v", i, f)
		}
	}
	if f := fail(t, l, "10.0.0.1", "x"); !f.Locked {
		t.Fatal("5th failure must lock the IP")
	}
	if why, wait := check(l, "10.0.0.1"); why != Locked || wait != 5*time.Minute {
		t.Fatalf("Begin = %v, %v; want a lockout of 5 minutes", why, wait)
	}
	if why, _ := check(l, "10.0.0.2"); why != Allowed {
		t.Fatal("other IPs must not be affected")
	}
	c.advance(5*time.Minute + time.Second)
	if f := fail(t, l, "10.0.0.1", "x"); f.Remaining != 4 {
		t.Fatalf("the lockout must expire and the counter restart: %+v", f)
	}
}

// A success forgives the mistakes made on the same account...
func TestLimiterSuccessClearsItsTarget(t *testing.T) {
	l := NewLimiter(3, time.Minute, many)
	fail(t, l, "a", "alice")
	fail(t, l, "a", "alice")
	succeed(t, l, "a", "alice")
	if f := fail(t, l, "a", "alice"); f.Remaining != 2 {
		t.Fatalf("remaining=%d, want 2", f.Remaining)
	}
}

// ...but not the guesses made on another one: signing in to one's own
// account between guesses must not put off the lockout.
func TestLimiterSuccessKeepsOtherFailures(t *testing.T) {
	l := NewLimiter(5, time.Minute, many)
	for i := 0; i < 4; i++ {
		fail(t, l, "a", "admin")
		succeed(t, l, "a", "mallory")
	}
	if f := fail(t, l, "a", "admin"); !f.Locked {
		t.Fatalf("the 5th guess must lock the address: %+v", f)
	}
}

// Failures on different targets add up to one lockout.
func TestLimiterAddsUpTargets(t *testing.T) {
	l := NewLimiter(3, time.Minute, many)
	fail(t, l, "a", "alice")
	fail(t, l, "a", "bob")
	if f := fail(t, l, "a", "carol"); !f.Locked {
		t.Fatalf("3 failures on 3 accounts must lock the address: %+v", f)
	}
}

func TestLimiterReservesParallelAttempts(t *testing.T) {
	l := NewLimiter(5, 5*time.Minute, many)

	// Ten requests arrive at once: only five may be checked.
	var running []*Attempt
	for i := 0; i < 10; i++ {
		a, retry, why := l.Begin("10.0.0.1", "x")
		if why == Allowed {
			running = append(running, a)
		} else if why != Busy || retry != BusyRetry {
			t.Fatalf("Begin = %v, %v; want busy, retry after %s", why, retry, BusyRetry)
		}
	}
	if len(running) != 5 {
		t.Fatalf("%d attempts allowed in parallel, want 5", len(running))
	}
	if why, _ := check(l, "10.0.0.2"); why != Allowed {
		t.Fatal("other IPs must not be affected")
	}

	// They all fail: the last one locks the address, nothing else runs.
	locked := false
	for _, a := range running {
		locked = a.Fail().Locked
	}
	if !locked {
		t.Fatal("five failures must lock the address")
	}
	if why, _ := check(l, "10.0.0.1"); why != Locked {
		t.Fatal("no attempt may start while locked")
	}
}

func TestLimiterCancelDoesNotCount(t *testing.T) {
	l := NewLimiter(2, time.Minute, 2)
	for i := 0; i < 10; i++ {
		a, _, why := l.Begin("a", "x")
		if why != Allowed {
			t.Fatalf("cancelled attempts must free their place (round %d)", i)
		}
		a.Cancel()
		a.Cancel() // twice is harmless
	}
	a, _, _ := l.Begin("a", "x")
	a.Fail()
	a.Cancel() // after settling: no effect
	if f := fail(t, l, "a", "x"); !f.Locked {
		t.Fatalf("2 failures must lock, Cancel must not undo one: %+v", f)
	}
}

func TestLimiterRunningAttemptHoldsItsPlace(t *testing.T) {
	l := NewLimiter(3, time.Minute, many)
	slow, _, _ := l.Begin("a", "x") // e.g. a correct password still being checked
	fail(t, l, "a", "x")
	fail(t, l, "a", "x")
	// 2 failures + 1 running = the limit: nothing else may start.
	if why, retry := check(l, "a"); why != Busy || retry != BusyRetry {
		t.Fatalf("Begin = %v, %v; want a busy refusal", why, retry)
	}
	slow.Succeed() // clears the failures
	if f := fail(t, l, "a", "x"); f.Remaining != 2 {
		t.Fatalf("remaining=%d, want 2 after the success", f.Remaining)
	}
}

func TestLimiterPruneKeepsRunningAttempts(t *testing.T) {
	c := &clock{t: time.Unix(1_000_000, 0)}
	l := NewLimiter(2, time.Minute, many)
	l.now = c.now
	a, _, _ := l.Begin("a", "x")
	c.advance(time.Hour)
	l.Prune()
	if a.Fail().Locked {
		t.Fatal("one failure must not lock")
	}
	if f := fail(t, l, "a", "x"); !f.Locked {
		t.Fatal("the running attempt must have been kept by Prune")
	}
	c.advance(time.Hour)
	l.Prune()
	l.mu.Lock()
	n := len(l.entries)
	l.mu.Unlock()
	if n != 0 {
		t.Fatalf("Prune kept %d entries", n)
	}
}

// However many addresses an attacker has, only serverMax guesses are
// checked at once, then one per ServerRefill.
func TestLimiterServerWideLimit(t *testing.T) {
	c := &clock{t: time.Unix(1_000_000, 0)}
	l := NewLimiter(5, 5*time.Minute, 10)
	l.now = c.now

	// guess makes each of 250 addresses try until it is refused.
	guess := func() (checked, reached int) {
		for ip := 0; ip < 250; ip++ {
			for {
				a, _, why := l.Begin(fmt.Sprint("10.0.0.", ip), "admin")
				if why != Allowed {
					break
				}
				checked++
				if a.Fail().ServerLimited {
					reached++
				}
			}
		}
		return checked, reached
	}
	if checked, reached := guess(); checked != 10 || reached != 1 {
		t.Fatalf("%d guesses checked (limit reported %d times), want 10 and 1", checked, reached)
	}
	if why, wait := check(l, "192.168.1.1"); why != ServerLimited || wait != ServerRefill {
		t.Fatalf("Begin = %v, %v; want the server-wide limit for %s", why, wait, ServerRefill)
	}
	c.advance(ServerRefill - time.Second)
	if why, wait := check(l, "192.168.1.1"); why != ServerLimited || wait != time.Second {
		t.Fatalf("Begin = %v, %v; want the server-wide limit for 1s", why, wait)
	}
	total := 0
	c.advance(time.Second)
	for i := 0; i < 60; i++ {
		n, _ := guess()
		total += n
		c.advance(ServerRefill)
	}
	if total != 60 {
		t.Fatalf("%d guesses checked in an hour, want 60", total)
	}
	// Left alone, the server allows serverMax failures again, not more.
	c.advance(24 * time.Hour)
	if checked, _ := guess(); checked != 10 {
		t.Fatalf("%d guesses checked after a quiet day, want 10", checked)
	}
}

// Successes cost nothing, and do not give failures back either.
func TestLimiterServerWideLimitIgnoresSuccesses(t *testing.T) {
	l := NewLimiter(2, time.Minute, 3)
	fail(t, l, "a", "alice")
	fail(t, l, "b", "bob")
	for i := 0; i < 20; i++ {
		succeed(t, l, "c", "carol")
		succeed(t, l, "a", "alice")
	}
	if f := fail(t, l, "c", "carol"); !f.ServerLimited {
		t.Fatalf("the 3rd failure must reach the limit: %+v", f)
	}
}

// Attempts in progress count: parallel guesses from many addresses cannot
// get past the server-wide limit.
func TestLimiterServerWideLimitParallel(t *testing.T) {
	l := NewLimiter(5, time.Minute, 10)
	var running []*Attempt
	for ip := 0; ip < 50; ip++ {
		if a, _, why := l.Begin(fmt.Sprint(ip), "x"); why == Allowed {
			running = append(running, a)
		} else if why != Busy {
			t.Fatalf("refused with %v, want busy", why)
		}
	}
	if len(running) != 10 {
		t.Fatalf("%d attempts run in parallel, want 10", len(running))
	}
	for _, a := range running {
		a.Cancel()
	}
	if why, _ := check(l, "new"); why != Allowed {
		t.Fatal("cancelled attempts must free their place")
	}
	// Refused addresses must not fill the memory.
	if n := len(l.entries); n > 11 {
		t.Fatalf("%d addresses remembered", n)
	}
}

func TestSessionsLifecycle(t *testing.T) {
	c := &clock{t: time.Unix(1_000_000, 0)}
	s := NewSessions(30 * time.Minute)
	s.now = c.now

	ss, err := s.Create("10.0.0.1", User{ID: 7, Name: "alice"})
	if err != nil {
		t.Fatal(err)
	}
	if ss.Token == "" || ss.CSRF == "" || ss.Token == ss.CSRF {
		t.Fatal("tokens must be random and distinct")
	}
	if ss.UserID != 7 || ss.Username != "alice" || ss.IsAdminUser || ss.Admin {
		t.Fatalf("session user = %+v", ss)
	}

	c.advance(20 * time.Minute)
	got, ok := s.Get(ss.Token, false) // background request: no touch
	if !ok || got.Username != "alice" {
		t.Fatal("session should still be valid")
	}
	c.advance(11 * time.Minute)
	if _, ok := s.Get(ss.Token, true); ok {
		t.Fatal("background requests must not keep a session alive")
	}
	select {
	case <-ss.Done:
	default:
		t.Fatal("Done must be closed on expiry")
	}

	a, _ := s.Create("x", User{ID: 1, Name: "a"})
	b, _ := s.Create("y", User{ID: 2, Name: "b"})
	c.advance(20 * time.Minute)
	s.Get(a.Token, true) // user activity
	c.advance(20 * time.Minute)
	if n := s.Expire(); n != 1 {
		t.Fatalf("Expire ended %d sessions, want 1", n)
	}
	if _, ok := s.Get(b.Token, false); ok {
		t.Fatal("inactive session should be gone")
	}
	if n := s.EndAll(); n != 1 || s.Count() != 0 {
		t.Fatalf("EndAll ended %d", n)
	}
	<-a.Done
}

func TestTOTP(t *testing.T) {
	e, err := NewEnrollment("192.168.1.10")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(e.QR, "data:image/png;base64,") || !strings.HasPrefix(e.URI, "otpauth://totp/cbshare:") {
		t.Fatalf("unexpected enrollment %+v", e.URI)
	}
	now := time.Now()
	code, err := Code(e.Secret, now)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidateCode(code, e.Secret, now) || !ValidateCode(code[:3]+" "+code[3:], e.Secret, now) {
		t.Fatal("current code rejected")
	}
	if !ValidateCode(code, e.Secret, now.Add(30*time.Second)) {
		t.Fatal("code from the previous window should be accepted")
	}
	if ValidateCode(code, e.Secret, now.Add(5*time.Minute)) {
		t.Fatal("old code accepted")
	}
	if ValidateCode("12345", e.Secret, now) || ValidateCode(code, "", now) {
		t.Fatal("malformed input accepted")
	}
}

func TestEndUser(t *testing.T) {
	s := NewSessions(30 * time.Minute)
	a1, _ := s.Create("x", User{ID: 1, Name: "a"})
	a2, _ := s.Create("y", User{ID: 1, Name: "a"})
	b, _ := s.Create("z", User{ID: 2, Name: "b", IsAdmin: true})
	if !b.IsAdminUser {
		t.Fatal("IsAdminUser not set")
	}
	if n := s.CountUser(1); n != 2 {
		t.Fatalf("CountUser = %d", n)
	}
	if n := s.EndUser(1); n != 2 {
		t.Fatalf("EndUser ended %d, want 2", n)
	}
	<-a1.Done
	<-a2.Done
	if _, ok := s.Get(b.Token, false); !ok {
		t.Fatal("another user's session was ended")
	}
	if n := s.EndUser(1); n != 0 {
		t.Fatalf("second EndUser ended %d", n)
	}
}

func TestValidateCodeStepAndReplay(t *testing.T) {
	e, err := NewEnrollment("alice@192.168.1.10:8443")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.URI, "alice@192.168.1.10") {
		t.Fatalf("label missing from %s", e.URI)
	}
	now := time.Unix(1_800_000_015, 0) // inside step 60_000_000
	code, _ := Code(e.Secret, now)
	step, ok := ValidateCodeStep(code, e.Secret, now)
	if !ok || step != 60_000_000 {
		t.Fatalf("step = %d, %v", step, ok)
	}
	// The same code 30 s later still validates, for the same step.
	if step2, ok := ValidateCodeStep(code, e.Secret, now.Add(30*time.Second)); !ok || step2 != step {
		t.Fatalf("previous-window step = %d, %v", step2, ok)
	}

	g := NewReplayGuard()
	if !g.Use(1, step) {
		t.Fatal("first use refused")
	}
	if g.Use(1, step) {
		t.Fatal("replayed code accepted")
	}
	if g.Use(1, step-1) {
		t.Fatal("older code accepted after a newer one")
	}
	if !g.Use(2, step) {
		t.Fatal("another user's code refused")
	}
	if !g.Use(1, step+1) {
		t.Fatal("next step refused")
	}
	g.Forget(1)
	if !g.Use(1, step) {
		t.Fatal("Forget did not reset the user")
	}
}
