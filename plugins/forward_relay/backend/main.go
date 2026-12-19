// File overview: Lifecycle and settings API for relay rules -- an IMAP inbox
// Rolltop does not mirror, whose new mail is forwarded unchanged except for a
// sender address the reader chose.

package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/mail"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	mmcrypto "rolltop/backend/crypto"
	"rolltop/backend/imapclient"
	"rolltop/backend/plugins"
	"rolltop/backend/smtpclient"
	"rolltop/backend/store"
)

const (
	apiPath      = "plugins/forward_relay"
	pluginID     = "forward_relay"
	maxRecipient = 10
)

type forwardRelayBackend struct {
	mu      sync.Mutex
	routes  []plugins.ProtectedAPIRouteHandle
	manager *relayManager
	// source and sender are the real IMAP and SMTP clients once Start has run;
	// a test sets them first to stand in for both servers.
	source mailboxSource
	sender relaySender
	// notices is the host's way to mail the reader, or a test's stand-in.
	notices noticeSender
}

var _ plugins.BackendPlugin = (*forwardRelayBackend)(nil)

// RolltopPlugin is loaded by the runtime Go plugin host.
func RolltopPlugin() plugins.BackendPlugin {
	return &forwardRelayBackend{}
}

func (*forwardRelayBackend) ID() string { return pluginID }

func (p *forwardRelayBackend) Start(host plugins.BackendStartHost) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopLocked()
	st, ok := host.Store().(*store.Store)
	if !ok || st == nil {
		return fmt.Errorf("forward relay store is not available")
	}
	handle, err := host.RegisterProtectedAPI(p.ID(), plugins.ProtectedAPIRoute{
		Path: apiPath, Prefix: true, Handle: p.handleAPI,
	})
	if err != nil {
		return err
	}
	p.routes = append(p.routes, handle)
	if p.source == nil {
		// One raw message in memory per rule at a time.
		p.source = &imapclient.Fetcher{MasterKey: host.MasterKey(), Timeout: time.Minute, BatchSize: 1}
	}
	if p.sender == nil {
		p.sender = &smtpclient.Sender{MasterKey: host.MasterKey(), Timeout: time.Minute}
	}
	base := context.Background()
	if lifecycle, ok := host.(plugins.LifecycleHost); ok && lifecycle.Lifetime() != nil {
		base = lifecycle.Lifetime()
	}
	if p.notices == nil {
		if host, ok := host.(plugins.UserNoticeHost); ok {
			p.notices = host
		}
	}
	p.manager = newRelayManager(base, st, p.source, p.sender)
	p.manager.notices = p.notices
	p.manager.Start()
	return nil
}

func (p *forwardRelayBackend) Stop(plugins.BackendStartHost) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopLocked()
	return nil
}

func (p *forwardRelayBackend) stopLocked() {
	if p.manager != nil {
		p.manager.Stop()
		p.manager = nil
	}
	for _, route := range p.routes {
		route.Unregister()
	}
	p.routes = nil
}

type imapInput struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Security string `json:"security"`
	Username string `json:"username"`
	Password string `json:"password"`
	Mailbox  string `json:"mailbox"`
}

type smtpInput struct {
	Host      string `json:"host"`
	Port      int    `json:"port"`
	Security  string `json:"security"`
	SameLogin *bool  `json:"same_login"`
	Username  string `json:"username"`
	Password  string `json:"password"`
}

type ruleInput struct {
	Name        string    `json:"name"`
	Enabled     *bool     `json:"enabled"`
	IMAP        imapInput `json:"imap"`
	SMTP        smtpInput `json:"smtp"`
	FromName    string    `json:"from_name"`
	FromAddress string    `json:"from_address"`
	ForwardTo   string    `json:"forward_to"`
	// NotifyFailures absent keeps what the rule had; a new rule mails its
	// owner about failures unless told not to.
	NotifyFailures *bool `json:"notify_failures"`
}

type imapView struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Security    string `json:"security"`
	Username    string `json:"username"`
	Mailbox     string `json:"mailbox"`
	HasPassword bool   `json:"has_password"`
}

