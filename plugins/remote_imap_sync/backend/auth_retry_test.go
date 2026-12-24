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
	// Nothing tells the routine that the destination account's password was
	// corrected, so it keeps looking.
	if got := w.failureDelay(destinationLoginError{errRefusedLogin}, 10, 5); got != time.Hour {
		t.Errorf("pause after a login the destination refused = %s, want %s", got, time.Hour)
	}
}

func TestRestartGoesOnWhereTheScheduleStood(t *testing.T) {
	started := time.Now().Add(-time.Minute)
	for refused := range len(remoteAuthenticationRetryDelays) {
		pause := remoteAuthenticationRetryDelay(refused + 1)
		worker := &routineWorker{item: routine{LastError: sanitizeRemoteError(errRefusedLogin), LastStartedAt: started,
			NextRetryAt: started.Add(pause + 20*time.Second)}}
		if got := worker.storedAuthFailures(); got != refused+1 {
			t.Errorf("refused logins behind a pause of %s = %d, want %d", pause, got, refused+1)
		}
		worker.item.LastError = "The IMAP server timed out."
		if got := worker.storedAuthFailures(); got != 0 {
			t.Errorf("refused logins behind a network failure = %d, want none", got)
		}
	}
}

func TestRestartWaitsOutThePauseBeforeItLogsIn(t *testing.T) {
	fixture := newBackendFixture(t)
	item := createRecoveryDeferredRoutine(t, fixture)
	item.LastError, item.LastStartedAt = sanitizeRemoteError(errRefusedLogin), time.Now()
	item.NextRetryAt = item.LastStartedAt.Add(48*time.Hour + time.Second)
	logins := make(chan string, 4)
	worker := newRoutineWorker(context.Background(), newForegroundRecoveryHost(), fixture.store, nil, item)
	worker.searchSourceMailbox = func(context.Context, store.MailAccount, string, uint32, time.Time) (imapclient.MailboxUIDSearch, error) {
		logins <- "run"
		return imapclient.MailboxUIDSearch{}, errRefusedLogin
	}
	worker.watchSourceMailbox = func(context.Context, store.MailAccount, string, func()) error {
		logins <- "watch"
		return errRefusedLogin
	}
	worker.Start()
	defer worker.Stop()
	for _, trigger := range []string{"scheduled", "idle"} {
		worker.Trigger(trigger)
		select {
		case who := <-logins:
			t.Fatalf("%s logged in during the pause, after the trigger %q", who, trigger)
		case <-time.After(50 * time.Millisecond):
		}
	}
	// The reader may ask, and a refusal then goes on with the longest pause.
	worker.Trigger("manual")
	select {
	case <-logins:
	case <-time.After(5 * time.Second):
		t.Fatal("a manual run waited for the pause")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		current, err := getRoutine(context.Background(), fixture.db, item.UserID, item.ID)
		if err != nil {
			t.Fatal(err)
		}
		if wait := time.Until(current.NextRetryAt); current.State == "retrying" && wait > 47*time.Hour {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("state=%q wait=%s, want 48h", current.State, wait)
		}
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
