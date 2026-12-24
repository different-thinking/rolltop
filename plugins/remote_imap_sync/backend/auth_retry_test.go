// File overview: A refused login is retried on its own, slow schedule.

package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"rolltop/backend/imapclient"
	"rolltop/backend/store"
)

var errRefusedLogin = errors.New("login: NO [AUTHENTICATIONFAILED] Invalid credentials")

func TestRefusedLoginRetriesOnItsOwnSchedule(t *testing.T) {
	w := &routineWorker{}
	for index, want := range []time.Duration{time.Hour, 6 * time.Hour, 12 * time.Hour, 24 * time.Hour, 48 * time.Hour, 48 * time.Hour} {
		// Ten network failures beforehand do not move the schedule along.
		if got := w.failureDelay(errRefusedLogin, 10, index+1); got != want {
			t.Errorf("pause after refused login %d = %s, want %s", index+1, got, want)
		}
	}
	if got := w.failureDelay(errors.New("connection reset"), 10, 3); got > maxRetryDelay {
		t.Errorf("pause after a network failure = %s, want at most %s", got, maxRetryDelay)
	}
}

func TestRefusedLoginKeepsTheRoutineSwitchedOn(t *testing.T) {
	fixture := newBackendFixture(t)
	item := createRecoveryDeferredRoutine(t, fixture)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	worker := &routineWorker{
		host: newForegroundRecoveryHost(), store: fixture.store, item: item, ctx: ctx, cancel: cancel, authFailures: 1,
		searchSourceMailbox: func(context.Context, store.MailAccount, string, uint32, time.Time) (imapclient.MailboxUIDSearch, error) {
			return imapclient.MailboxUIDSearch{}, errRefusedLogin
		},
	}
	before := time.Now()
	if err := worker.runOnce("poll", 1); !errors.Is(err, errRefusedLogin) {
		t.Fatalf("run error = %v, want the refused login", err)
	}
	current, err := getRoutine(ctx, fixture.db, item.UserID, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !current.Enabled || current.State != "retrying" || current.LastError == "" {
		t.Fatalf("routine enabled=%t state=%q error=%q, want it waiting for its next attempt",
			current.Enabled, current.State, current.LastError)
	}
	if wait := current.NextRetryAt.Sub(before); wait < 6*time.Hour-time.Minute || wait > 6*time.Hour+time.Minute {
		t.Fatalf("second refused login waits %s, want 6h", wait)
	}

	// A restart waits out what is left, on both connections it would open.
	restarted := &routineWorker{item: current}
	if wait := restarted.storedRetryWait(); wait < 5*time.Hour || !restarted.pausedForCredentials() {
		t.Fatalf("wait after a restart = %s paused=%t, want the stored pause", wait, restarted.pausedForCredentials())
	}
	other := &routineWorker{item: current}
	other.item.LastError = "The IMAP server timed out."
	if wait := other.storedRetryWait(); wait != maxRetryDelay {
		t.Fatalf("wait after a network failure = %s, want it capped at %s", wait, maxRetryDelay)
	}

	// Saving the routine, with the corrected password for one, ends the wait.
	saved, err := persistRoutine(ctx, fixture.db, current)
	if err != nil {
		t.Fatal(err)
	}
	if wait := (&routineWorker{item: saved}).storedRetryWait(); wait != 0 {
		t.Fatalf("wait after saving = %s, want none", wait)
	}
}

func TestOnlyTheReaderEndsARetryPause(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	worker := &routineWorker{ctx: ctx, triggers: make(chan string, 1)}
	done := make(chan bool, 1)
	go func() { done <- worker.waitToRetry(time.Hour) }()
	worker.Trigger("idle")
	select {
	case <-done:
		t.Fatal("new mail at the source ended the pause")
	case <-time.After(50 * time.Millisecond):
	}
	worker.Trigger("manual")
	select {
	case resumed := <-done:
		if !resumed {
			t.Fatal("a manual run stopped the loop")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a manual run waited for the pause")
	}
	if trigger := <-worker.triggers; trigger != "manual" {
		t.Fatalf("next run trigger = %q, want manual", trigger)
	}
}

func TestSuccessfulRunWakesTheWatcher(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	worker := &routineWorker{ctx: ctx, recovered: make(chan struct{}, 1)}
	worker.recovered <- struct{}{} // an older success says nothing about this pause
	done := make(chan bool, 1)
	go func() { done <- worker.waitToWatch(time.Hour) }()
	select {
	case <-done:
		t.Fatal("an older success ended the pause")
	case <-time.After(50 * time.Millisecond):
	}
	worker.recovered <- struct{}{}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a successful run did not wake the watcher")
	}
}
