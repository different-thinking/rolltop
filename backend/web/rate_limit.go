// File overview: A small in-process rate-limit gate for unauthenticated
// endpoints (login, password-reset request). It follows the same shape as the
// SMTP connection-test reservation in api_smtp_log.go -- a map keyed by caller
// with an expiring deadline and a bounded sweep -- but adds exponential backoff
// so repeated failures cost progressively more without ever locking an address
// out permanently.

package web

import (
	"sync"
	"time"
)

// backoffGate throttles repeated attempts for a key (typically client IP plus
// the submitted email). A configurable burst passes freely; past it, each
// further failure pushes the next allowed time out by an exponentially growing
// delay, capped at max. A success clears what it answers for. Entries idle past
// decay start over, and are swept so the map cannot grow without bound.
type backoffGate struct {
	burst int
	base  time.Duration
	max   time.Duration
	decay time.Duration

	mu    sync.Mutex
	state map[string]*backoffState
}

type backoffState struct {
	failures     int
	blockedUntil time.Time
	// blockedBy is when the attempt that started this wait was charged.
	blockedBy time.Time
	lastSeen  time.Time
	// wrong counts the failures by the account they were made against, where
	// the caller said (recordFailure).
	wrong map[string]int
}

// maxGateAccountBytes bounds the account name a caller can make the gate hold.
const maxGateAccountBytes = 320

const (
	// backoffGateSweep triggers the decay-based cleanup once the map holds more
	// entries than a plausible number of distinct callers in flight.
	backoffGateSweep = 1024
	// backoffGateHardCap is the absolute ceiling on the map. An attacker can vary
	// the keyed part freely (the reset gate keys on the submitted email), so a
	// flood of distinct keys would otherwise grow the map for the whole decay
	// window before any entry is old enough to sweep. Past this ceiling, entries
	// are evicted regardless of decay so the map cannot grow without bound.
	backoffGateHardCap = 8192
)

func newBackoffGate(burst int, base, max, decay time.Duration) *backoffGate {
	return &backoffGate{
		burst: burst,
		base:  base,
		max:   max,
		decay: decay,
		state: map[string]*backoffState{},
	}
}

// reserve charges one attempt against key and reports whether it may proceed;
// when it may not, it returns the time to wait and charges nothing.
//
// Asking and charging are one step on purpose. Checking a password takes a
// noticeable fraction of a second, and a gate that is asked before it and
// charged after it lets everything sent in that fraction through on the same
// answer. The handler takes the charge back when the attempt was good
// (recordSuccess) or was never judged (refund).
func (g *backoffGate) reserve(key string, now time.Time) (bool, time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sweepLocked(now)
	st := g.state[key]
	if st == nil || now.Sub(st.lastSeen) >= g.decay && !now.Before(st.blockedUntil) {
		st = &backoffState{}
		g.state[key] = st
	}
	st.lastSeen = now
	if now.Before(st.blockedUntil) {
		return false, st.blockedUntil.Sub(now)
	}
	st.failures++
	if st.failures > g.burst {
		st.blockedUntil = now.Add(g.backoffFor(st.failures - g.burst))
		st.blockedBy = now
	}
	return true, 0
}

// refund takes back a charge for an attempt that ended without a verdict, such
// as one the database could not answer, together with the wait it started: the
// caller was just told to try again.
func (g *backoffGate) refund(key string, at time.Time) {
	g.takeBack(key, "", at)
}

// recordFailure notes which account a failed attempt was made against, so that
// recordSuccessFor can tell a caller's own typos from guesses at somebody else.
func (g *backoffGate) recordFailure(key, account string) {
	if account == "" || len(account) > maxGateAccountBytes {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.state[key]
	if st == nil {
		return
	}
	if st.wrong == nil {
		st.wrong = map[string]int{}
	}
	st.wrong[account]++
}

// recordSuccessFor forgives a key the failures made against one account, for a
// gate whose key covers more than one. Forgetting the key instead would let
// anybody with an account of their own guess at the others for free, by signing
// in to it in between.
func (g *backoffGate) recordSuccessFor(key, account string, at time.Time) {
	g.takeBack(key, account, at)
}

// takeBack undoes the attempt charged at the given time. The wait goes only if
// that attempt started it: checking a password can take seconds, and by then a
// later attempt may have started one of its own.
func (g *backoffGate) takeBack(key, account string, at time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.state[key]
	if st == nil {
		return
	}
	st.failures -= 1 + st.wrong[account]
	delete(st.wrong, account)
	if st.blockedBy.Equal(at) {
		st.blockedUntil = time.Time{}
	}
	if st.failures <= 0 {
		delete(g.state, key)
	}
}

// recordSuccess forgets a key, so a user who eventually authenticates is not
// held back by earlier typos. It is for a gate whose key is one account.
func (g *backoffGate) recordSuccess(key string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.state, key)
}

// backoffFor returns base*2^(n-1) capped at max, without overflowing the shift.
func (g *backoffGate) backoffFor(n int) time.Duration {
	d := g.base
	// Cap before the loop so a base already at or past max returns immediately;
	// this also covers n <= 1, where the loop never runs. Inside the loop, the
	// same check stops the doubling, so past this point d is always below max.
	if d >= g.max {
		return g.max
	}
	for i := 1; i < n; i++ {
		d *= 2
		if d >= g.max {
			return g.max
		}
	}
	return d
}

func (g *backoffGate) sweepLocked(now time.Time) {
	if len(g.state) <= backoffGateSweep {
		return
	}
	for key, st := range g.state {
		if now.Sub(st.lastSeen) >= g.decay && !now.Before(st.blockedUntil) {
			delete(g.state, key)
		}
	}
	if len(g.state) <= backoffGateHardCap {
		return
	}
	// Still over the ceiling after dropping decayed entries: an active flood of
	// fresh, distinct keys. Evict until back under the cap. Map iteration order
	// is randomized, so this is not adversarially targetable, and under a flood
	// the evicted entries are overwhelmingly the attacker's own (which never
	// exceeded the burst anyway). It can cut a genuine block short, but only
	// under an attack the operator is already under, and bounded memory wins.
	toEvict := len(g.state) - backoffGateHardCap
	for key := range g.state {
		if toEvict <= 0 {
			break
		}
		delete(g.state, key)
		toEvict--
	}
}
