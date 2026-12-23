// File overview: A saved mail password stays with the server it was entered for.

package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mmcrypto "rolltop/backend/crypto"
	"rolltop/backend/store"
	"rolltop/backend/store/storetest"
)

func TestSavedMailPasswordIsNotCarriedToAnotherServer(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user, err := db.CreateUser(ctx, "reuse@example.test", "Reuse", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{store: db, masterKey: bytes.Repeat([]byte{7}, 32), events: newEventHub()}
	base := accountSettingsInput{
		Email: "reuse@example.test", Host: "imap.example.test", Port: 993, Username: "reuse", Password: "mailbox secret", UseTLS: true,
		SMTPHost: "smtp.example.test", SMTPPort: 587, SMTPUsername: "reuse", SMTPPassword: "outgoing secret", SMTPUseTLS: true, Mailbox: "*",
	}
	saved, message, err := server.saveMailAccountFromInput(ctx, user.ID, base)
	if err != nil {
		t.Fatalf("create: %s %v", message, err)
	}
	base.ID, base.Password, base.SMTPPassword = saved.ID, "", ""

	refused := map[string]func(*accountSettingsInput){
		"host":          func(in *accountSettingsInput) { in.Host = "imap.elsewhere.test" },
		"port":          func(in *accountSettingsInput) { in.Port = 1993 },
		"username":      func(in *accountSettingsInput) { in.Username = "somebody" },
		"no tls":        func(in *accountSettingsInput) { in.UseTLS = false },
		"smtp host":     func(in *accountSettingsInput) { in.SMTPHost = "smtp.elsewhere.test" },
		"smtp port":     func(in *accountSettingsInput) { in.SMTPPort = 465 },
		"smtp username": func(in *accountSettingsInput) { in.SMTPUsername = "somebody" },
		"smtp no tls":   func(in *accountSettingsInput) { in.SMTPUseTLS = false },
		"same as imap":  func(in *accountSettingsInput) { in.Host, in.SMTPSameAsIMAP = "imap.elsewhere.test", true },
		"same as imap, new port": func(in *accountSettingsInput) {
			in.SMTPPort, in.SMTPSameAsIMAP, in.SMTPPassword = 2525, true, "ignored"
		},
	}
	for name, change := range refused {
		in := base
		change(&in)
		if _, message, err := server.saveMailAccountFromInput(ctx, user.ID, in); err == nil || message == "" {
			t.Errorf("%s: a changed login was saved without its password (%q, %v)", name, message, err)
		}
	}
	after, err := db.GetMailAccountForUser(ctx, user.ID, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Host != "imap.example.test" || after.SMTPHost != "smtp.example.test" {
		t.Fatalf("a refused save changed the account: %+v", after)
	}

	in := base
	in.Label, in.Host = "Renamed", "IMAP.example.test "
	if _, message, err := server.saveMailAccountFromInput(ctx, user.ID, in); err != nil {
		t.Fatalf("an unchanged login asked for the password: %s %v", message, err)
	}

	in = base
	in.Host, in.SMTPHost, in.Password = "imap.new.test", "smtp.new.test", "new secret"
	moved, message, err := server.saveMailAccountFromInput(ctx, user.ID, in)
	if err != nil {
		t.Fatalf("a changed login with its password: %s %v", message, err)
	}
	if got, err := mmcrypto.DecryptString(server.masterKey, moved.EncryptedSMTPPassword); err != nil || got != "new secret" {
		t.Fatalf("the old outgoing password went along to the new server: %q, %v", got, err)
	}

	in.SMTPSameAsIMAP = true
	if _, message, err := server.saveMailAccountFromInput(ctx, user.ID, in); err != nil {
		t.Fatalf("same as imap with its password: %s %v", message, err)
	}
	in.Password, in.Label = "", "Renamed again"
	same, message, err := server.saveMailAccountFromInput(ctx, user.ID, in)
	if err != nil {
		t.Fatalf("an unchanged shared login asked for the password: %s %v", message, err)
	}
	if same.SMTPHost != "imap.new.test" || same.EncryptedSMTPPassword != same.EncryptedPassword {
		t.Fatalf("the shared login was not kept: %+v", same)
	}
}

func TestIMAPPasswordNeedsTLSOutsideTheLocalNetwork(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user, err := db.CreateUser(ctx, "tls@example.test", "TLS", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{store: db, masterKey: bytes.Repeat([]byte{7}, 32), events: newEventHub()}
	original := lookupMailHost
	defer func() { lookupMailHost = original }()
	lookupMailHost = func(_ context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "mail.home.example.test":
			return []net.IPAddr{{IP: net.ParseIP("192.168.1.5")}}, nil
		case "mixed.example.test":
			return []net.IPAddr{{IP: net.ParseIP("192.168.1.5")}, {IP: net.ParseIP("203.0.113.9")}}, nil
		}
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	for host, allowed := range map[string]bool{
		"mail.home.example.test": true, "mixed.example.test": false,
		"imap.example.test": false, "203.0.113.9": false, "127.0.0.1": true, "192.168.1.5": true, "dovecot": true,
	} {
		_, message, err := server.saveMailAccountFromInput(ctx, user.ID, accountSettingsInput{
			Email: "tls@example.test", Host: host, Port: 143, Username: host, Password: "secret", SMTPSameAsIMAP: true, Mailbox: "*",
		})
		if (err == nil) != allowed {
			t.Errorf("plain IMAP to %s: allowed = %t, want %t (%s)", host, err == nil, allowed, message)
		}
	}
}

func TestSavedSMTPPasswordIsNotCarriedToAnotherServer(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user, err := db.CreateUser(ctx, "smtp-reuse@example.test", "SMTP", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{store: db, masterKey: bytes.Repeat([]byte{7}, 32), events: newEventHub()}
	encrypted, err := mmcrypto.EncryptString(server.masterKey, "outgoing secret")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := db.CreateSMTPAccount(ctx, store.SMTPAccount{
		UserID: user.ID, Label: "Out", Host: "smtp.example.test", Port: 587, Username: "out", EncryptedPassword: encrypted, UseTLS: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	post := func(host, password string) int {
		body, err := json.Marshal(map[string]any{
			"id": saved.ID, "label": "Out", "host": host, "port": 587, "username": "out", "password": password, "use_tls": true,
		})
		if err != nil {
			t.Fatal(err)
		}
		request := duplicateRequest(t, server, user, http.MethodPost, "/api/smtp-accounts")
		request.Body = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(string(body))).Body
		response := httptest.NewRecorder()
		server.apiSMTPAccount(response, request)
		return response.Code
	}
	if code := post("smtp.elsewhere.test", ""); code != http.StatusBadRequest {
		t.Fatalf("another server without the password: status %d", code)
	}
	if code := post("smtp.example.test", ""); code != http.StatusOK {
		t.Fatalf("the same server without the password: status %d", code)
	}
	if code := post("smtp.elsewhere.test", "outgoing secret"); code != http.StatusOK {
		t.Fatalf("another server with the password: status %d", code)
	}
}