type smtpView struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	Security    string `json:"security"`
	SameLogin   bool   `json:"same_login"`
	Username    string `json:"username"`
	HasPassword bool   `json:"has_password"`
}

type ruleView struct {
	ID              int64         `json:"id"`
	Name            string        `json:"name"`
	Enabled         bool          `json:"enabled"`
	IMAP            imapView      `json:"imap"`
	SMTP            smtpView      `json:"smtp"`
	FromName        string        `json:"from_name"`
	FromAddress     string        `json:"from_address"`
	ForwardTo       string        `json:"forward_to"`
	State           string        `json:"state"`
	LastError       string        `json:"last_error"`
	LastCheckedAt   int64         `json:"last_checked_at"`
	LastForwardedAt int64         `json:"last_forwarded_at"`
	NextRetryAt     int64         `json:"next_retry_at"`
	ForwardedTotal  int64         `json:"forwarded_total"`
	FailedTotal     int64         `json:"failed_total"`
	NotifyFailures  bool          `json:"notify_failures"`
	Recent          []ledgerEntry `json:"recent"`
}

func (p *forwardRelayBackend) handleAPI(host plugins.APIHost, path string, w http.ResponseWriter, r *http.Request) {
	current, ok := host.RequireAPIAuth(w, r)
	if !ok {
		return
	}
	st, ok := host.Store().(*store.Store)
	if !ok || st == nil {
		host.WriteAPIError(w, http.StatusServiceUnavailable, "forwarding is not available")
		return
	}
	db, err := st.UserDB(r.Context(), current.UserID)
	if err != nil {
		host.ServerError(w, err)
		return
	}
	userID := current.UserID
	rest := strings.Trim(strings.TrimPrefix(path, apiPath), "/")
	parts := strings.Split(rest, "/")
	switch {
	case rest == "rules" && r.Method == http.MethodGet:
		p.apiList(host, db, userID, w, r)
	case rest == "rules" && r.Method == http.MethodPost:
		p.apiSave(host, db, userID, 0, w, r)
	case len(parts) >= 2 && parts[0] == "rules":
		id, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || id <= 0 {
			host.WriteAPIError(w, http.StatusBadRequest, "invalid rule id")
			return
		}
		p.apiRule(host, db, userID, id, parts[2:], w, r)
	default:
		host.WriteAPIError(w, http.StatusNotFound, "forwarding route not found")
	}
}

func (p *forwardRelayBackend) apiList(host plugins.APIHost, db *sql.DB, userID int64, w http.ResponseWriter, r *http.Request) {
	items, err := listRules(r.Context(), db, userID, false)
	if err != nil {
		host.ServerError(w, err)
		return
	}
	views := make([]ruleView, 0, len(items))
	for _, item := range items {
		view, err := presentRule(r.Context(), db, item, 10)
		if err != nil {
			host.ServerError(w, err)
			return
		}
		views = append(views, view)
	}
	host.WriteJSON(w, map[string]any{"rules": views})
}

func (p *forwardRelayBackend) apiRule(host plugins.APIHost, db *sql.DB, userID, id int64, action []string, w http.ResponseWriter, r *http.Request) {
	switch {
	case len(action) == 0 && r.Method == http.MethodPut:
		p.apiSave(host, db, userID, id, w, r)
	case len(action) == 0 && r.Method == http.MethodDelete:
		if !host.VerifyCSRF(w, r) {
			return
		}
		err := p.mutateRule(userID, id, func() error { return deleteRule(r.Context(), db, userID, id) })
		if err != nil {
			writeScopedError(host, w, err)
			return
		}
		host.WriteJSON(w, map[string]any{"ok": true})
	case len(action) == 1 && action[0] == "enabled" && r.Method == http.MethodPost:
		if !host.VerifyCSRF(w, r) {
			return
		}
		var in struct {
			Enabled bool `json:"enabled"`
		}
		if !host.DecodeJSON(w, r, &in) {
			return
		}
		err := p.mutateRule(userID, id, func() error { return setRuleEnabled(r.Context(), db, userID, id, in.Enabled) })
		if err != nil {
			writeScopedError(host, w, err)
			return
		}
		p.writeRule(host, db, userID, id, w, r)
	case len(action) == 1 && action[0] == "run" && r.Method == http.MethodPost:
		if !host.VerifyCSRF(w, r) {
			return
		}
		item, err := getRule(r.Context(), db, userID, id)
		if err != nil {
			writeScopedError(host, w, err)
			return
		}
		if !item.Enabled {
			host.WriteAPIError(w, http.StatusConflict, "switch this rule on before checking for mail")
			return
		}
		if manager := p.currentManager(); manager != nil {
			manager.Trigger(userID, id)
		}
		host.WriteJSON(w, map[string]any{"ok": true, "queued": true})
	case len(action) == 1 && action[0] == "history" && r.Method == http.MethodGet:
		if _, err := getRule(r.Context(), db, userID, id); err != nil {
			writeScopedError(host, w, err)
			return
		}
		entries, err := recentLedger(r.Context(), db, userID, id, 100)
		if err != nil {
			host.ServerError(w, err)
			return
		}
		host.WriteJSON(w, map[string]any{"history": entries})
	default:
		host.WriteAPIError(w, http.StatusNotFound, "forwarding route not found")
	}
}

