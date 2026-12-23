// File overview: Direct HTTP calls against Google's People API. It speaks only
// in People resources; turning those into Rolltop contacts is person.go's job,
// and deciding what to do with them is sync.go's. Access tokens must never
// reach a log line from here.

package googlepeople

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// DefaultBaseURL is Google's People API host. It is a field on the client
// rather than a constant in the request builders so a test can point the whole
// package at an httptest server.
const DefaultBaseURL = "https://people.googleapis.com"

// ReadPersonFields is what Rolltop mirrors. Requesting fields the contact model
// has no room for would only enlarge every response.
const ReadPersonFields = "names,nicknames,emailAddresses,phoneNumbers,addresses,organizations,biographies,birthdays,urls,photos,metadata"

// WritePersonFields is the subset Rolltop is allowed to overwrite at Google.
// It deliberately excludes photos and metadata: a write listing a field clears
// it when the payload omits it, and Rolltop has no editor for those.
const WritePersonFields = "names,nicknames,emailAddresses,phoneNumbers,addresses,organizations,biographies,birthdays,urls"

// pageSize is Google's maximum for connections.list. Fewer, larger pages means
// fewer round trips on the initial sync, which is the slow one.
const pageSize = 1000

// maxResponseBytes caps one response. A full page of 1000 people with photos
// URLs and addresses stays far below this; anything larger is a fault.
const maxResponseBytes = 32 << 20

const defaultMaxAttempts = 4

// maxPhotoRedirects bounds the hops of one contact photo.
const maxPhotoRedirects = 5

var (
	// ErrSyncTokenExpired reports that Google has discarded the delta cursor,
	// which it does after roughly a week. The only recovery is a full resync,
	// so it is a named error rather than a generic upstream failure.
	ErrSyncTokenExpired = errors.New("google sync token expired")
	// ErrUnauthorized reports that Google rejected the access token. Refreshing
	// it and retrying once is what the caller should do.
	ErrUnauthorized = errors.New("google rejected the access token")
	// ErrForbidden reports a request the grant does not cover, which in practice
	// means the connection was authorized before the contacts scope existed.
	ErrForbidden = errors.New("google denied the request")
	// ErrConflict reports that the person changed at Google since the etag
	// Rolltop holds. Google is the leading system, so the caller adopts the
	// remote copy rather than forcing the write through.
	ErrConflict = errors.New("google contact changed since it was last read")
	// ErrPrecondition is Google's FAILED_PRECONDITION, which it returns for two
	// unrelated situations -- a stale sync token and a stale etag -- with the
	// same status. Only the caller knows which one it asked for, so each entry
	// point translates this into the error that means something.
	ErrPrecondition = errors.New("google rejected a stale token or etag")
	// ErrNotFound reports a person Google no longer has.
	ErrNotFound = errors.New("google contact not found")
	// ErrUpstream marks any other failure of the call itself, as opposed to a
	// local one.
	ErrUpstream = errors.New("google people request failed")
	// ErrServiceDisabled and ErrScopeInsufficient are the two 403s that need
	// opposite answers, and Google tells them apart only in the machine-readable
	// reason beside the status. An API switched off for the Cloud project behind
	// the OAuth client is not something the account holder can grant their way
	// out of; a missing scope is. Both stay part of ErrForbidden so callers that
	// only care that Google said no keep working.
	ErrServiceDisabled   = fmt.Errorf("%w: the People API is not enabled for this Google Cloud project", ErrForbidden)
	ErrScopeInsufficient = fmt.Errorf("%w: the access token does not carry the contacts scope", ErrForbidden)
)

// Client performs People API calls. Every method takes the access token to use
// rather than a token source: refreshing and retrying is one policy shared with
// IMAP and SMTP, and it lives in googletoken.
type Client struct {
	HTTPClient *http.Client
	// BaseURL is the API host without a trailing slash.
	BaseURL string
	// RetryDelay maps a zero-based attempt number to a wait. Tests override it
	// to keep backoff assertions instant.
	RetryDelay func(attempt int) time.Duration
	// PhotoHostAllowed decides which hosts a contact photo may be fetched from.
	// It is a field for the same reason BaseURL is: a test serves its fixtures
	// from localhost, and production must not.
	PhotoHostAllowed func(host string) bool
}

