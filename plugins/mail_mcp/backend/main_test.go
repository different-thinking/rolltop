package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rolltop/backend/plugins"
	"rolltop/backend/store"
	"rolltop/backend/store/storetest"
)

func TestMailMessageGetRequiresUserOwnedMessage(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	first := createTestMessage(t, ctx, db, "first@example.test", "First message", 1)
	second := createTestMessage(t, ctx, db, "second@example.test", "Second message", 2)

	if _, err := mailMessageGet(ctx, db, first.UserID, messageID(first.ID), "metadata"); err != nil {
		t.Fatalf("own message lookup failed: %v", err)
	}
	if _, err := mailMessageGet(ctx, db, first.UserID, messageID(second.ID), "metadata"); !store.IsNotFound(err) {
		t.Fatalf("cross-user message lookup err = %v, want not found", err)
	}
}

func TestListMessagesRequiresUserOwnedMailbox(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	first := createTestMessage(t, ctx, db, "first@example.test", "First message", 1)
	second := createTestMessage(t, ctx, db, "second@example.test", "Second message", 2)

	messages, _, err := listMessages(ctx, db, first.UserID, listArgs{LabelIDs: []string{mailLabelID(first.MailboxID)}}, false)
	if err != nil {
		t.Fatalf("own mailbox list failed: %v", err)
	}
	if len(messages) != 1 || messages[0].ID != first.ID {
		t.Fatalf("own mailbox messages = %+v, want only %d", messages, first.ID)
	}
	if _, _, err := listMessages(ctx, db, first.UserID, listArgs{LabelIDs: []string{mailLabelID(second.MailboxID)}}, false); !store.IsNotFound(err) {
		t.Fatalf("cross-user mailbox list err = %v, want not found", err)
	}
}

func TestBearerUserIDRequiresIssuedAccessToken(t *testing.T) {
	p := &mailMCPPlugin{access: map[string]oauthToken{}}
	req := httptest.NewRequest("POST", "/api/plugins/mail_mcp/mcp", nil)
	req.Header.Set("Authorization", "Bearer missing")
	if _, ok := p.bearerUserID(req); ok {
		t.Fatal("missing token authenticated")
	}

	p.access[codeHash("valid-token")] = oauthToken{UserID: 42, ClientID: "test", Scope: "mail.readonly", ExpiresAt: time.Now().Add(time.Minute)}
	req.Header.Set("Authorization", "Bearer valid-token")
	userID, ok := p.bearerUserID(req)
	if !ok || userID != 42 {
		t.Fatalf("valid token userID=%d ok=%t, want 42 true", userID, ok)
	}
}

