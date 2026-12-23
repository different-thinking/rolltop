// File overview: Tests for what a self-registered OAuth client may ask for.

package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"rolltop/backend/plugins"
	"rolltop/backend/store"
	"rolltop/backend/store/storetest"
)

type oauthTestHost struct {
	testAPIHost
	db     *store.Store
	userID int64
}

func (h oauthTestHost) Store() any { return h.db }
func (h oauthTestHost) RequireAPIAuth(http.ResponseWriter, *http.Request) (plugins.CurrentUser, bool) {
	return plugins.CurrentUser{UserID: h.userID}, true
}
func (oauthTestHost) WriteAPIError(w http.ResponseWriter, status int, message string) {
	http.Error(w, message, status)
}
func (oauthTestHost) ServerError(w http.ResponseWriter, err error) {
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

func register(t *testing.T, host plugins.APIHost, name string, redirects ...string) (int, string) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"client_name": name, "redirect_uris": redirects})
	rec := httptest.NewRecorder()
	(&mailMCPPlugin{}).registerClient(host, "", rec, httptest.NewRequest("POST", "/", strings.NewReader(string(body))))
	var out struct {
		ClientID string `json:"client_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out.ClientID
}

func TestAuthorizeTakesOnlyWhatTheClientRegistered(t *testing.T) {
	db, err := storetest.Open(t)
	if err != nil {
		t.Fatal(err)
	}
	user, err := db.CreateUser(context.Background(), "mcp@example.test", "MCP", "hash", false)
	if err != nil {
		t.Fatal(err)
	}
	host := oauthTestHost{db: db, userID: user.ID}
	p := &mailMCPPlugin{codes: map[string]oauthCode{}, access: map[string]oauthToken{}, refresh: map[string]oauthToken{}}
	const callback = "https://client.example.test/callback"
	_, clientID := register(t, host, "Assistant <b>", callback, "http://127.0.0.1:4000/cb")

	const verifier = "a verifier that is long enough to be one"
	challenge := challengeFor(verifier)
	query := func(change func(url.Values)) string {
		q := url.Values{"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {callback}, "code_challenge": {challenge}, "code_challenge_method": {"S256"}, "scope": {"nothing at all"}}
		change(q)
		return "/api/" + apiPath + "/oauth/authorize?" + q.Encode()
	}
	get := func(change func(url.Values)) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		p.authorize(host, "", rec, httptest.NewRequest("GET", query(change), nil))
		return rec
	}
	for name, change := range map[string]func(url.Values){
		"another return address": func(q url.Values) { q.Set("redirect_uri", "https://elsewhere.example.test/callback") },
		"an unregistered client": func(q url.Values) { q.Set("client_id", "Assistant") },
		"a changed client id":    func(q url.Values) { q.Set("client_id", clientID+"x") },
		"no challenge":           func(q url.Values) { q.Del("code_challenge") },
		"a plain challenge":      func(q url.Values) { q.Set("code_challenge_method", "plain") },
		"no challenge method":    func(q url.Values) { q.Del("code_challenge_method") },
	} {
		if rec := get(change); rec.Code != http.StatusBadRequest {
			t.Errorf("%s answered %d", name, rec.Code)
		}
	}
	page := get(func(url.Values) {})
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Assistant &lt;b&gt;") || !strings.Contains(page.Body.String(), callback) || strings.Contains(page.Body.String(), "nothing at all") {
		t.Fatalf("consent page = %d %s", page.Code, page.Body.String())
	}
	if rec := get(func(q url.Values) { q.Set("redirect_uri", "http://127.0.0.1:51234/cb") }); rec.Code != http.StatusOK {
		t.Errorf("another loopback port answered %d", rec.Code)
	}

	approve := func() string {
		target := query(func(url.Values) {})
		token, err := newConsentToken(host, httptest.NewRequest("GET", target, nil), user.ID)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST", target, strings.NewReader(url.Values{"approve": {"1"}, "consent_token": {token}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		p.authorize(host, "", rec, req)
		location, err := url.Parse(rec.Header().Get("Location"))
		if rec.Code != http.StatusFound || err != nil || !strings.HasPrefix(location.String(), callback) {
			t.Fatalf("approval = %d %s", rec.Code, rec.Header().Get("Location"))
		}
		return location.Query().Get("code")
	}
	exchange := func(code, verifier string) int {
		req := httptest.NewRequest("POST", "/", strings.NewReader(url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {clientID}, "redirect_uri": {callback}, "code_verifier": {verifier}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		p.token(host, "", rec, req)
		return rec.Code
	}
	for _, wrong := range []string{"", "another verifier"} {
		if status := exchange(approve(), wrong); status != http.StatusUnauthorized {
			t.Errorf("verifier %q answered %d", wrong, status)
		}
	}
	if status := exchange(approve(), verifier); status != http.StatusOK {
		t.Errorf("the right verifier answered %d", status)
	}
	grants, err := listMailMCPGrants(context.Background(), db, user.ID)
	if err != nil || len(grants) != 1 || grants[0].ClientName != "Assistant <b>" {
		t.Errorf("grants = %+v, %v", grants, err)
	}
}

func TestRegistrationRefusesUnusableClients(t *testing.T) {
	host := oauthTestHost{}
	for name, redirects := range map[string][]string{
		"none":              {},
		"clear text":        {"http://client.example.test/callback"},
		"script":            {"javascript://client/%0aalert(1)"},
		"no host":           {"https:///callback"},
		"a login in it":     {"https://client.example.test@elsewhere.example.test/"},
		"far too much":      {"https://client.example.test/" + strings.Repeat("a", 2000)},
		"more than allowed": {"https://client.example.test/" + strings.Repeat("a", maxRegistrationBytes)},
	} {
		if status, _ := register(t, host, "App", redirects...); status != http.StatusBadRequest {
			t.Errorf("%s answered %d", name, status)
		}
	}
	for _, redirect := range []string{"https://client.example.test/callback", "http://localhost:3000/cb", "http://[::1]:3000/cb", "cursor://anysphere.cursor/callback"} {
		if status, _ := register(t, host, "App", redirect); status != http.StatusOK {
			t.Errorf("%s answered %d", redirect, status)
		}
	}
}

func TestClientDisplayNameIsOneShortLine(t *testing.T) {
	if got := clientDisplayName(" Chat\u202e\n GPT "); got != "Chat GPT" {
		t.Errorf("name = %q", got)
	}
	if got := clientDisplayName(strings.Repeat("a", 500)); len([]rune(got)) != maxClientNameRunes+1 {
		t.Errorf("length = %d", len(got))
	}
}

func challengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