// NewClient builds a client with Rolltop's default timeout and backoff.
func NewClient() *Client {
	return &Client{
		HTTPClient: &http.Client{Timeout: 60 * time.Second},
		BaseURL:    DefaultBaseURL,
		RetryDelay: func(attempt int) time.Duration {
			return time.Duration(1<<attempt) * 500 * time.Millisecond
		},
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return http.DefaultClient
}

func (c *Client) baseURL() string {
	if strings.TrimSpace(c.BaseURL) == "" {
		return DefaultBaseURL
	}
	return strings.TrimRight(c.BaseURL, "/")
}

func (c *Client) photoHostAllowed(host string) bool {
	if c.PhotoHostAllowed != nil {
		return c.PhotoHostAllowed(host)
	}
	return isGooglePhotoHost(host)
}

func (c *Client) retryDelay(attempt int) time.Duration {
	if c.RetryDelay != nil {
		return c.RetryDelay(attempt)
	}
	return time.Duration(1<<attempt) * 500 * time.Millisecond
}

// ConnectionsRequest is one page of a contacts read. An empty SyncToken reads
// everything; anything else asks for the changes since that cursor.
type ConnectionsRequest struct {
	SyncToken string
	PageToken string
}

// ConnectionsPage is one response from people/me/connections.
type ConnectionsPage struct {
	People []Person `json:"connections"`
	// NextPageToken is empty on the last page.
	NextPageToken string `json:"nextPageToken"`
	// NextSyncToken arrives on the last page, and only because every request
	// this client makes asks for one.
	NextSyncToken string `json:"nextSyncToken"`
	TotalItems    int    `json:"totalItems"`
}

// ListConnections reads one page of the authenticated account's contacts.
func (c *Client) ListConnections(ctx context.Context, accessToken string, req ConnectionsRequest) (ConnectionsPage, error) {
	query := url.Values{}
	query.Set("personFields", ReadPersonFields)
	query.Set("pageSize", strconv.Itoa(pageSize))
	// Always asked for, including on a delta. Google only returns a
	// nextSyncToken when the request asks for one, so leaving it off an
	// incremental read would answer without a cursor and turn every second poll
	// into a full read of the whole address book.
	query.Set("requestSyncToken", "true")
	// A request carrying a sync token gets the delta, in which removed people
	// arrive as entries flagged metadata.deleted rather than being omitted.
	if token := strings.TrimSpace(req.SyncToken); token != "" {
		query.Set("syncToken", token)
	}
	if token := strings.TrimSpace(req.PageToken); token != "" {
		query.Set("pageToken", token)
	}
	target := c.baseURL() + "/v1/people/me/connections?" + query.Encode()
	body, err := c.do(ctx, accessToken, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	})
	if errors.Is(err, ErrPrecondition) {
		// On a read the only precondition is the sync token, and reporting it
		// as anything else would strand the connection on a cursor it can never
		// use again.
		err = ErrSyncTokenExpired
	}
	if err != nil {
		return ConnectionsPage{}, err
	}
	var page ConnectionsPage
	if err := json.Unmarshal(body, &page); err != nil {
		return ConnectionsPage{}, fmt.Errorf("%w: decode connections: %v", ErrUpstream, err)
	}
	return page, nil
}

// CreateContact adds a person to the account's own contacts.
func (c *Client) CreateContact(ctx context.Context, accessToken string, person Person) (Person, error) {
	query := url.Values{"personFields": []string{ReadPersonFields}}
	target := c.baseURL() + "/v1/people:createContact?" + query.Encode()
	return c.writePerson(ctx, accessToken, http.MethodPost, target, person)
}

// UpdateContact overwrites the writable fields of one person. The person's
// ETag is required by Google and is what makes a concurrent remote edit fail
// loudly instead of being silently overwritten.
func (c *Client) UpdateContact(ctx context.Context, accessToken string, person Person) (Person, error) {
	resource := strings.TrimSpace(person.ResourceName)
	if resource == "" {
		return Person{}, fmt.Errorf("%w: update needs a resource name", ErrUpstream)
	}
	if strings.TrimSpace(person.ETag) == "" {
		return Person{}, fmt.Errorf("%w: update needs an etag", ErrConflict)
	}
	query := url.Values{
		"updatePersonFields": []string{WritePersonFields},
		"personFields":       []string{ReadPersonFields},
	}
	target := c.baseURL() + "/v1/" + resource + ":updateContact?" + query.Encode()
	updated, err := c.writePerson(ctx, accessToken, http.MethodPatch, target, person)
	if errors.Is(err, ErrPrecondition) {
		// On a write the only precondition is the etag, so this is a person
		// somebody else changed in the meantime.
		return Person{}, ErrConflict
	}
	return updated, err
}

