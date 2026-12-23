// File overview: Tests for the backoff gate behind sign-in and password reset.

package web

import (
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBackoffGateAllowsBurstThenBacksOff(t *testing.T) {
	base := time.UnixMilli(0)
	g := newBackoffGate(3, time.Second, time.Minute, time.Hour)

	// The whole burst passes without any wait, and so does the attempt that
	// spends it and arms the first window.
	for i := 0; i < 4; i++ {
		if ok, _ := g.reserve("k", base); !ok {
			t.Fatalf("attempt %d was blocked", i)
		}
	}
	ok, wait := g.reserve("k", base)
	if ok {
		t.Fatal("the attempt past the burst was not blocked")
	}
	if wait != time.Second {
		t.Fatalf("first backoff = %v, want 1s", wait)
	}

	// Waiting it out lets exactly one attempt through, which doubles the window.
	after := base.Add(time.Second)
	if ok, _ := g.reserve("k", after); !ok {
		t.Fatal("attempt after the backoff window was still blocked")
	}
	if _, wait := g.reserve("k", after); wait != 2*time.Second {
		t.Fatalf("second backoff = %v, want 2s", wait)
	}
}

func TestBackoffGateBlockedAttemptIsNotCharged(t *testing.T) {
	base := time.UnixMilli(0)
	g := newBackoffGate(0, time.Second, time.Hour, time.Hour)
	g.reserve("k", base)
	for i := 0; i < 20; i++ {
		if ok, wait := g.reserve("k", base); ok || wait != time.Second {
			t.Fatalf("blocked attempt changed the window: ok=%v wait=%v", ok, wait)
		}
	}
}

// Attempts sent together must not all be let through on the answer the first
// one got: each is charged before its password is looked at.
func TestBackoffGateHoldsAgainstConcurrentAttempts(t *testing.T) {
	g := newBackoffGate(3, time.Minute, time.Hour, time.Hour)
	now := time.Now()
	var passed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := g.reserve("k", now); ok {
				passed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := passed.Load(); got != 4 {
		t.Fatalf("%d concurrent attempts passed, want 4", got)
	}
}

func TestBackoffGateSuccessClearsKey(t *testing.T) {
	base := time.UnixMilli(0)
	g := newBackoffGate(0, time.Second, time.Minute, time.Hour)
	g.reserve("k", base)
	if ok, _ := g.reserve("k", base); ok {
		t.Fatal("key should be blocked before success")
	}
	g.recordSuccess("k")
	if ok, wait := g.reserve("k", base); !ok || wait != 0 {
		t.Fatalf("success did not clear the key: ok=%v wait=%v", ok, wait)
	}
}

func TestBackoffGateRefundTakesOneChargeBack(t *testing.T) {
	base := time.UnixMilli(0)
	g := newBackoffGate(1, time.Second, time.Minute, time.Hour)
	for i := 0; i < 50; i++ {
		if ok, _ := g.reserve("k", base); !ok {
			t.Fatalf("attempt %d blocked although every one before it was refunded", i)
		}
		g.refund("k", base)
	}
	g.refund("never seen", base)
	if len(g.state) != 0 {
		t.Fatalf("refunded keys are still held: %d", len(g.state))
	}
}

func TestBackoffGateCapsAtMax(t *testing.T) {
	now := time.UnixMilli(0)
	g := newBackoffGate(0, time.Second, 4*time.Second, time.Hour)
	for i := 0; i < 20; i++ {
		g.reserve("k", now)
		now = now.Add(4 * time.Second)
	}
	g.reserve("k", now)
	if _, wait := g.reserve("k", now); wait != 4*time.Second {
		t.Fatalf("backoff = %v, want the 4s cap", wait)
	}
}

func TestBackoffGateBoundsMapUnderKeyFlood(t *testing.T) {
	base := time.UnixMilli(0)
	g := newBackoffGate(0, time.Second, time.Minute, time.Hour)
	// A flood of distinct, fresh keys within the decay window: none are old
	// enough for the decay sweep, so only the hard cap keeps the map bounded.
	for i := 0; i < backoffGateHardCap*3; i++ {
		g.reserve(strconv.Itoa(i), base)
	}
	if size := len(g.state); size > backoffGateHardCap+1 {
		t.Fatalf("gate map grew to %d, want at most the hard cap %d", size, backoffGateHardCap)
	}
}

func TestBackoffGateKeysAreIndependent(t *testing.T) {
	base := time.UnixMilli(0)
	g := newBackoffGate(0, time.Second, time.Minute, time.Hour)
	g.reserve("a", base)
	if ok, _ := g.reserve("b", base); !ok {
		t.Fatal("failures on one key must not block a different key")
	}
}

func TestBackoffGateRefundLiftsTheWaitItStarted(t *testing.T) {
	now := time.UnixMilli(0)
	g := newBackoffGate(1, time.Second, time.Minute, time.Hour)
	for i := 0; i < 4; i++ {
		g.reserve("k", now)
		now = now.Add(time.Minute)
	}
	if ok, _ := g.reserve("k", now); !ok {
		t.Fatal("the wait has passed")
	}
	g.refund("k", now)
	if ok, wait := g.reserve("k", now); !ok {
		t.Fatalf("an attempt nobody judged left a wait of %v", wait)
	}
	if ok, _ := g.reserve("k", now); ok {
		t.Fatal("the failures before it were forgotten")
	}
}

func TestBackoffGateSuccessForgivesOneAccountOnly(t *testing.T) {
	now := time.UnixMilli(0)
	g := newBackoffGate(3, time.Second, time.Minute, time.Hour)
	fail := func(account string) bool {
		ok, _ := g.reserve("ip", now)
		if ok {
			g.recordFailure("ip", account)
		}
		return ok
	}
	fail("me")
	fail("me")
	g.reserve("ip", now)
	g.recordSuccessFor("ip", "me", now)
	if len(g.state) != 0 {
		t.Fatalf("the caller's own typos were kept: %+v", g.state["ip"])
	}
	guesses := 0
	for i := 0; i < 20; i++ {
		if fail("victim") {
			guesses++
		}
		if ok, _ := g.reserve("ip", now); ok {
			g.recordSuccessFor("ip", "me", now)
		}
	}
	if guesses > 4 {
		t.Fatalf("%d guesses went through at once between sign-ins of the caller's own", guesses)
	}
}

func TestBackoffGateStartsOverAfterDecay(t *testing.T) {
	now := time.UnixMilli(0)
	g := newBackoffGate(1, time.Second, time.Minute, time.Hour)
	for i := 0; i < 5; i++ {
		g.reserve("k", now)
		now = now.Add(time.Minute)
	}
	now = now.Add(time.Hour)
	g.reserve("k", now)
	if failures := g.state["k"].failures; failures != 1 {
		t.Fatalf("failures after an idle hour = %d", failures)
	}
}

// A password can wait seconds for its turn. When such an attempt is taken back,
// the wait a later one started in the meantime is not its to lift.
func TestBackoffGateTakesBackOnlyItsOwnWait(t *testing.T) {
	start := time.UnixMilli(0)
	for name, takeBack := range map[string]func(*backoffGate, time.Time){
		"refund":  func(g *backoffGate, at time.Time) { g.refund("ip", at) },
		"success": func(g *backoffGate, at time.Time) { g.recordSuccessFor("ip", "me", at) },
	} {
		g := newBackoffGate(0, time.Second, time.Minute, time.Hour)
		slow, guess := start, start.Add(time.Second)
		g.reserve("ip", slow)
		if ok, _ := g.reserve("ip", guess); !ok {
			t.Fatal("the first wait has passed")
		}
		takeBack(g, slow)
		if ok, _ := g.reserve("ip", guess); ok {
			t.Errorf("%s of an earlier attempt lifted the wait of a later one", name)
		}
	}
}