func TestGrantRevokeClearsActiveTokens(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	user, err := db.CreateUser(ctx, "grant@example.test", "Grant", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := upsertMailMCPGrant(ctx, db, user.ID, "chatgpt", "mail.readonly", "https://chat.openai.com/callback")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := mailMCPGrantActive(ctx, db, user.ID, grant.ID); err != nil || !ok {
		t.Fatalf("active=%t err=%v, want active grant", ok, err)
	}
	p := &mailMCPPlugin{
		access:  map[string]oauthToken{codeHash("access"): {UserID: user.ID, GrantID: grant.ID, ClientID: "chatgpt", Scope: "mail.readonly", ExpiresAt: time.Now().Add(time.Hour)}},
		refresh: map[string]oauthToken{codeHash("refresh"): {UserID: user.ID, GrantID: grant.ID, ClientID: "chatgpt", Scope: "mail.readonly", ExpiresAt: time.Now().Add(time.Hour)}},
	}
	if err := revokeMailMCPGrant(ctx, db, user.ID, grant.ID); err != nil {
		t.Fatal(err)
	}
	p.revokeTokens(user.ID, grant.ID)
	if ok, err := mailMCPGrantActive(ctx, db, user.ID, grant.ID); err != nil || ok {
		t.Fatalf("active=%t err=%v, want revoked grant", ok, err)
	}
	if len(p.access) != 0 || len(p.refresh) != 0 {
		t.Fatalf("tokens after revoke access=%d refresh=%d, want none", len(p.access), len(p.refresh))
	}
}

func TestAuthorizationServerMetadataUsesRequestBaseURL(t *testing.T) {
	p := &mailMCPPlugin{}
	req := httptest.NewRequest("GET", "/api/plugins/mail_mcp/.well-known/oauth-authorization-server", nil)
	req.Host = "rolltop.example.test"
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()

	p.authorizationServerMetadata(testAPIHost{}, "", rec, req)

	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["issuer"] != "https://rolltop.example.test/api/plugins/mail_mcp" {
		t.Fatalf("issuer = %v", body["issuer"])
	}
	if body["authorization_endpoint"] != "https://rolltop.example.test/api/plugins/mail_mcp/oauth/authorize" {
		t.Fatalf("authorization_endpoint = %v", body["authorization_endpoint"])
	}
	if body["registration_endpoint"] != "https://rolltop.example.test/api/plugins/mail_mcp/oauth/register" {
		t.Fatalf("registration_endpoint = %v", body["registration_endpoint"])
	}
}

func TestRegisterClientReturnsPublicClientID(t *testing.T) {
	p := &mailMCPPlugin{}
	req := httptest.NewRequest("POST", "/api/plugins/mail_mcp/oauth/register", strings.NewReader(`{
		"client_name": "ChatGPT",
		"redirect_uris": ["https://chat.openai.com/aip/oauth/callback"],
		"token_endpoint_auth_method": "none"
	}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	p.registerClient(testAPIHost{}, "", rec, req)

	if rec.Code != 200 {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	clientID, _ := body["client_id"].(string)
	if !strings.HasPrefix(clientID, "mail-mcp-") {
		t.Fatalf("client_id = %q", clientID)
	}
	if body["token_endpoint_auth_method"] != "none" {
		t.Fatalf("token_endpoint_auth_method = %v", body["token_endpoint_auth_method"])
	}
}

func TestValidPKCEVerifierS256(t *testing.T) {
	verifier := "pkce-verifier"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	if !validPKCEVerifier(verifier, challenge) {
		t.Fatal("S256 verifier was rejected")
	}
	if validPKCEVerifier("wrong", challenge) {
		t.Fatal("wrong verifier was accepted")
	}
}

func TestMCPAuthenticateHeaderIncludesResourceMetadata(t *testing.T) {
	req := httptest.NewRequest("POST", "/api/plugins/mail_mcp/mcp", nil)
	req.Host = "rolltop.example.test"
	req.Header.Set("X-Forwarded-Proto", "https")

	header := mailMCPAuthenticateHeader(req, "invalid_token")

	if !strings.Contains(header, `resource_metadata="https://rolltop.example.test/api/plugins/mail_mcp/.well-known/oauth-protected-resource"`) {
		t.Fatalf("WWW-Authenticate header missing resource metadata: %s", header)
	}
	if !strings.Contains(header, `error="invalid_token"`) {
		t.Fatalf("WWW-Authenticate header missing error: %s", header)
	}
}

func TestConsentTokenValidation(t *testing.T) {
	rawURL := "/api/plugins/mail_mcp/oauth/authorize?response_type=code&client_id=mail-mcp-3_j23z1tMQTM_ixPjDSDJh6yje33nej-l-dTrD45s04&redirect_uri=https%3A%2F%2Fchatgpt.com%2Fconnector%2Foauth%2Fr1-r3wGxJrBd&scope=mail.readonly&code_challenge=kb8ZNqBN70AFtilmuQTRg1XsBaqiybACBqNTRn-Y5uM&code_challenge_method=S256&resource=https%3A%2F%2Fmail.theparkerstewarts.com%2Fapi%2Fplugins%2Fmail_mcp%2Fmcp&state=oauth_s_6a31d2a5e2888191a48771d5522ead45&ui_locales=en-US"
	host := testAPIHost{}
	const userID = int64(7)
	getReq := httptest.NewRequest("GET", rawURL, nil)
	token, err := newConsentToken(host, getReq, userID)
	if err != nil {
		t.Fatal(err)
	}

	postReq := httptest.NewRequest("POST", rawURL, nil)
	postReq.Form = map[string][]string{"consent_token": {token}}
	if !validConsentToken(host, postReq, userID) {
		t.Fatal("matching consent token was rejected")
	}

	tamperedReq := httptest.NewRequest("POST", rawURL+"&scope=other", nil)
	tamperedReq.Form = map[string][]string{"consent_token": {token}}
	if validConsentToken(host, tamperedReq, userID) {
		t.Fatal("consent token was accepted for a different OAuth query")
	}

	// A token minted while one user was signed in must not validate for another:
	// otherwise an attacker's token could be replayed in a victim's session.
	otherReq := httptest.NewRequest("POST", rawURL, nil)
	otherReq.Form = map[string][]string{"consent_token": {token}}
	if validConsentToken(host, otherReq, userID+1) {
		t.Fatal("consent token was accepted for a different user")
	}
}

func TestConsentPageAllowsOAuthRedirectOrigin(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/plugins/mail_mcp/oauth/authorize?response_type=code", nil)
	rec := httptest.NewRecorder()

	writeConsentPage(testAPIHost{}, rec, req, 1, "ChatGPT", "https://chatgpt.com/connector/oauth/callback", "mail.readonly")

	policy := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(policy, "form-action 'self' https://chatgpt.com;") {
		t.Fatalf("consent CSP = %q, want ChatGPT callback origin", policy)
	}
	if strings.Contains(policy, "/connector/oauth/callback") {
		t.Fatalf("consent CSP = %q, want origin without callback path", policy)
	}
}

func TestConsentPageCSPRejectsUnsafeRedirectHost(t *testing.T) {
	policy := consentPageCSP("https://chatgpt.com;form-action-https://evil.example/callback")
	if strings.Contains(policy, "evil.example") || policy != "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; base-uri 'none'" {
		t.Fatalf("consent CSP = %q, want self-only fallback", policy)
	}
}

func TestListMessagesSupportsDateQuery(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	user, account, mailbox, blob := createTestMailbox(t, ctx, db, "range@example.test")
	_ = createMailboxMessage(t, ctx, db, user.ID, account.ID, mailbox.ID, blob.ID, "Old message", 1, time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC))
	inRange := createMailboxMessage(t, ctx, db, user.ID, account.ID, mailbox.ID, blob.ID, "Range message", 2, time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC))
	_ = createMailboxMessage(t, ctx, db, user.ID, account.ID, mailbox.ID, blob.ID, "New message", 3, time.Date(2026, 6, 17, 12, 0, 0, 0, time.UTC))

	messages, _, err := listMessages(ctx, db, user.ID, listArgs{Q: "after:2026/6/16 before:2026/6/17", MaxResults: 20}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || messages[0].ID != inRange.ID {
		t.Fatalf("messages = %+v, want only %d", messages, inRange.ID)
	}
}

func createTestMessage(t *testing.T, ctx context.Context, db *store.Store, email, subject string, uid uint32) store.MessageRecord {
	return createTestMessageAt(t, ctx, db, email, subject, uid, time.Now())
}

func createTestMessageAt(t *testing.T, ctx context.Context, db *store.Store, email, subject string, uid uint32, date time.Time) store.MessageRecord {
	t.Helper()
	user, account, mailbox, blob := createTestMailbox(t, ctx, db, email)
	return createMailboxMessage(t, ctx, db, user.ID, account.ID, mailbox.ID, blob.ID, subject, uid, date)
}

func createTestMailbox(t *testing.T, ctx context.Context, db *store.Store, email string) (store.User, store.MailAccount, store.Mailbox, store.BlobRecord) {
	t.Helper()
	user, err := db.CreateUser(ctx, email, email, "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	account, err := db.CreateMailAccount(ctx, store.MailAccount{
		UserID:            user.ID,
		Email:             email,
		Host:              "imap.example.test",
		Port:              993,
		Username:          email,
		EncryptedPassword: "secret",
		UseTLS:            true,
		Mailbox:           store.DefaultMailboxPattern,
	})
	if err != nil {
		t.Fatal(err)
	}
	mailbox, err := db.GetOrCreateMailbox(ctx, user.ID, account.ID, "INBOX")
	if err != nil {
		t.Fatal(err)
	}
	blob, err := db.CreateBlob(ctx, store.BlobRecord{
		UserID: user.ID,
		Kind:   "message",
		Path:   filepath.Join("accounts", "1", "mailboxes", "INBOX", email+".eml"),
		SHA256: email,
		Size:   64,
	})
	if err != nil {
		t.Fatal(err)
	}
	return user, account, mailbox, blob
}

func createGrantTable(t *testing.T, ctx context.Context, db *store.Store) {
	t.Helper()
	_, err := db.DB().ExecContext(ctx, `CREATE TABLE IF NOT EXISTS plugin_mail_mcp_grants (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		client_id TEXT NOT NULL DEFAULT '',
		scope TEXT NOT NULL DEFAULT '',
		redirect_uri TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL,
		last_used_at INTEGER NOT NULL DEFAULT 0,
		revoked_at INTEGER NOT NULL DEFAULT 0
	)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.DB().ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_plugin_mail_mcp_grants_user_client_scope ON plugin_mail_mcp_grants(user_id, client_id, scope)`)
	if err != nil {
		t.Fatal(err)
	}
}

func createMailboxMessage(t *testing.T, ctx context.Context, db *store.Store, userID, accountID, mailboxID, blobID int64, subject string, uid uint32, date time.Time) store.MessageRecord {
	t.Helper()
	msg, err := db.CreateMessage(ctx, store.CreateMessage{
		UserID:          userID,
		AccountID:       accountID,
		MailboxID:       mailboxID,
		BlobID:          blobID,
		MessageIDHeader: "<" + subject + "@example.test>",
		Subject:         subject,
		FromAddr:        "sender@example.test",
		ToAddr:          "recipient@example.test",
		Date:            date,
		InternalDate:    date,
		UID:             uid,
		Size:            64,
		BlobPath:        filepath.Join("accounts", "1", "mailboxes", "INBOX", subject+".eml"),
		BodyText:        "body for " + subject,
	})
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

type testAPIHost struct {
	plugins.APIHost
}

func (testAPIHost) MasterKey() []byte {
	return []byte("test master key")
}

func (testAPIHost) WriteJSON(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

func TestListMessagesPaginatesQueryResultsWithoutLooping(t *testing.T) {
	ctx := context.Background()
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	user, account, mailbox, blob := createTestMailbox(t, ctx, db, "page@example.test")
	// Interleave matching and non-matching messages so the in-memory filter is
	// active and the matches are spread across store offsets rather than sitting
	// in one contiguous window.
	want := map[int64]bool{}
	uid := uint32(1)
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		keep := createMailboxMessage(t, ctx, db, user.ID, account.ID, mailbox.ID, blob.ID, "keepme subject", uid, base.Add(time.Duration(uid)*time.Minute))
		want[keep.ID] = true
		uid++
		createMailboxMessage(t, ctx, db, user.ID, account.ID, mailbox.ID, blob.ID, "unrelated", uid, base.Add(time.Duration(uid)*time.Minute))
		uid++
	}

	got := map[int64]bool{}
	token := ""
	for pages := 0; ; pages++ {
		if pages > 20 {
			t.Fatal("pagination did not terminate: the cursor is looping")
		}
		msgs, next, err := listMessages(ctx, db, user.ID, listArgs{Q: "keepme", MaxResults: 2, PageToken: token}, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(msgs) > 2 {
			t.Fatalf("page returned %d messages, want at most MaxResults=2", len(msgs))
		}
		for _, m := range msgs {
			if got[m.ID] {
				t.Fatalf("message %d was returned on more than one page", m.ID)
			}
			got[m.ID] = true
		}
		if next == "" {
			break
		}
		token = next
	}
	if len(got) != len(want) {
		t.Fatalf("paged matches = %d, want %d", len(got), len(want))
	}
	for id := range want {
		if !got[id] {
			t.Fatalf("match %d was never returned across pages", id)
		}
	}
}

// recordingStartHost captures what Start registers, so a test can ask what the
// host will enforce on each route rather than what the handler happens to do.
type recordingStartHost struct {
	plugins.BackendStartHost
	protected []plugins.ProtectedAPIRoute
	public    []plugins.PublicAPIRoute
}

type noopRouteHandle struct{}

func (noopRouteHandle) Unregister() {}

func (h *recordingStartHost) RegisterProtectedAPI(_ string, route plugins.ProtectedAPIRoute) (plugins.ProtectedAPIRouteHandle, error) {
	h.protected = append(h.protected, route)
	return noopRouteHandle{}, nil
}

func (h *recordingStartHost) RegisterPublicAPI(_ string, route plugins.PublicAPIRoute) (plugins.ProtectedAPIRouteHandle, error) {
	h.public = append(h.public, route)
	return noopRouteHandle{}, nil
}

// The consent page is plain HTML served to a browser: its form POST carries no
// CSRF header, and a plugin has no way to mint the token a hidden field would
// need. So the host's default-deny CSRF check would answer 403 to every client
// authorization -- a break nothing else here would catch, because the tests
// around p.authorize call it directly and never pass through that gate.
//
// The consent token is what the opt-out stands on: an HMAC under the master key
// over the user and the exact query, ten minutes old at most, and readable only
// from the page itself.
func TestConsentRouteOptsOutOfTheHostCSRFCheck(t *testing.T) {
	host := &recordingStartHost{}
	plugin := &mailMCPPlugin{}
	if err := plugin.Start(host); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(plugin.unregister)

	wantPath := apiPath + "/oauth/authorize"
	var found *plugins.ProtectedAPIRoute
	for i := range host.protected {
		route := host.protected[i]
		if route.Path == wantPath {
			found = &route
			continue
		}
		if route.SkipCSRFCheck {
			t.Fatalf("route %q opts out of the CSRF check with no reason recorded in this test", route.Path)
		}
	}
	if found == nil {
		t.Fatalf("the consent route %q is no longer registered", wantPath)
	}
	if !found.SkipCSRFCheck {
		t.Fatalf("%q must set SkipCSRFCheck: its consent form sends no CSRF token, so the host would refuse every authorization", wantPath)
	}
}

func TestSnippetIsCutBetweenCharacters(t *testing.T) {
	if got, want := snippet("x"+strings.Repeat("ü", 100)), "x"+strings.Repeat("ü", 89); got != want {
		t.Fatalf("snippet = %q", got)
	}
}