// GetPerson reads one contact. It is what resolves a conflict: Google is the
// leading system, so a rejected write is answered by adopting its version.
func (c *Client) GetPerson(ctx context.Context, accessToken, resourceName string) (Person, error) {
	resource := strings.TrimSpace(resourceName)
	if resource == "" {
		return Person{}, fmt.Errorf("%w: read needs a resource name", ErrUpstream)
	}
	query := url.Values{"personFields": []string{ReadPersonFields}}
	target := c.baseURL() + "/v1/" + resource + "?" + query.Encode()
	body, err := c.do(ctx, accessToken, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	})
	if err != nil {
		return Person{}, err
	}
	var person Person
	if err := json.Unmarshal(body, &person); err != nil {
		return Person{}, fmt.Errorf("%w: decode person: %v", ErrUpstream, err)
	}
	return person, nil
}

// DeleteContact removes a person from the account's contacts. A person Google
// no longer has is the desired end state, so it is reported as success.
func (c *Client) DeleteContact(ctx context.Context, accessToken, resourceName string) error {
	resource := strings.TrimSpace(resourceName)
	if resource == "" {
		return fmt.Errorf("%w: delete needs a resource name", ErrUpstream)
	}
	target := c.baseURL() + "/v1/" + resource + ":deleteContact"
	_, err := c.do(ctx, accessToken, func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodDelete, target, nil)
	})
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// FetchPhoto downloads a contact photo. The URL comes from the person payload
// and is served from Google's static hosts, which take no OAuth token; sending
// one there would leak it to a host that never needed it.
func (c *Client) FetchPhoto(ctx context.Context, photoURL string) ([]byte, error) {
	parsed, err := url.Parse(strings.TrimSpace(photoURL))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return nil, fmt.Errorf("%w: unusable photo URL", ErrUpstream)
	}
	if !c.photoHostAllowed(parsed.Host) {
		// The URL is read out of an API response, so this is not expected to
		// trigger. Pinning the host anyway removes the ability to make this
		// server issue a request anywhere at all, which is worth more than the
		// avatar it could cost.
		return nil, fmt.Errorf("%w: photo URL is not a Google host", ErrUpstream)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return nil, err
	}
	// A redirect is held to the same hosts, or the pin above only covers the
	// first request.
	client := *c.httpClient()
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= maxPhotoRedirects || next.URL.Scheme != "https" || !c.photoHostAllowed(next.URL.Host) {
			return errors.New("photo redirected away from Google")
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUpstream, transportError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: photo HTTP %d", ErrUpstream, resp.StatusCode)
	}
	// One byte past the limit, so an oversized photo is recognizable as such.
	// Reading exactly the limit would hand back a truncated image that looks
	// like a complete one and gets stored as a corrupt icon.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPhotoBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUpstream, err)
	}
	if len(data) > maxPhotoBytes {
		return nil, fmt.Errorf("%w: photo larger than %d bytes", ErrUpstream, maxPhotoBytes)
	}
	return data, nil
}

