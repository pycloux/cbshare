// Package auth implements cbshare's authentication building blocks:
//
//	limiter.go   lockout of an IP, and server-wide limit, after repeated failures
//	sessions.go  in-memory browser sessions with an inactivity timeout
//	totp.go      TOTP secrets: QR codes, code validation, replay guard
//
// The package has no HTTP code; package server decides when to use these.
// Everything here is safe for concurrent use.
package auth

import (
	"sync"
	"time"
)

// ServerRefill is how long it takes to allow one more failed attempt once
// the server-wide limit is reached. It bounds sustained guessing, whatever
// the number of addresses: 1,440 guesses a day, for codes of which 3 in a
// million are valid at any time.
const ServerRefill = time.Minute

// Limiter limits failed attempts, for each IP address and for the server as
// a whole.
//
// Per address: max failures lock the address for duration. Each failure is
// recorded against a target, the credential that was tried (an account, the
// setup PIN, the admin password). A success clears the failures of its own
// target only: otherwise someone with an account could guess another one's
// codes for ever, by signing in to their own before each lockout. Failures
// older than duration are forgotten, so a typo now and then never adds up
// to a lockout. The counter restarts after a lockout.
//
// For the whole server: after serverMax failures, from any addresses, no
// credential is checked until ServerRefill has passed; each ServerRefill
// then allows one more failure. Without it, an attacker with many addresses
// would get max guesses from each.
//
// Attempts are reserved before the credential is checked (Begin), and
// settled afterwards (Attempt.Fail, Attempt.Succeed or Attempt.Cancel).
// A reserved attempt counts against both limits while it runs, so parallel
// requests cannot get more guesses evaluated than allowed: checking a
// credential can take a while (the admin password uses Argon2id), and if
// failures were only counted at the end, many requests could all pass the
// check first.
type Limiter struct {
	max       int
	duration  time.Duration
	serverMax int
	now       func() time.Time // replaceable clock, for tests

	mu            sync.Mutex
	entries       map[string]*limiterEntry
	serverFails   int       // failures not yet refilled, from all addresses
	serverPending int       // attempts in progress, from all addresses
	serverSince   time.Time // start of the current refill period
}

type limiterEntry struct {
	fails   map[string]int // settled failures, by target
	pending int            // attempts reserved by Begin and not yet settled
	until   time.Time      // locked out until
	latest  time.Time      // last failure
}

// total is the number of failures of the address, whatever their target.
func (e *limiterEntry) total() int {
	n := 0
	for _, f := range e.fails {
		n += f
	}
	return n
}

// NewLimiter returns a limiter allowing max failures before locking an IP
// out for duration, and serverMax failures from all addresses together
// before only one more is allowed every ServerRefill.
func NewLimiter(max int, duration time.Duration, serverMax int) *Limiter {
	return &Limiter{max: max, duration: duration, serverMax: serverMax, now: time.Now, entries: map[string]*limiterEntry{}}
}

// BusyRetry is how long a client is asked to wait when all its attempts
// are already being checked.
const BusyRetry = time.Second

// Reason says why Begin refused an attempt.
type Reason int

const (
	Allowed       Reason = iota // not refused
	Locked                      // the address is locked out
	Busy                        // all allowed attempts are already being checked
	ServerLimited               // too many failures on the whole server
)

// Attempt is one credential check reserved with Begin. Exactly one of
// Fail, Succeed or Cancel settles it; later calls do nothing, so Cancel
// can be deferred as a safety net.
type Attempt struct {
	l      *Limiter
	ip     string
	target string
	done   bool
}

// Begin reserves an attempt by ip on target. It returns no attempt when ip
// is locked out, when the server-wide limit is reached, or when the
// attempts already in progress plus the recorded failures reach a limit;
// why then gives the reason and retryAfter how long to wait.
func (l *Limiter) Begin(ip, target string) (a *Attempt, retryAfter time.Duration, why Reason) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	e := l.entries[ip]
	if e != nil {
		if rem := e.until.Sub(now); rem > 0 {
			return nil, rem, Locked
		}
		if e.pending == 0 && now.Sub(e.latest) > l.duration {
			clear(e.fails) // old failures are forgotten
		}
		if e.total()+e.pending >= l.max {
			return nil, BusyRetry, Busy
		}
	}
	l.refill(now)
	if l.serverFails >= l.serverMax {
		return nil, l.serverSince.Add(ServerRefill).Sub(now), ServerLimited
	}
	if l.serverFails+l.serverPending >= l.serverMax {
		return nil, BusyRetry, Busy
	}
	if e == nil {
		e = &limiterEntry{fails: map[string]int{}}
		l.entries[ip] = e
	}
	e.pending++
	l.serverPending++
	return &Attempt{l: l, ip: ip, target: target}, 0, Allowed
}

// refill takes one failure off the server-wide count for each ServerRefill
// elapsed; l.mu must be held.
func (l *Limiter) refill(now time.Time) {
	if n := int(now.Sub(l.serverSince) / ServerRefill); n > 0 {
		l.serverFails = max(0, l.serverFails-n)
		l.serverSince = l.serverSince.Add(time.Duration(n) * ServerRefill)
	}
	if l.serverFails == 0 {
		l.serverSince = now // the first failure starts a full period
	}
}

// settle ends the attempt and returns its entry; l.mu must be held.
func (a *Attempt) settle() *limiterEntry {
	if a == nil || a.done {
		return nil
	}
	a.done = true
	a.l.serverPending--
	e := a.l.entries[a.ip]
	if e != nil && e.pending > 0 {
		e.pending--
	}
	return e
}

// Failure is the outcome of a failed attempt.
type Failure struct {
	Locked        bool // the address is now locked out
	Remaining     int  // failures left before the address is locked out
	ServerLimited bool // this failure reached the server-wide limit
}

// Fail records the attempt as a failure.
func (a *Attempt) Fail() Failure {
	if a == nil {
		return Failure{}
	}
	l := a.l
	l.mu.Lock()
	defer l.mu.Unlock()
	e := a.settle()
	if e == nil {
		return Failure{}
	}
	now := l.now()
	l.refill(now)
	l.serverFails++
	f := Failure{ServerLimited: l.serverFails >= l.serverMax}
	e.fails[a.target]++
	e.latest = now
	if n := e.total(); n >= l.max {
		clear(e.fails)
		e.until = now.Add(l.duration)
		f.Locked = true
	} else {
		f.Remaining = l.max - n
	}
	return f
}

// Succeed records the attempt as a success, which clears the failures of
// its address on the same target, and only those. It does not lift a
// lockout that started meanwhile, and the server-wide count is unchanged.
func (a *Attempt) Succeed() {
	if a == nil {
		return
	}
	a.l.mu.Lock()
	defer a.l.mu.Unlock()
	if e := a.settle(); e != nil {
		delete(e.fails, a.target)
	}
}

// Cancel releases the attempt without counting it, for requests that
// ended before the credential was checked (bad request, client gone,
// server busy). It does nothing if the attempt was already settled.
func (a *Attempt) Cancel() {
	if a == nil {
		return
	}
	a.l.mu.Lock()
	defer a.l.mu.Unlock()
	a.settle()
}

// Prune forgets entries that are neither locked, recent nor in progress.
func (l *Limiter) Prune() {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for ip, e := range l.entries {
		if e.pending == 0 && !now.Before(e.until) && (len(e.fails) == 0 || now.Sub(e.latest) > l.duration) {
			delete(l.entries, ip)
		}
	}
}