func (p *forwardRelayBackend) writeRule(host plugins.APIHost, db *sql.DB, userID, id int64, w http.ResponseWriter, r *http.Request) {
	item, err := getRule(r.Context(), db, userID, id)
	if err != nil {
		writeScopedError(host, w, err)
		return
	}
	view, err := presentRule(r.Context(), db, item, 10)
	if err != nil {
		host.ServerError(w, err)
		return
	}
	host.WriteJSON(w, map[string]any{"ok": true, "rule": view})
}

func (p *forwardRelayBackend) apiSave(host plugins.APIHost, db *sql.DB, userID, id int64, w http.ResponseWriter, r *http.Request) {
	if !host.VerifyCSRF(w, r) {
		return
	}
	var in ruleInput
	if !host.DecodeJSON(w, r, &in) {
		return
	}
	var existing *rule
	if id > 0 {
		found, err := getRule(r.Context(), db, userID, id)
		if err != nil {
			writeScopedError(host, w, err)
			return
		}
		existing = &found
	}
	item, err := prepareRule(host.MasterKey(), userID, existing, in)
	if err != nil {
		host.WriteAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	sourceChanged := existing == nil || sourceIdentityChanged(*existing, item)
	// Both logins are tried before anything is saved, so a typo is answered
	// here, by the form, rather than later by a rule that silently retries.
	if sourceChanged || existing.EncryptedPassword != item.EncryptedPassword {
		search, err := p.currentSource().SearchMailboxUIDsSince(r.Context(), imapAccount(item), item.Mailbox, ^uint32(0), time.Time{})
		if err != nil {
			host.WriteAPIError(w, http.StatusUnprocessableEntity, describeIMAPError(err))
			return
		}
		if search.UIDValidity == 0 {
			host.WriteAPIError(w, http.StatusUnprocessableEntity, "The mail server did not report the folder's UIDVALIDITY.")
			return
		}
		if sourceChanged {
			// The rule forwards what arrives from now on. Mail already in the
			// folder is never sent: it may be years of it.
			baseline, err := baselineUID(r.Context(), p.currentSource(), imapAccount(item), item.Mailbox, search)
			if err != nil {
				host.WriteAPIError(w, http.StatusUnprocessableEntity, describeIMAPError(err))
				return
			}
			item.SourceUIDValidity = search.UIDValidity
			item.LastSourceUID = baseline
			item.LastCheckedAt = time.Now().UTC()
		}
	}
	if existing == nil || smtpChanged(*existing, item) {
		if _, err := p.currentSender().Verify(r.Context(), smtpAccount(item)); err != nil {
			host.WriteAPIError(w, http.StatusUnprocessableEntity, describeError(err))
			return
		}
	}
	var saved rule
	persist := func() error {
		var err error
		if existing == nil {
			saved, err = insertRule(r.Context(), db, item)
		} else {
			saved, err = updateRule(r.Context(), db, *existing, item, sourceChanged)
		}
		return err
	}
	if existing == nil {
		err = persist()
	} else {
		err = p.mutateRule(userID, id, persist)
	}
	if err != nil {
		if isUniqueError(err) {
			host.WriteAPIError(w, http.StatusConflict, "a rule already forwards that folder to that address")
			return
		}
		if errors.Is(err, errRuleChanged) {
			host.WriteAPIError(w, http.StatusConflict, "the rule was changed in another window; reload it and save again")
			return
		}
		writeScopedError(host, w, err)
		return
	}
	if manager := p.currentManager(); manager != nil {
		manager.Wake()
	}
	p.writeRule(host, db, userID, saved.ID, w, r)
}

// prepareRule validates the form and builds the row it describes. A password
// left empty keeps the stored one, but only while the login it belongs to is
// unchanged: a password typed for one server must never be sent to another.
func prepareRule(masterKey []byte, userID int64, existing *rule, in ruleInput) (rule, error) {
	item := rule{UserID: userID, Enabled: true, NotifyFailures: true}
	if existing != nil {
		item = *existing
	}
	if in.Enabled != nil {
		item.Enabled = *in.Enabled
	}
	if in.NotifyFailures != nil {
		item.NotifyFailures = *in.NotifyFailures
	}
	item.Name = strings.TrimSpace(in.Name)
	if item.Name == "" {
		return rule{}, errors.New("a name is required")
	}
	if len(item.Name) > 200 {
		return rule{}, errors.New("the name is too long")
	}

	item.IMAPHost = strings.ToLower(strings.TrimSpace(in.IMAP.Host))
	item.IMAPPort = in.IMAP.Port
	if item.IMAPPort == 0 {
		item.IMAPPort = 993
	}
	item.Username = strings.TrimSpace(in.IMAP.Username)
	item.Mailbox = strings.TrimSpace(in.IMAP.Mailbox)
	item.Mailbox = canonicalMailbox(item.Mailbox)
	switch strings.ToLower(strings.TrimSpace(in.IMAP.Security)) {
	case "", "tls", "ssl":
		item.IMAPUseTLS = true
	case "plain", "none":
		item.IMAPUseTLS = false
	case "starttls":
		return rule{}, errors.New("STARTTLS is not supported for the watched mailbox; use SSL/TLS on port 993")
	default:
		return rule{}, errors.New("the mailbox encryption setting is invalid")
	}
	if item.IMAPHost == "" || item.Username == "" {
		return rule{}, errors.New("the mail server and username are required")
	}
	if !validPort(item.IMAPPort) {
		return rule{}, errors.New("the mail server port is invalid")
	}
	if !item.IMAPUseTLS && !isLoopbackHost(item.IMAPHost) {
		return rule{}, errors.New("the mail server must be reached over TLS")
	}
	switch {
	case in.IMAP.Password != "":
		encrypted, err := mmcrypto.EncryptString(masterKey, in.IMAP.Password)
		if err != nil {
			return rule{}, errors.New("the password could not be encrypted")
		}
		item.EncryptedPassword = encrypted
	case existing != nil && !imapLoginChanged(*existing, item):
	default:
		return rule{}, errors.New("the mailbox password is required")
	}

	item.SMTPHost = strings.ToLower(strings.TrimSpace(in.SMTP.Host))
	if item.SMTPHost == "" {
		item.SMTPHost = item.IMAPHost
	}
	security := strings.ToLower(strings.TrimSpace(in.SMTP.Security))
	item.SMTPPort = in.SMTP.Port
	switch security {
	case "", "tls", "ssl":
		item.SMTPUseTLS = true
		if item.SMTPPort == 0 {
			item.SMTPPort = 465
		}
		if item.SMTPPort != 465 {
			return rule{}, errors.New("SSL/TLS sending uses port 465; choose STARTTLS for another port")
		}
	case "starttls":
		item.SMTPUseTLS = true
		if item.SMTPPort == 0 {
			item.SMTPPort = 587
		}
		if item.SMTPPort == 465 {
			return rule{}, errors.New("port 465 is SSL/TLS, not STARTTLS")
		}
	case "plain", "none":
		item.SMTPUseTLS = false
		if item.SMTPPort == 0 {
			item.SMTPPort = 25
		}
	default:
		return rule{}, errors.New("the sending encryption setting is invalid")
	}
	if !validPort(item.SMTPPort) {
		return rule{}, errors.New("the sending port is invalid")
	}
	if !item.SMTPUseTLS && !isLoopbackHost(item.SMTPHost) {
		return rule{}, errors.New("the outgoing server must be reached over TLS")
	}
	sameLogin := in.SMTP.SameLogin == nil || *in.SMTP.SameLogin
	if sameLogin {
		// The stored mailbox password goes only where it went before: to the
		// mailbox's own server, or to the outgoing server it was already
		// sent to. Pointing a saved rule at any other host would hand that
		// host the password without the reader having typed it again.
		if in.IMAP.Password == "" && existing != nil && !strings.EqualFold(item.SMTPHost, item.IMAPHost) &&
			(existing.SMTPUsername != "" || !strings.EqualFold(existing.SMTPHost, item.SMTPHost) || existing.SMTPPort != item.SMTPPort) {
			return rule{}, errors.New("enter the mailbox password again to send it to another outgoing server")
		}
		item.SMTPUsername = ""
		item.EncryptedSMTPPassword = ""
	} else {
		previousUser := ""
		if existing != nil {
			previousUser = existing.SMTPUsername
		}
		item.SMTPUsername = strings.TrimSpace(in.SMTP.Username)
		if item.SMTPUsername == "" {
			return rule{}, errors.New("the sending username is required")
		}
		switch {
		case in.SMTP.Password != "":
			encrypted, err := mmcrypto.EncryptString(masterKey, in.SMTP.Password)
			if err != nil {
				return rule{}, errors.New("the password could not be encrypted")
			}
			item.EncryptedSMTPPassword = encrypted
		case existing != nil && existing.EncryptedSMTPPassword != "" && previousUser == item.SMTPUsername &&
			strings.EqualFold(existing.SMTPHost, item.SMTPHost) && existing.SMTPPort == item.SMTPPort:
			item.EncryptedSMTPPassword = existing.EncryptedSMTPPassword
		default:
			return rule{}, errors.New("the sending password is required")
		}
	}

	from, err := mail.ParseAddress(strings.TrimSpace(in.FromAddress))
	if err != nil || from.Name != "" || !strings.Contains(from.Address, "@") {
		return rule{}, errors.New("the sender address is not a valid email address")
	}
	item.FromAddress = from.Address
	item.FromName = strings.TrimSpace(in.FromName)
	if strings.ContainsAny(item.FromName, "\r\n") || len(item.FromName) > 200 {
		return rule{}, errors.New("the sender name is invalid")
	}
	recipients, err := mail.ParseAddressList(strings.TrimSpace(in.ForwardTo))
	if err != nil || len(recipients) == 0 {
		return rule{}, errors.New("enter at least one valid address to forward to")
	}
	if len(recipients) > maxRecipient {
		return rule{}, fmt.Errorf("a rule forwards to at most %d addresses", maxRecipient)
	}
	// One spelling per set of recipients, so the same addresses in another
	// order or case are the same rule to the uniqueness check.
	seen := make(map[string]bool, len(recipients))
	addresses := make([]string, 0, len(recipients))
	for _, recipient := range recipients {
		// A domain is case-insensitive; a local part is the receiving
		// server's to interpret, so it is kept as written.
		address := recipient.Address
		if at := strings.LastIndex(address, "@"); at >= 0 {
			address = address[:at] + strings.ToLower(address[at:])
		}
		if seen[address] {
			continue
		}
		seen[address] = true
		addresses = append(addresses, address)
	}
	sort.Slice(addresses, func(i, j int) bool {
		a, b := strings.ToLower(addresses[i]), strings.ToLower(addresses[j])
		if a != b {
			return a < b
		}
		return addresses[i] < addresses[j]
	})
	item.ForwardTo = strings.Join(addresses, ", ")

	if item.RelayToken == "" {
		token, err := newRelayToken()
		if err != nil {
			return rule{}, err
		}
		item.RelayToken = token
	}
	return item, nil
}

func presentRule(ctx context.Context, db *sql.DB, item rule, recent int) (ruleView, error) {
	view := ruleView{
		ID: item.ID, Name: item.Name, Enabled: item.Enabled,
		IMAP: imapView{Host: item.IMAPHost, Port: item.IMAPPort, Security: imapSecurity(item.IMAPUseTLS),
			Username: item.Username, Mailbox: item.Mailbox, HasPassword: item.EncryptedPassword != ""},
		SMTP: smtpView{Host: item.SMTPHost, Port: item.SMTPPort, Security: smtpSecurity(item.SMTPUseTLS, item.SMTPPort),
			SameLogin: item.SMTPUsername == "", Username: item.SMTPUsername,
			HasPassword: item.EncryptedSMTPPassword != ""},
		FromName: item.FromName, FromAddress: item.FromAddress, ForwardTo: item.ForwardTo,
		State: item.State, LastError: item.LastError,
		LastCheckedAt: unixOrZero(item.LastCheckedAt), LastForwardedAt: unixOrZero(item.LastForwardedAt),
		NextRetryAt: unixOrZero(item.NextRetryAt), ForwardedTotal: item.ForwardedTotal, FailedTotal: item.FailedTotal,
		NotifyFailures: item.NotifyFailures,
	}
	entries, err := recentLedger(ctx, db, item.UserID, item.ID, recent)
	if err != nil {
		return ruleView{}, err
	}
	view.Recent = entries
	return view, nil
}

// sourceIdentityChanged reports a different mailbox: the rule's position and
// ledger then describe a folder it no longer watches.
func sourceIdentityChanged(a, b rule) bool {
	return imapLoginChanged(a, b) || canonicalMailbox(a.Mailbox) != canonicalMailbox(b.Mailbox)
}

// canonicalMailbox spells INBOX, the one folder name IMAP matches in any case,
// one way; every other name is the server's to compare and is kept as given.
func canonicalMailbox(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, "INBOX") {
		return "INBOX"
	}
	return name
}

