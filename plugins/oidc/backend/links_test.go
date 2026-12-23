// File overview: Tests for how accounts at the identity provider meet Rolltop
// users.

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"rolltop/backend/plugins"
	"rolltop/backend/store"
	"rolltop/backend/store/storetest"
)

func openLinks(t *testing.T) *store.Store {
	t.Helper()
	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate the oidc test source")
	}
	manifests, err := plugins.LoadManifests(filepath.Clean(filepath.Join(filepath.Dir(currentFile), "..", "..")))
	if err != nil {
		t.Fatal(err)
	}
	var selected []plugins.Manifest
	for _, manifest := range manifests {
		if manifest.ID == pluginID {
			selected = append(selected, manifest)
		}
	}
	if len(selected) != 1 {
		t.Fatalf("oidc manifests = %d, want 1", len(selected))
	}
	st, err := storetest.OpenWithManifests(t, selected)
	if err != nil {
		t.Fatalf("open store through the plugin's own migrations: %v", err)
	}
	return st
}

func TestOIDCAccountIsRecognisedByItsSubject(t *testing.T) {
	ctx := context.Background()
	db := openLinks(t)
	cfg := oidcConfig{Issuer: "https://issuer.example.test"}
	user, err := db.CreateUser(ctx, "me@example.test", "Me", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	other, err := db.CreateUser(ctx, "other@example.test", "Other", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	resolve := func(cfg oidcConfig, subject, email string) (int64, error) {
		got, err := resolveOIDCUser(ctx, db, cfg, subject, email, "")
		return got.ID, err
	}
	if id, err := resolve(cfg, "subject-1", user.Email); err != nil || id != user.ID {
		t.Fatalf("first sign-in = %d, %v", id, err)
	}
	// The next holder of the address is somebody else.
	var refused refusedError
	if _, err := resolve(cfg, "subject-2", user.Email); !errors.As(err, &refused) {
		t.Fatalf("another account with the same address = %v", err)
	}
	// The same account stays who it was, whatever address it carries now.
	if id, err := resolve(cfg, "subject-1", other.Email); err != nil || id != user.ID {
		t.Fatalf("after an address change = %d, %v", id, err)
	}
	// Subjects belong to their issuer.
	if id, err := resolve(oidcConfig{Issuer: "https://second.example.test"}, "subject-1", other.Email); err != nil || id != other.ID {
		t.Fatalf("the same subject elsewhere = %d, %v", id, err)
	}
}

func TestOIDCCreatesOnlyUsersSomebodyMeant(t *testing.T) {
	ctx := context.Background()
	db := openLinks(t)
	domain := oidcConfig{Issuer: "i", AutoCreate: true, AllowedDomains: map[string]bool{"example.test": true}}
	named := oidcConfig{Issuer: "i", AutoCreate: true, AllowedEmails: map[string]bool{"boss@example.test": true}}
	var refused refusedError
	for name, cfg := range map[string]oidcConfig{
		"switched off":     {Issuer: "i", AllowedDomains: domain.AllowedDomains},
		"no list":          {Issuer: "i", AutoCreate: true},
		"first, by domain": domain,
	} {
		if _, err := resolveOIDCUser(ctx, db, cfg, "s0", "new@example.test", ""); !errors.As(err, &refused) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if count, err := db.CountUsers(ctx); err != nil || count != 0 {
		t.Fatalf("users = %d, %v", count, err)
	}
	boss, err := resolveOIDCUser(ctx, db, named, "s1", "boss@example.test", "Boss")
	if err != nil || !boss.IsAdmin {
		t.Fatalf("the named first user = %+v, %v", boss, err)
	}
	next, err := resolveOIDCUser(ctx, db, domain, "s2", "new@example.test", "")
	if err != nil || next.IsAdmin {
		t.Fatalf("the second user = %+v, %v", next, err)
	}
}

func TestUserinfoMustBelongToTheIDToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"sub": "subject-1", "email": "me@example.test", "email_verified": true})
	}))
	defer srv.Close()
	if email, _, verified, err := fetchUserinfo(context.Background(), srv.URL, "token", "subject-1"); err != nil || email != "me@example.test" || verified == nil || !*verified {
		t.Fatalf("userinfo = %q %v %v", email, verified, err)
	}
	for _, subject := range []string{"subject-2", ""} {
		if _, _, _, err := fetchUserinfo(context.Background(), srv.URL, "token", subject); err == nil {
			t.Errorf("userinfo of another account was taken for %q", subject)
		}
	}
}

// A double click finishes the first sign-in twice at once. Both are the same
// account, so both are let in, whether or not the user existed before.
func TestParallelFirstSignInsAreOneAccount(t *testing.T) {
	ctx := context.Background()
	db := openLinks(t)
	if _, err := db.CreateUser(ctx, "first@example.test", "First", "hash", true); err != nil {
		t.Fatal(err)
	}
	cfg := oidcConfig{Issuer: "i", AutoCreate: true, AllowedDomains: map[string]bool{"example.test": true}}
	for subject, email := range map[string]string{"known": "first@example.test", "new": "new@example.test"} {
		ids, errs := make([]int64, 2), make([]error, 2)
		var wait sync.WaitGroup
		for i := range ids {
			wait.Go(func() {
				user, err := resolveOIDCUser(ctx, db, cfg, subject, email, "")
				ids[i], errs[i] = user.ID, err
			})
		}
		wait.Wait()
		if err := errors.Join(errs...); err != nil || ids[0] != ids[1] || ids[0] == 0 {
			t.Errorf("%s: users %v, %v", subject, ids, err)
		}
	}
}

func TestOnlyOneParallelFirstUserBecomesAdministrator(t *testing.T) {
	ctx := context.Background()
	db := openLinks(t)
	users, errs := make([]store.User, 2), make([]error, 2)
	var wait sync.WaitGroup
	for i, email := range []string{"a@example.test", "b@example.test"} {
		// Both were told that nobody is here yet.
		wait.Go(func() { users[i], errs[i] = createOIDCUser(ctx, db, email, "Name", true) })
	}
	wait.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	if users[0].IsAdmin == users[1].IsAdmin {
		t.Fatalf("administrators: %v and %v", users[0].IsAdmin, users[1].IsAdmin)
	}
}