func (c *Client) writePerson(ctx context.Context, accessToken, method, target string, person Person) (Person, error) {
	payload, err := json.Marshal(person)
	if err != nil {
		return Person{}, err
	}
	body, err := c.do(ctx, accessToken, func() (*http.Request, error) {
		req, reqErr := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
		if reqErr != nil {
			return nil, reqErr
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil
	})
	if err != nil {
		return Person{}, err
	}
	var out Person
	if err := json.Unmarshal(body, &out); err != nil {
		return Person{}, fmt.Errorf("%w: decode person: %v", ErrUpstream, err)
	}
	return out, nil
}

// do runs a request with backoff on rate limits and transient server errors.
// The request is rebuilt per attempt because its body is consumed each time.
func (c *Client) do(ctx context.Context, accessToken string, build func() (*http.Request, error)) ([]byte, error) {
	if strings.TrimSpace(accessToken) == "" {
		return nil, fmt.Errorf("%w: no access token", ErrUnauthorized)
	}
	var lastErr error
	for attempt := 0; attempt < defaultMaxAttempts; attempt++ {
		if attempt > 0 {
			if err := sleepContext(ctx, c.retryDelay(attempt-1)); err != nil {
				return nil, err
			}
		}
		body, retryable, err := c.attempt(accessToken, build)
		if err == nil {
			return body, nil
		}
		if !retryable {
			return nil, err
		}
		lastErr = err
	}
	return nil, fmt.Errorf("%w after %d attempts: %w", ErrUpstream, defaultMaxAttempts, lastErr)
}

// transportError drops the address from a failed call: it carries the sync
// cursor or names a person, and this error reaches the log.
func transportError(err error) error {
	var failed *url.Error
	if errors.As(err, &failed) {
		return failed.Err
	}
	return err
}

func (c *Client) attempt(accessToken string, build func() (*http.Request, error)) (body []byte, retryable bool, err error) {
	req, err := build()
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	// A POST creates a contact, so it is only sent again when Google said it
	// did not process it: a lost connection or a server error may have let the
	// first one land.
	idempotent := req.Method != http.MethodPost
	resp, err := c.httpClient().Do(req)
	if err != nil {
		if ctxErr := req.Context().Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		return nil, idempotent, fmt.Errorf("%w: %v", ErrUpstream, transportError(err))
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, idempotent, fmt.Errorf("%w: %v", ErrUpstream, readErr)
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return body, false, nil
	}
	retry := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable ||
		(idempotent && resp.StatusCode >= http.StatusInternalServerError)
	return nil, retry, statusError(resp.StatusCode, body)
}

// statusError classifies a failed response. Only the reason is kept: an error
// body from Google echoes the request, which for a write is the contact's own
// data, and that has no business in an operator log.
func statusError(status int, body []byte) error {
	var payload struct {
		Error struct {
			Status  string `json:"status"`
			Message string `json:"message"`
			// Details carries the reason that separates one PERMISSION_DENIED
			// from another. The status alone cannot: a disabled API and a
			// token short of a scope both report PERMISSION_DENIED.
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &payload)
	// The status is what every other branch classifies on, so the detail reason
	// stays beside it rather than replacing it: FAILED_PRECONDITION arrives with
	// a detail of its own, and a stale sync token read as a plain upstream
	// failure would leave the connection on a cursor Google has discarded.
	reason := strings.TrimSpace(payload.Error.Status)
	detailReason := ""
	for _, detail := range payload.Error.Details {
		if trimmed := strings.TrimSpace(detail.Reason); trimmed != "" {
			detailReason = trimmed
			break
		}
	}
	switch status {
	case http.StatusGone:
		return fmt.Errorf("%w", ErrSyncTokenExpired)
	case http.StatusUnauthorized:
		return fmt.Errorf("%w", ErrUnauthorized)
	case http.StatusForbidden:
		switch detailReason {
		case "SERVICE_DISABLED", "accessNotConfigured":
			return fmt.Errorf("%w", ErrServiceDisabled)
		case "ACCESS_TOKEN_SCOPE_INSUFFICIENT", "insufficientPermissions":
			return fmt.Errorf("%w", ErrScopeInsufficient)
		}
		if detailReason != "" {
			return fmt.Errorf("%w: %s", ErrForbidden, detailReason)
		}
		return fmt.Errorf("%w: %s", ErrForbidden, orUnknown(reason))
	case http.StatusNotFound:
		return fmt.Errorf("%w", ErrNotFound)
	case http.StatusConflict, http.StatusPreconditionFailed:
		return fmt.Errorf("%w", ErrConflict)
	case http.StatusBadRequest:
		if reason == "FAILED_PRECONDITION" {
			return fmt.Errorf("%w", ErrPrecondition)
		}
		return fmt.Errorf("%w: HTTP 400 %s", ErrUpstream, orUnknown(reason))
	}
	return fmt.Errorf("%w: HTTP %d %s", ErrUpstream, status, orUnknown(reason))
}

// googlePhotoHosts are the domains contact photos are served from. Matching is
// on the registrable suffix because the subdomain varies per shard (lh3, lh4).
var googlePhotoHosts = []string{"googleusercontent.com", "google.com"}

func isGooglePhotoHost(host string) bool {
	host = strings.ToLower(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	for _, suffix := range googlePhotoHosts {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

func orUnknown(reason string) string {
	if reason == "" {
		return "unspecified"
	}
	return reason
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