func imapLoginChanged(a, b rule) bool {
	return !strings.EqualFold(a.IMAPHost, b.IMAPHost) || a.IMAPPort != b.IMAPPort ||
		a.Username != b.Username || a.IMAPUseTLS != b.IMAPUseTLS
}

// smtpChanged reports anything that changes how the rule logs in to send, or
// as whom; the login is then tried again before the rule is saved.
func smtpChanged(a, b rule) bool {
	return !strings.EqualFold(a.SMTPHost, b.SMTPHost) || a.SMTPPort != b.SMTPPort ||
		a.SMTPUseTLS != b.SMTPUseTLS || a.SMTPUsername != b.SMTPUsername ||
		a.EncryptedSMTPPassword != b.EncryptedSMTPPassword ||
		(b.SMTPUsername == "" && (a.Username != b.Username || a.EncryptedPassword != b.EncryptedPassword))
}

func imapSecurity(useTLS bool) string {
	if useTLS {
		return "tls"
	}
	return "plain"
}

func smtpSecurity(useTLS bool, port int) string {
	switch {
	case !useTLS:
		return "plain"
	case port == 465:
		return "tls"
	default:
		return "starttls"
	}
}

func validPort(port int) bool { return port >= 1 && port <= 65535 }

func isLoopbackHost(host string) bool {
	host = strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]"))
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func isUniqueError(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "unique constraint")
}

func writeScopedError(host plugins.APIHost, w http.ResponseWriter, err error) {
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrNotFound) {
		host.WriteAPIError(w, http.StatusNotFound, "rule not found")
		return
	}
	host.ServerError(w, err)
}

func (p *forwardRelayBackend) currentManager() *relayManager {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.manager
}

func (p *forwardRelayBackend) currentSource() mailboxSource {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.source
}

func (p *forwardRelayBackend) currentSender() relaySender {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sender
}

func (p *forwardRelayBackend) mutateRule(userID, ruleID int64, mutate func() error) error {
	if manager := p.currentManager(); manager != nil {
		return manager.MutateRule(userID, ruleID, mutate)
	}
	return mutate()
}
