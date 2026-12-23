package keystore

import (
	"context"
	"testing"

	"rolltop/backend/store"
	"rolltop/backend/store/storetest"
)

func TestSaveAutocryptContactKeyNeverDemotesManualKey(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user, err := db.CreateUser(ctx, "owner@example.test", "Owner", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	contact, err := db.CreateContact(ctx, user.ID, store.Contact{
		DisplayName: "Alice",
		Emails:      []store.ContactEmail{{Email: "alice@example.test", IsPrimary: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// The user pins Alice's real key by hand.
	manual, err := UpsertContactPublicKey(ctx, db, store.ContactPGPPublicKey{
		UserID:           user.ID,
		ContactID:        contact.ID,
		Email:            "alice@example.test",
		PublicKeyArmored: "alice real key",
		SourceKind:       "manual",
		IsPreferred:      true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// A spoofed Autocrypt header arrives with an attacker key for the same
	// address. It must neither be stored nor displace the pinned key.
	if err := SaveAutocryptContactKey(ctx, db, user.ID, ContactPublicKeyInput{
		Email:            "alice@example.test",
		Label:            "alice@example.test",
		PublicKeyArmored: "attacker key",
		SourceKind:       "autocrypt",
	}); err != nil {
		t.Fatal(err)
	}

	keys, err := ListAllPublicKeysForEmails(ctx, db, user.ID, []string{"alice@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 {
		t.Fatalf("key count = %d, want 1 (autocrypt key must not be stored over a manual one)", len(keys))
	}
	if keys[0].ID != manual.ID || !keys[0].IsPreferred || keys[0].PublicKeyArmored != "alice real key" {
		t.Fatalf("manual key was disturbed: %+v", keys[0])
	}
}

func TestSaveAutocryptContactKeyPrefersDiscoveredWhenNoManualKey(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user, err := db.CreateUser(ctx, "owner2@example.test", "Owner", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveAutocryptContactKey(ctx, db, user.ID, ContactPublicKeyInput{
		Email:            "bob@example.test",
		Label:            "bob@example.test",
		PublicKeyArmored: "bob autocrypt key",
		SourceKind:       "autocrypt",
	}); err != nil {
		t.Fatal(err)
	}
	keys, err := ListAllPublicKeysForEmails(ctx, db, user.ID, []string{"bob@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || !keys[0].IsPreferred || keys[0].SourceKind != "autocrypt" {
		t.Fatalf("discovered key = %+v, want one preferred autocrypt key", keys)
	}
}

func TestDiscoveredKeyNeverReplacesAnotherDiscoveredOne(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user, err := db.CreateUser(ctx, "owner3@example.test", "Owner", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	keys := func() []store.ContactPGPPublicKey {
		t.Helper()
		keys, err := ListAllPublicKeysForEmails(ctx, db, user.ID, []string{"bob@example.test"})
		if err != nil {
			t.Fatal(err)
		}
		return keys
	}
	for _, armored := range []string{"first key", "second key", "first key"} {
		if err := SaveAutocryptContactKey(ctx, db, user.ID, ContactPublicKeyInput{Email: "bob@example.test", PublicKeyArmored: armored}); err != nil {
			t.Fatal(err)
		}
	}
	got := keys()
	if len(got) != 1 || got[0].PublicKeyArmored != "first key" || got[0].SourceKind != LearnedKeySource {
		t.Fatalf("keys = %+v, want the first one alone, marked as learned", got)
	}

	// The reader compares the fingerprint and confirms the key.
	if _, err := SaveDiscoveredContactKey(ctx, db, user.ID, ContactPublicKeyInput{
		ID: got[0].ID, Email: "bob@example.test", PublicKeyArmored: "first key", Fingerprint: "ABCD", SourceKind: ChosenKeySource(got[0].SourceKind),
	}); err != nil {
		t.Fatal(err)
	}
	got = keys()
	if len(got) != 1 || isLearnedKey(got[0].SourceKind) || got[0].Fingerprint != "ABCD" || !got[0].IsPreferred {
		t.Fatalf("keys = %+v, want the same key, confirmed", got)
	}

	// Taking another key is theirs to decide as well, and that one is used.
	if _, err := SaveDiscoveredContactKey(ctx, db, user.ID, ContactPublicKeyInput{
		Email: "bob@example.test", PublicKeyArmored: "second key", SourceKind: ChosenKeySource("autocrypt"),
	}); err != nil {
		t.Fatal(err)
	}
	got = keys()
	if len(got) != 2 || got[0].PublicKeyArmored != "second key" || !got[0].IsPreferred || got[1].IsPreferred {
		t.Fatalf("keys = %+v, want the imported one preferred", got)
	}
}
