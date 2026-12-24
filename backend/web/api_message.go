// File overview: Message detail, attachment, remote image, unsubscribe, and metadata API handlers.

package web

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"rolltop/backend/logging"
	"rolltop/backend/mailparse"
	"rolltop/backend/plugins"
	"rolltop/backend/search"
	"rolltop/backend/store"
)

// apiMessagePath is the subrouter for /api/messages/:id. It keeps per-message
// actions in one place while each action still performs auth, CSRF, and user-scoped
// store checks independently.
func (s *Server) apiMessagePath(w http.ResponseWriter, r *http.Request, rest string) {
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	if len(parts) == 1 {
		s.apiMessage(w, r, id)
		return
	}
	if len(parts) == 2 && parts[1] == "prefetch" {
		s.apiMessagePrefetch(w, r, id)
		return
	}
	if len(parts) == 2 && parts[1] == "load-status" {
		s.apiMessageLoadStatus(w, r, id)
		return
	}
	if len(parts) == 2 && parts[1] == "calendar" {
		s.apiMessageCalendar(w, r, id)
		return
	}
	if len(parts) == 3 && parts[1] == "calendar" && parts[2] == "reply" {
		s.apiMessageCalendarReply(w, r, id)
		return
	}
	if len(parts) == 2 && parts[1] == "original" {
		s.apiMessageOriginal(w, r, id)
		return
	}
	if len(parts) == 2 && parts[1] == "search-explanation" {
		s.apiMessageSearchExplanation(w, r, id)
		return
	}
	if len(parts) == 2 && parts[1] == "move" {
		s.answerOnce(w, r, func(w http.ResponseWriter, r *http.Request) { s.apiMoveMessage(w, r, id) })
		return
	}
	if len(parts) == 2 && parts[1] == "star" {
		s.apiSetMessageStarred(w, r, id)
		return
	}
	if len(parts) == 2 && parts[1] == "snooze" {
		s.answerOnce(w, r, func(w http.ResponseWriter, r *http.Request) { s.apiMessageSnooze(w, r, id) })
		return
	}
	if len(parts) == 2 && parts[1] == "unsubscribe" {
		if !s.pluginEnabled(r.Context(), plugins.OneClickUnsubscribe) {
			http.NotFound(w, r)
			return
		}
		s.apiOneClickUnsubscribe(w, r, id)
		return
	}
	if len(parts) == 3 && parts[1] == "contacts" && parts[2] == "add-sender" {
		s.apiAddSenderContact(w, r, id)
		return
	}
	if len(parts) == 3 && parts[1] == "images" && parts[2] == "trust" {
		if !s.pluginEnabled(r.Context(), plugins.TrustedImageSources) {
			http.NotFound(w, r)
			return
		}
		s.apiTrustImages(w, r, id)
		return
	}
	http.NotFound(w, r)
}

// apiMessagePrefetch hydrates locally cached display bodies without opening the
// conversation. Unlike apiMessage, it must never mutate read state or queue IMAP flags.
func (s *Server) apiMessagePrefetch(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	msg, err := s.store.GetMessageEnvelopeForUser(r.Context(), cu.User.ID, id)
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	thread, err := s.store.ListThreadMessagesForUser(r.Context(), cu.User.ID, msg)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// Only what the thread will draw is worth hydrating. A second copy of a mail
	// is hidden behind the first, and its body may cost a fetch of its own from
	// another account's server.
	collapse, err := s.store.CollapseThreadCopies(r.Context(), cu.User.ID, msg, thread)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	for _, threadMsg := range collapse.Messages {
		s.displayBodiesForMessage(r.Context(), cu.User.ID, threadMsg)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, map[string]any{"ok": true, "message_id": id, "thread_messages": len(collapse.Messages)})
}

// apiMessage returns the full thread around one message. threadViewsForMessage may
// hydrate pruned bodies from local blobs or IMAP before this method serializes the
// render-ready body docs for React.
func (s *Server) apiMessage(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	timing := newSearchTiming()
	stop := timing.measure(&timing.filter)
	msg, err := s.store.GetMessageEnvelopeForUser(r.Context(), cu.User.ID, id)
	stop()
	if store.IsNotFound(err) {
		// Named rather than answered with a bare 404, because the reader's view
		// acts on it: a row that opens to nothing is a row no list should still
		// be drawing, and it is filed away so it stops appearing. Only Rolltop
		// having looked may say that.
		writeMessageGone(w)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	stop = timing.measure(&timing.hydrate)
	// peek=1 is the offline store warming a copy it may never show; it reads
	// the thread without opening it, so nothing is marked read.
	peek := r.URL.Query().Get("peek") == "1"
	views, msg, err := s.threadViewsForMessagePeek(r.Context(), cu, msg, r.URL.Query().Get("images") == "1", r.URL.Query().Get("q"), timing, peek)
	stop()
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	stop = timing.measure(&timing.render)
	thread := s.apiThreadMessagesTimed(r.Context(), cu.User.ID, views, timing)
	stop()
	timing.seeds = len(views)
	// Identity choices may need a contended SQLite read while a mirror is
	// writing. They are only needed after the user presses Reply/Forward, where
	// /api/compose already loads the complete, security-aware choices. Keep that
	// optional compose work out of the message-open critical path.
	snoozedUntil := ""
	if snooze, snoozeErr := s.store.MessageSnoozeForUser(r.Context(), cu.User.ID, msg.ID); snoozeErr == nil {
		if snooze.SnoozedUntil.After(time.Now()) {
			snoozedUntil = timeString(snooze.SnoozedUntil)
		} else if !peek {
			// Opening mail that has come back from a snooze is what settles
			// the return: the snooze row and its reminder go. A peek is not
			// an open, and the newest page it warms is headed by exactly this
			// mail, so it leaves both where the reader will find them.
			acknowledged, ackErr := s.store.AcknowledgeDueSnoozeForUser(r.Context(), cu.User.ID, msg.ID, time.Now().UTC())
			if ackErr != nil {
				s.serverError(w, r, ackErr)
				return
			}
			if acknowledged {
				s.notifySnoozeStateChanged(cu.User.ID)
			}
		}
	} else if !errors.Is(snoozeErr, sql.ErrNoRows) {
		s.serverError(w, r, snoozeErr)
		return
	}
	writeMessageTimingHeaders(w, timing)
	writeJSONCached(w, r, map[string]any{
		"message":         apiMessageFromRecord(msg, msg.BodyText),
		"thread":          thread,
		"compose_from":    "",
		"from_identities": []apiComposeIdentity{},
		"mailbox_id":      msg.MailboxID,
		"raw_blob_url":    fmt.Sprintf("/blobs/%d", msg.BlobID),
		"conversation":    len(views),
		"snoozed_until":   snoozedUntil,
		"showing_images":  r.URL.Query().Get("images") == "1",
	})
}

type apiMessageOriginalSource struct {
	Filename string `json:"filename"`
	Source   string `json:"source"`
}

// apiMessageOriginal returns raw RFC822 source for one user-owned message. The
// browser requests this from the message action menu and security opener because raw
// messages can be large when they include attachments.
func (s *Server) apiMessageOriginal(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	msg, err := s.store.GetMessageForUser(r.Context(), cu.User.ID, id)
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	raw, err := s.rawMessageBytes(r.Context(), cu.User.ID, msg)
	if err != nil {
		writeAPIError(w, http.StatusGone, "original message source is not available")
		return
	}
	writeJSON(w, apiMessageOriginalSource{
		Filename: rawMessageFilename(msg),
		Source:   strings.ToValidUTF8(string(raw), "\uFFFD"),
	})
}

func rawMessageFilename(msg store.MessageRecord) string {
	name := strings.TrimSpace(msg.Subject)
	if name == "" {
		name = fmt.Sprintf("message-%d", msg.ID)
	}
	name = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return '-'
		default:
			return r
		}
	}, name)
	name = strings.TrimSpace(name)
	if name == "" {
		name = fmt.Sprintf("message-%d", msg.ID)
	}
	return name + ".eml"
}

type apiSearchFieldMatch struct {
	Field string   `json:"field"`
	Terms []string `json:"terms"`
}

type apiSearchTermContribution struct {
	Field         string  `json:"field"`
	Section       string  `json:"section"`
	Term          string  `json:"term"`
	QueryTerm     string  `json:"query_term"`
	Score         float64 `json:"score"`
	TermFrequency float64 `json:"term_frequency,omitempty"`
	FieldNorm     float64 `json:"field_norm,omitempty"`
	IDF           float64 `json:"idf,omitempty"`
	QueryWeight   float64 `json:"query_weight,omitempty"`
	Boost         float64 `json:"boost,omitempty"`
	QueryNorm     float64 `json:"query_norm,omitempty"`
}

type apiSearchBoost struct {
	Kind        string  `json:"kind"`
	Label       string  `json:"label"`
	Description string  `json:"description"`
	Value       string  `json:"value,omitempty"`
	Boost       float64 `json:"boost,omitempty"`
}

type apiScoreExplanation struct {
	Value    float64                `json:"value"`
	Message  string                 `json:"message"`
	Children []*apiScoreExplanation `json:"children,omitempty"`
}

// apiMessageSearchExplanation is intentionally on-demand. It re-runs the active
// search against one user-owned message with Bleve explanations enabled, then adds
// Rolltop-level labels for ranking boosts that are otherwise hard to interpret
// from the raw scorer tree.
func (s *Server) apiMessageSearchExplanation(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if s.search == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "search is not configured")
		return
	}
	msg, err := s.store.GetMessageForUser(r.Context(), cu.User.ID, id)
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	rawQuery := strings.TrimSpace(r.URL.Query().Get("q"))
	if rawQuery == "" {
		writeAPIError(w, http.StatusBadRequest, "search query is required")
		return
	}
	query, _ := stripStarSearchOperators(rawQuery)
	cleanQuery, mailboxFilter, err := s.searchMailboxFilter(r.Context(), cu.User.ID, query)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	query = strings.TrimSpace(cleanQuery)
	if query == "" {
		writeAPIError(w, http.StatusBadRequest, "search query has no explainable text")
		return
	}
	exactHitID, _ := strconv.ParseInt(strings.TrimSpace(r.URL.Query().Get("hit")), 10, 64)
	threadMessages, err := s.store.ListThreadMessagesForUser(r.Context(), cu.User.ID, msg)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	candidateIDs := make([]int64, 0, len(threadMessages)+2)
	candidateMessages := make([]store.MessageRecord, 0, len(threadMessages)+2)
	messagesByID := map[int64]store.MessageRecord{}
	seenCandidates := map[int64]bool{}
	appendCandidate := func(candidate store.MessageRecord) {
		if candidate.ID == 0 || seenCandidates[candidate.ID] || !mailboxFilter.matches(candidate) {
			return
		}
		seenCandidates[candidate.ID] = true
		candidateIDs = append(candidateIDs, candidate.ID)
		candidateMessages = append(candidateMessages, candidate)
		messagesByID[candidate.ID] = candidate
	}

	// Prefer explaining the message whose menu the user opened. The optional hit
	// parameter is only a fallback that ties a conversation view back to the exact
	// Bleve result row that opened it.
	appendCandidate(msg)
	if exactHitID > 0 && exactHitID != msg.ID {
		hitMsg, err := s.store.GetMessageForUser(r.Context(), cu.User.ID, exactHitID)
		if err != nil && !store.IsNotFound(err) {
			s.serverError(w, r, err)
			return
		}
		if err == nil {
			appendCandidate(hitMsg)
		}
	}
	for _, threadMsg := range threadMessages {
		appendCandidate(threadMsg)
	}
	if len(candidateIDs) == 0 {
		writeJSON(w, map[string]any{
			"matched": false,
			"query":   query,
			"reason":  "No message in this conversation is inside the search mailbox filter.",
		})
		return
	}
	if _, repairErr := s.ensureSearchDocuments(r.Context(), cu.User.ID, candidateMessages); repairErr != nil {
		s.serverError(w, r, repairErr)
		return
	}
	opts, _ := s.searchExplanationOptions(r.Context(), cu.User, msg)
	var result search.ExplanationResult
	var matched bool
	if seenCandidates[msg.ID] {
		result, matched, err = s.search.ExplainMessageWithOptions(r.Context(), cu.User.ID, msg.ID, query, opts)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	if !matched && exactHitID > 0 && exactHitID != msg.ID && seenCandidates[exactHitID] {
		result, matched, err = s.search.ExplainMessageWithOptions(r.Context(), cu.User.ID, exactHitID, query, opts)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	if !matched {
		result, matched, err = s.search.ExplainMessagesWithOptions(r.Context(), cu.User.ID, candidateIDs, query, opts)
		if err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	if !matched {
		writeJSON(w, map[string]any{
			"matched":      false,
			"query":        query,
			"message_ids":  candidateIDs,
			"requested_id": msg.ID,
			"hit_id":       exactHitID,
			"reason":       "Bleve did not match any checked message for the current query. The local SQLite copy is present, but the query still did not match after a lightweight search-index repair.",
		})
		return
	}
	explainedMsg := messagesByID[result.ID]
	if explainedMsg.ID == 0 {
		explainedMsg = msg
	}
	opts, rankingBoosts := s.searchExplanationOptions(r.Context(), cu.User, explainedMsg)
	writeJSON(w, map[string]any{
		"matched":              true,
		"query":                query,
		"message_id":           result.ID,
		"requested_message_id": msg.ID,
		"score":                result.Score,
		"terms":                result.Terms,
		"query_terms":          result.QueryTerms,
		"fields":               result.Fields,
		"field_matches":        apiSearchFieldMatches(result.FieldMatches),
		"term_contributions":   apiSearchTermContributions(result.TermContributions),
		"boosts":               s.apiSearchBoosts(cu.User, explainedMsg, rankingBoosts, !searchQueryHasDateOperator(query)),
		"raw":                  apiScoreExplanationFromRaw(result.Raw, 0),
	})
}

func (s *Server) searchExplanationOptions(ctx context.Context, user store.User, msg store.MessageRecord) (search.SearchOptions, []apiSearchBoost) {
	opts := s.searchOptionsWithRankingBoosts(ctx, user)
	messageSender := store.SenderIdentity(msg.FromAddr)
	var boosts []apiSearchBoost
	if messageSender == "" {
		return opts, boosts
	}
	if opts.Behavior.SenderBoostScale > 0 {
		if stats, err := s.store.ListReadSenderStatsForUser(ctx, user.ID, 40); err == nil {
			for _, stat := range stats {
				if strings.EqualFold(stat.Sender, messageSender) {
					boosts = append(boosts, apiSearchBoost{
						Kind:        "sender",
						Label:       "Familiar sender",
						Description: fmt.Sprintf("%d of %d messages from this sender are read.", stat.ReadCount, stat.TotalCount),
						Value:       fmt.Sprintf("%s sender history", searchSenderHistoryWeightForUser(user)),
						Boost:       s.search.SenderRankNudge(stat.Boost * opts.Behavior.SenderBoostScale),
					})
					break
				}
			}
		}
	}
	if opts.Behavior.ContactBoostScale > 0 {
		if contact, err := s.store.GetContactByEmailForUser(ctx, user.ID, messageSender); err == nil && !contact.IsMe {
			label := strings.TrimSpace(contact.DisplayName)
			if label == "" {
				label = messageSender
			}
			boosts = append(boosts, apiSearchBoost{
				Kind:        "contacts",
				Label:       "In contacts",
				Description: fmt.Sprintf("Sender is in your contacts as %s.", label),
				Value:       fmt.Sprintf("%s contact boost", searchContactBoostWeightForUser(user)),
				Boost:       s.search.SenderRankNudge(opts.Behavior.ContactBoostScale),
			})
		}
	}
	return opts, boosts
}

func apiSearchFieldMatches(matches []search.FieldTermMatch) []apiSearchFieldMatch {
	out := make([]apiSearchFieldMatch, 0, len(matches))
	for _, match := range matches {
		out = append(out, apiSearchFieldMatch{Field: match.Field, Terms: match.Terms})
	}
	return out
}

func apiSearchTermContributions(contributions []search.TermContribution) []apiSearchTermContribution {
	out := make([]apiSearchTermContribution, 0, len(contributions))
	for _, contribution := range contributions {
		out = append(out, apiSearchTermContribution{
			Field:         contribution.Field,
			Section:       apiSearchFieldLabel(contribution.Field),
			Term:          contribution.Term,
			QueryTerm:     contribution.QueryTerm,
			Score:         contribution.Score,
			TermFrequency: contribution.TermFrequency,
			FieldNorm:     contribution.FieldNorm,
			IDF:           contribution.IDF,
			QueryWeight:   contribution.QueryWeight,
			Boost:         contribution.Boost,
			QueryNorm:     contribution.QueryNorm,
		})
	}
	return out
}

func apiSearchFieldLabel(field string) string {
	switch field {
	case "subject", "subject_compound":
		return "Subject"
	case "from", "from_compound", "from_domain":
		return "Sender"
	case "to":
		return "To"
	case "cc":
		return "Cc"
	case "body":
		return "Body"
	case "attachment_names":
		return "Attachment name"
	case "attachment_types":
		return "Attachment type"
	case "attachments":
		return "Attachment text"
	case "compound":
		return "Joined words"
	case "message_id":
		return "Message ID"
	default:
		return strings.ReplaceAll(field, "_", " ")
	}
}

func (s *Server) apiSearchBoosts(user store.User, msg store.MessageRecord, rankingBoosts []apiSearchBoost, includeRecency bool) []apiSearchBoost {
	var out []apiSearchBoost
	if includeRecency {
		if recency := s.apiRecencySearchBoost(user, msg); recency != nil {
			out = append(out, *recency)
		}
	}
	out = append(out, rankingBoosts...)
	return out
}

func searchQueryHasDateOperator(query string) bool {
	for _, token := range strings.Fields(strings.ToLower(query)) {
		token = strings.TrimPrefix(token, "-")
		if strings.HasPrefix(token, "after:") || strings.HasPrefix(token, "before:") || strings.HasPrefix(token, "year:") {
			return true
		}
	}
	return false
}

func (s *Server) apiRecencySearchBoost(user store.User, msg store.MessageRecord) *apiSearchBoost {
	bias := normalizedRecencyBiasForUser(user)
	if bias == "none" {
		return nil
	}
	messageTime := msg.Date
	if messageTime.IsZero() {
		messageTime = msg.InternalDate
	}
	if messageTime.IsZero() {
		return nil
	}
	age := time.Since(messageTime)
	if age < 0 {
		age = 0
	}
	for _, bucket := range recencyExplanationBuckets(bias) {
		if age <= bucket.age {
			label := "Recent mail"
			description := fmt.Sprintf("Message date is within %s; recency profile is %s. This nudge lifts the final rank score but is not required for matching.", bucket.label, bias)
			value := fmt.Sprintf("%s freshness bucket", bucket.label)
			if bucket.boost < 0 {
				label = "Older mail"
				description = fmt.Sprintf("Message date falls in the %s bucket; recency profile is %s. This small penalty helps newer equally relevant mail stay ahead without blocking old exact matches.", bucket.label, bias)
				value = fmt.Sprintf("%s age bucket", bucket.label)
			}
			return &apiSearchBoost{
				Kind:        "recency",
				Label:       label,
				Description: description,
				Value:       value,
				// The number that acted, which is not the number in the bucket
				// table on the backend that multiplies it in.
				Boost: s.search.RecencyRankNudge(bucket.boost),
			}
		}
	}
	return nil
}

func normalizedRecencyBiasForUser(user store.User) string {
	if value := strings.ToLower(strings.TrimSpace(user.SearchRecencyBias)); value != "" {
		switch value {
		case "none", "light", "normal", "strong":
			return value
		}
	}
	switch strings.ToLower(strings.TrimSpace(user.SearchPreset)) {
	case "strict":
		return "light"
	default:
		return "normal"
	}
}

func formatSearchBoostNumber(value float64) string {
	if value == 0 {
		return "0"
	}
	return strconv.FormatFloat(value, 'f', -1, 64)
}

func recencyExplanationBuckets(bias string) []struct {
	age   time.Duration
	label string
	boost float64
} {
	buckets := search.RecencyRankBuckets(bias)
	out := make([]struct {
		age   time.Duration
		label string
		boost float64
	}, 0, len(buckets))
	for _, bucket := range buckets {
		out = append(out, struct {
			age   time.Duration
			label string
			boost float64
		}{age: bucket.Age, label: bucket.Label, boost: bucket.Boost})
	}
	return out
}

func apiScoreExplanationFromRaw(raw *search.ScoreExplanation, depth int) *apiScoreExplanation {
	if raw == nil || depth > 5 {
		return nil
	}
	message := strings.TrimSpace(raw.Message)
	if len([]rune(message)) > 220 {
		message = string([]rune(message)[:220]) + "..."
	}
	out := &apiScoreExplanation{Value: raw.Value, Message: message}
	const maxChildren = 8
	limit := len(raw.Children)
	if limit > maxChildren {
		limit = maxChildren
	}
	for i := 0; i < limit; i++ {
		if child := apiScoreExplanationFromRaw(raw.Children[i], depth+1); child != nil {
			out.Children = append(out.Children, child)
		}
	}
	if len(raw.Children) > maxChildren {
		out.Children = append(out.Children, &apiScoreExplanation{Message: fmt.Sprintf("%d more scorer nodes omitted", len(raw.Children)-maxChildren)})
	}
	return out
}

// apiMessageLoadStatus is a cheap preflight used by ThreadView to decide whether
// to show the "fetching from IMAP/local blob" dialog before the heavier message
// request finishes.
func (s *Server) apiMessageLoadStatus(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	msg, err := s.store.GetMessageForUser(r.Context(), cu.User.ID, id)
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	threadMessages, err := s.store.ListThreadMessagesForUser(r.Context(), cu.User.ID, msg)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	// The dialog names a number of messages, and the reader counts the ones the
	// thread draws: a mail held twice is fetched once and has to be announced as
	// one.
	collapse, err := s.store.CollapseThreadCopies(r.Context(), cu.User.ID, msg, threadMessages)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	threadMessages = collapse.Messages
	imapFetchCount := 0
	localBlobCount := 0
	indexedCount := 0
	unavailableCount := 0
	for _, threadMsg := range threadMessages {
		switch s.messageDisplayLoadSource(cu.User.ID, threadMsg) {
		case "imap":
			imapFetchCount++
		case "local_blob":
			localBlobCount++
		case "indexed":
			indexedCount++
		default:
			unavailableCount++
		}
	}
	source := "indexed"
	switch {
	case imapFetchCount > 0:
		source = "imap"
	case localBlobCount == len(threadMessages) && localBlobCount > 0:
		source = "local_blob"
	case localBlobCount > 0:
		source = "local"
	case unavailableCount > 0:
		source = "preview"
	}
	writeJSONCached(w, r, map[string]any{
		"conversation":      len(threadMessages),
		"imap_fetch_count":  imapFetchCount,
		"local_blob_count":  localBlobCount,
		"indexed_count":     indexedCount,
		"unavailable_count": unavailableCount,
		"source":            source,
	})
}

// messageDisplayLoadSource classifies the cheapest available source for one
// message body: already indexed HTML, existing blob, IMAP fetch, or preview only.
func (s *Server) messageDisplayLoadSource(userID int64, msg store.MessageRecord) string {
	if strings.TrimSpace(msg.BodyHTML) != "" {
		return "indexed"
	}
	if strings.TrimSpace(msg.BlobPath) != "" && s.blobs != nil {
		f, err := s.blobs.OpenUserBlob(userID, msg.BlobPath)
		if err == nil {
			_ = f.Close()
			return "local_blob"
		}
	}
	if s.syncer != nil {
		return "imap"
	}
	return "preview"
}

// apiMoveMessage moves one message through the syncer and then schedules mailbox
// refreshes so local state catches up with the remote IMAP server.
func (s *Server) apiMoveMessage(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	var in struct {
		MailboxID int64 `json:"mailbox_id"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if s.syncer == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "IMAP sync is not configured")
		return
	}
	ctx, cancel := s.moveRequestContext(r)
	defer cancel()
	dest, err := s.store.GetMailboxForUser(ctx, cu.User.ID, in.MailboxID)
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	messages, err := s.store.ListScopeMessagesByIDsForUser(ctx, cu.User.ID, []int64{id})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if len(messages) == 0 {
		// The id does not resolve to a message this user owns, which bulk-move
		// has answered as success for a while and this path has to answer the
		// same way: a lone move is the drag, swipe or Delete of one message, and
		// the reader asking for it to leave a folder it is not in has got the
		// outcome they asked for. A 404 made that a "Delete failed" toast that
		// also put the row back on the screen - and the row it put back was one
		// no later attempt could ever remove, because every attempt asked the
		// same question about the same missing message.
		writeJSON(w, map[string]any{"ok": true, "moved": 0, "mailbox": dest.Name})
		return
	}
	refreshMailboxes, err := s.moveRefreshMailboxNamesForMessages(ctx, cu.User.ID, messages, dest)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	finishForeground, err := s.beginMailForegroundOperation(ctx, cu.User.ID)
	if err != nil {
		s.moveError(w, r, http.StatusServiceUnavailable, "could not schedule message move", err)
		return
	}
	defer finishForeground()
	if err := s.syncer.MoveMessage(ctx, cu.User.ID, id, in.MailboxID); err != nil {
		if store.IsNotFound(err) {
			// The row went between the lookup above and the move - another tab,
			// or reconciliation reaching the folder. Same answer, same reason.
			writeJSON(w, map[string]any{"ok": true, "moved": 0, "mailbox": dest.Name})
			return
		}
		s.moveError(w, r, http.StatusBadGateway, "could not move message", err)
		return
	}
	s.startMoveRefresh(cu.User.ID, dest.AccountID, refreshMailboxes)
	finishForeground()
	writeJSON(w, map[string]any{"ok": true, "moved": 1, "mailbox": dest.Name})
}

func (s *Server) moveRefreshMailboxNames(ctx context.Context, userID int64, messageIDs []int64, dest store.Mailbox) ([]string, error) {
	messages, err := s.store.ListScopeMessagesByIDsForUser(ctx, userID, messageIDs)
	if err != nil {
		return nil, err
	}
	return s.moveRefreshMailboxNamesForMessages(ctx, userID, messages, dest)
}

// errBulkMoveCrossesAccounts reports a bulk move whose selection spans more
// than one account. A move is an IMAP MOVE within one account's connection;
// unlike copy, there is no cross-account destination for it, and starting the
// walk anyway lets messages from the caller's own account move while every
// other account's messages fail one by one deep inside the run.
var errBulkMoveCrossesAccounts = errors.New("select messages from a single account to move them together")

// errMoveDestinationOtherAccount reports the other way this check fails: one
// account's messages aimed at another account's folder. The selection is sound
// and telling the reader to narrow it describes work they have already done -
// what is wrong is the destination, and that is what the message has to name.
var errMoveDestinationOtherAccount = errors.New("choose a destination folder in the same account as the messages you are moving")

// messagesAccountScope reports whether every message belongs to accountID, so
// a bulk move can be rejected up front rather than partially completing.
// accountID is the destination's, so a mismatch is either of two faults and
// they are distinguished: the selection spans accounts, or it is a single
// account that is not the destination's.
func messagesAccountScope(messages []store.ScopeMessage, accountID int64) error {
	var selected int64
	mismatch := false
	for _, msg := range messages {
		if selected == 0 {
			selected = msg.AccountID
		} else if msg.AccountID != selected {
			return errBulkMoveCrossesAccounts
		}
		if msg.AccountID != accountID {
			mismatch = true
		}
	}
	if mismatch {
		return errMoveDestinationOtherAccount
	}
	return nil
}

func (s *Server) moveRefreshMailboxNamesForMessages(ctx context.Context, userID int64, messages []store.ScopeMessage, dest store.Mailbox) ([]string, error) {
	seen := map[string]bool{}
	names := make([]string, 0, 2)
	add := func(name string) {
		name = strings.TrimSpace(name)
		key := strings.ToLower(name)
		if name == "" || seen[key] {
			return
		}
		seen[key] = true
		names = append(names, name)
	}
	mailboxes := map[int64]store.Mailbox{}
	for _, msg := range messages {
		if msg.MailboxID == 0 {
			continue
		}
		mb, ok := mailboxes[msg.MailboxID]
		if !ok {
			var err error
			mb, err = s.store.GetMailboxForUser(ctx, userID, msg.MailboxID)
			if store.IsNotFound(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			mailboxes[msg.MailboxID] = mb
		}
		add(mb.Name)
	}
	add(dest.Name)
	return names, nil
}

// mailForegroundReservationWait bounds how long one mail write waits for the
// tenant's foreground turn. These turns are held for the length of the run they
// start, so a caller behind one does wait by design — a selection larger than
// one request arrives as several, and emptying a Trash folder holds its turn for
// the whole purge. What the bound rules out is the other case: a wait that never
// ends is a browser connection held open on a reservation something else has
// stopped releasing, and that is worth reporting rather than hanging on.
//
// Every mail write that takes a foreground turn from an HTTP handler goes
// through here. Composing keeps its own, shorter budget
// (composeForegroundReservationWait): a reply the reader is waiting on cannot
// stand behind a purge.
const mailForegroundReservationWait = 2 * time.Minute

func (s *Server) beginMailForegroundOperation(ctx context.Context, userID int64) (func(), error) {
	if s.syncRunner == nil {
		return func() {}, nil
	}
	reservationCtx, cancel := context.WithTimeout(ctx, mailForegroundReservationWait)
	defer cancel()
	return s.syncRunner.BeginForegroundOperation(reservationCtx, userID)
}

// moveRequestTimeout bounds a move that outlived the browser that asked for it.
const moveRequestTimeout = 10 * time.Minute

// moveRequestContext is the context a move runs under: the request's values
// without its cancellation. Leaving the app is what commits every delete still
// inside its undo window, and a phone drops the connection in the same moment,
// so a move tied to the connection was abandoned while it waited its turn - or
// halfway through - for mail the reader had already been told was gone. The
// decision was made when it arrived here; only the answer needs the connection.
// A client that lost the answer asks again (answerOnce), and is told what became
// of the first request.
//
// Once nobody is waiting for the answer, a server that stops ends the move: it
// would otherwise hold the shutdown for as long as it takes, and could still be
// working when the database closes. Anybody still connected has the drain to
// finish in, as before.
func (s *Server) moveRequestContext(r *http.Request) (context.Context, context.CancelFunc) {
	return s.detachedRequestContext(r, moveRequestTimeout)
}

// detachedRequestContext is the context of work that outlives the browser that
// asked for it, for at most timeout; see moveRequestContext.
func (s *Server) detachedRequestContext(r *http.Request, timeout time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), timeout)
	stopWatching := context.AfterFunc(r.Context(), func() {
		release := context.AfterFunc(s.Lifetime(), cancel)
		context.AfterFunc(ctx, func() { release() })
	})
	return ctx, func() {
		stopWatching()
		cancel()
	}
}

// moveError answers a move that did not happen. A move is detached from its
// client, so running out of time is the server giving up on mail the reader
// deleted, and often nobody is left to be told: it is logged, where the same
// error on an ordinary request is only a closed tab.
func (s *Server) moveError(w http.ResponseWriter, r *http.Request, status int, message string, err error) {
	if errors.Is(err, context.DeadlineExceeded) || (isClientDisconnect(err) && s.Lifetime().Err() != nil) {
		logging.Errorf("move abandoned %s %s: %s: %v", r.Method, r.URL.Path, message, err)
	}
	s.apiError(w, r, status, message, err)
}

func (s *Server) startMoveRefresh(userID, accountID int64, mailboxes []string) {
	if s.syncRunner == nil {
		return
	}
	// Moves call this while holding the tenant's foreground reservation. The
	// queue path records a deferred refresh without waiting on that same token;
	// release schedules it before another foreground writer can take a turn.
	s.syncRunner.QueueAccountMailboxes(userID, accountID, mailboxes)
}

// apiBulkMoveMessages does small batches inline and large batches as background
// syncer jobs so drag/drop remains responsive for bulk selections.
func (s *Server) apiBulkMoveMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	if s.syncer == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "IMAP sync is not configured")
		return
	}
	var in struct {
		MessageIDs []int64 `json:"message_ids"`
		MailboxID  int64   `json:"mailbox_id"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if len(in.MessageIDs) == 0 || len(in.MessageIDs) > 1000 || in.MailboxID <= 0 {
		writeAPIError(w, http.StatusBadRequest, "select messages and a destination folder")
		return
	}
	ctx, cancel := s.moveRequestContext(r)
	defer cancel()
	dest, err := s.store.GetMailboxForUser(ctx, cu.User.ID, in.MailboxID)
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	messages, err := s.store.ListScopeMessagesByIDsForUser(ctx, cu.User.ID, in.MessageIDs)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if len(messages) == 0 {
		// None of the given ids resolved to a message this user owns — most
		// often a list this tab rendered before another one moved the same mail.
		// Answering here still skips reserving the foreground turn and starting
		// a sync run for a selection with nothing left to move, but it answers
		// success: the messages are not where the caller wanted them moved from,
		// which is the outcome the request asked for. A 404 turned that into a
		// "Move failed" toast that also un-hid the rows the move had already
		// optimistically cleared.
		writeJSON(w, map[string]any{"ok": true, "queued": false, "moved": 0, "mailbox": dest.Name})
		return
	}
	if err := messagesAccountScope(messages, dest.AccountID); err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	refreshMailboxes, err := s.moveRefreshMailboxNamesForMessages(ctx, cu.User.ID, messages, dest)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if len(in.MessageIDs) > 5 {
		finishForeground, err := s.beginMailForegroundOperation(ctx, cu.User.ID)
		if err != nil {
			s.moveError(w, r, http.StatusServiceUnavailable, "could not schedule bulk move", err)
			return
		}
		run, err := s.syncer.StartMoveMessages(ctx, cu.User.ID, in.MessageIDs, in.MailboxID, func() {
			s.startMoveRefresh(cu.User.ID, dest.AccountID, refreshMailboxes)
			finishForeground()
		})
		if err != nil {
			finishForeground()
			if store.IsNotFound(err) {
				http.NotFound(w, r)
				return
			}
			s.moveError(w, r, http.StatusBadGateway, "could not start bulk move", err)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "queued": true, "run_id": run.ID, "mailbox": dest.Name})
		return
	}
	finishForeground, err := s.beginMailForegroundOperation(ctx, cu.User.ID)
	if err != nil {
		s.moveError(w, r, http.StatusServiceUnavailable, "could not schedule bulk move", err)
		return
	}
	defer finishForeground()
	moved, err := s.syncer.MoveMessages(ctx, cu.User.ID, in.MessageIDs, in.MailboxID)
	if err != nil {
		if moved > 0 {
			// The messages ahead of the refused one have left their folder and
			// lost their local rows. Asking again finds nothing left to move for
			// them, so nobody else would fetch them back from the destination.
			s.startMoveRefresh(cu.User.ID, dest.AccountID, refreshMailboxes)
		}
		if store.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		s.moveError(w, r, http.StatusBadGateway, "could not move messages", err)
		return
	}
	s.startMoveRefresh(cu.User.ID, dest.AccountID, refreshMailboxes)
	finishForeground()
	writeJSON(w, map[string]any{"ok": true, "queued": false, "moved": moved, "mailbox": dest.Name})
}

// apiBulkCopyMessages copies messages by appending their raw RFC822 bodies to a
// destination IMAP mailbox. Unlike move, copy may target another account because
// the source message remains untouched and the destination receives a new UID.
func (s *Server) apiBulkCopyMessages(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	if s.syncer == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "IMAP sync is not configured")
		return
	}
	var in struct {
		MessageIDs []int64 `json:"message_ids"`
		MailboxID  int64   `json:"mailbox_id"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if len(in.MessageIDs) == 0 || len(in.MessageIDs) > 1000 || in.MailboxID <= 0 {
		writeAPIError(w, http.StatusBadRequest, "select messages and a destination folder")
		return
	}
	dest, err := s.store.GetMailboxForUser(r.Context(), cu.User.ID, in.MailboxID)
	if store.IsNotFound(err) {
		writeAPIError(w, http.StatusBadRequest, "destination folder is no longer available")
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	refreshDest := func() {
		if s.syncRunner != nil {
			s.syncRunner.QueueAccountMailboxes(cu.User.ID, dest.AccountID, []string{dest.Name})
		}
	}
	if len(in.MessageIDs) > 5 {
		finishForeground, err := s.beginMailForegroundOperation(r.Context(), cu.User.ID)
		if err != nil {
			s.apiError(w, r, http.StatusServiceUnavailable, "could not schedule bulk copy", err)
			return
		}
		run, err := s.syncer.StartCopyMessages(r.Context(), cu.User.ID, in.MessageIDs, in.MailboxID, func() {
			defer finishForeground()
			refreshDest()
		})
		if err != nil {
			finishForeground()
			if store.IsNotFound(err) {
				writeAPIError(w, http.StatusBadRequest, "copy source or destination is no longer available")
				return
			}
			s.apiError(w, r, http.StatusBadGateway, "could not start bulk copy", err)
			return
		}
		writeJSON(w, map[string]any{"ok": true, "queued": true, "run_id": run.ID, "mailbox": dest.Name})
		return
	}
	finishForeground, err := s.beginMailForegroundOperation(r.Context(), cu.User.ID)
	if err != nil {
		s.apiError(w, r, http.StatusServiceUnavailable, "could not schedule bulk copy", err)
		return
	}
	defer finishForeground()
	copied, err := s.syncer.CopyMessages(r.Context(), cu.User.ID, in.MessageIDs, in.MailboxID)
	if err != nil {
		if store.IsNotFound(err) {
			writeAPIError(w, http.StatusBadRequest, "copy source or destination is no longer available")
			return
		}
		s.apiError(w, r, http.StatusBadGateway, "could not copy messages", err)
		return
	}
	refreshDest()
	finishForeground()
	writeJSON(w, map[string]any{"ok": true, "queued": false, "copied": copied, "mailbox": dest.Name})
}

func (s *Server) apiSetMessageStarred(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	if s.syncer == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "IMAP sync is not configured")
		return
	}
	var in struct {
		Starred bool `json:"starred"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	msg, err := s.syncer.SetStarredForMessage(r.Context(), cu.User.ID, id, in.Starred)
	if err != nil {
		if store.IsNotFound(err) {
			http.NotFound(w, r)
			return
		}
		s.serverError(w, r, err)
		return
	}
	// A mirrored label view holds the same Gmail message a second time, and mail
	// the reader wrote to themselves has a copy in Sent; a thread draws the copies
	// as one row. A star taken off has to reach the copies the reader cannot see:
	// left behind, it keeps the conversation starred in the lists, which OR the
	// flag across the copies, with no row left to clear it from.
	starIDs := []int64{msg.ID}
	if copies, copyErr := s.store.StarCopyIDsForMessage(r.Context(), cu.User.ID, msg.ID, in.Starred); copyErr != nil {
		log.Printf("star copies user_id=%d message_id=%d: %v", cu.User.ID, msg.ID, copyErr)
	} else {
		for _, copyID := range copies {
			if _, starErr := s.syncer.SetStarredForMessage(r.Context(), cu.User.ID, copyID, in.Starred); starErr != nil {
				log.Printf("star thread copy user_id=%d message_id=%d: %v", cu.User.ID, copyID, starErr)
				continue
			}
			starIDs = append(starIDs, copyID)
		}
	}
	go func(userID int64, messageIDs []int64) {
		for _, messageID := range messageIDs {
			if err := s.syncer.SyncStarStateForMessage(context.Background(), userID, messageID); err != nil {
				log.Printf("sync starred flag user_id=%d message_id=%d: %v", userID, messageID, err)
			}
		}
		s.notifyUserChanged(userID)
	}(cu.User.ID, starIDs)
	s.notifyUserChanged(cu.User.ID)
	writeJSON(w, map[string]any{"ok": true, "message": apiMessageFromRecord(msg, msg.BodyText)})
}

func (s *Server) apiOneClickUnsubscribe(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	msg, err := s.store.GetMessageForUser(r.Context(), cu.User.ID, id)
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	target, ok := s.oneClickUnsubscribeTarget(r.Context(), cu.User.ID, msg)
	if !ok {
		writeAPIError(w, http.StatusBadRequest, "This message does not advertise RFC 8058 one-click unsubscribe.")
		return
	}
	userDB, err := s.store.UserDB(r.Context(), cu.User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	hook, ok := oneClickUnsubscribeHook()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if previous, prevErr := hook.LatestOneClickSend(r.Context(), userDB, cu.User.ID, msg.ID, target.String(), time.Now().Add(-oneClickUnsubscribeRecentWindow)); prevErr == nil {
		writeJSON(w, map[string]any{"ok": true, "already_sent": true, "sent_at": timeString(previous.SentAt)})
		return
	}
	if err := s.performOneClickUnsubscribe(r.Context(), target); err != nil {
		if errors.Is(err, errOneClickUnavailable) {
			writeAPIError(w, http.StatusBadRequest, "This message does not advertise RFC 8058 one-click unsubscribe.")
			return
		}
		writeAPIError(w, http.StatusBadGateway, "Unsubscribe request failed.")
		return
	}
	sentAt := time.Now()
	if err := hook.RecordOneClickSend(r.Context(), userDB, cu.User.ID, msg.ID, msg.FromAddr, target.String(), sentAt); err != nil {
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true, "already_sent": false, "sent_at": timeString(sentAt)})
}

func (s *Server) apiTrustImages(w http.ResponseWriter, r *http.Request, id int64) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	cu, ok := s.requireAPIAuth(w, r)
	if !ok {
		return
	}
	if !s.verifyCSRF(w, r) {
		return
	}
	msg, err := s.store.GetMessageForUser(r.Context(), cu.User.ID, id)
	if store.IsNotFound(err) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	userDB, err := s.store.UserDB(r.Context(), cu.User.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	hook, ok := trustedImageSourcesHook()
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := hook.TrustImageSender(r.Context(), userDB, cu.User.ID, msg.FromAddr); err != nil {
		s.serverError(w, r, err)
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}
func (s *Server) threadViewsForMessage(ctx context.Context, cu currentUser, msg store.MessageRecord, showImages bool, query string) ([]threadMessageView, store.MessageRecord, error) {
	return s.threadViewsForMessageTimed(ctx, cu, msg, showImages, query, nil)
}

func (s *Server) threadViewsForMessageTimed(ctx context.Context, cu currentUser, msg store.MessageRecord, showImages bool, query string, timing *searchTiming) ([]threadMessageView, store.MessageRecord, error) {
	return s.threadViewsForMessagePeek(ctx, cu, msg, showImages, query, timing, false)
}

// localMailOnlyKey marks a request that reads stored mail and nothing else:
// rawMessageBytes answers it from the blob store or not at all, never by
// fetching from IMAP.
const localMailOnlyKey contextKey = "local-mail-only"

func withLocalMailOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, localMailOnlyKey, true)
}

func localMailOnly(ctx context.Context) bool {
	only, _ := ctx.Value(localMailOnlyKey).(bool)
	return only
}

// threadViewsForMessagePeek renders the thread the way an open does, except
// that peek changes nothing and spends nothing on the reader's behalf. Opening
// a message marks every unread row of its thread read and pushes \Seen, and
// may fetch a pruned body from IMAP to show it; a copy saved for reading
// offline is not an open. The offline store warms the newest page of every
// list the reader looks at, forty threads at a time that nobody has asked to
// read, so a peek must not clear their unread badges and must not turn into
// forty IMAP fetches against the account's connection and the host's rate
// limit. What is stored is rendered; what is not is left as the preview the
// row already carries.
func (s *Server) threadViewsForMessagePeek(ctx context.Context, cu currentUser, msg store.MessageRecord, showImages bool, query string, timing *searchTiming, peek bool) ([]threadMessageView, store.MessageRecord, error) {
	if peek {
		ctx = withLocalMailOnly(ctx)
	}
	stop := func() {}
	if timing != nil {
		stop = timing.measure(&timing.thread)
	}
	threadMessages, err := s.store.ListThreadMessagesForUser(ctx, cu.User.ID, msg)
	stop()
	if err != nil {
		return nil, msg, err
	}
	threadViews := make([]threadMessageView, 0, len(threadMessages))
	var previousCards threadCards
	if timing != nil {
		stop = timing.measure(&timing.hydrateSetup)
	}
	own := s.ownAddresses(ctx, cu.User)
	remoteImageBlockingEnabled := s.pluginEnabled(ctx, plugins.RemoteImageBlocklist)
	trustedImageSourcesEnabled := s.pluginEnabled(ctx, plugins.TrustedImageSources)
	oneClickUnsubscribeEnabled := s.pluginEnabled(ctx, plugins.OneClickUnsubscribe)
	var trustedDB *sql.DB
	if trustedImageSourcesEnabled {
		var trustedDBErr error
		trustedDB, trustedDBErr = s.store.UserDB(ctx, cu.User.ID)
		if trustedDBErr != nil {
			stop()
			return nil, msg, trustedDBErr
		}
	}
	var imageBlockRules []string
	if remoteImageBlockingEnabled {
		if hook, ok := remoteImageBlocklistHook(); ok {
			imageBlockRules, err = hook.ListRemoteImagePatterns(ctx, s.store.DB())
			if err != nil {
				stop()
				return nil, msg, err
			}
		}
	}
	stop()
	if timing != nil {
		stop = timing.measure(&timing.match)
	}
	matchDetails := s.threadSearchMatchDetails(ctx, cu.User, threadMessages, query)
	stop()
	unreadIDs := make([]int64, 0, len(threadMessages))
	for _, threadMsg := range threadMessages {
		if !threadMsg.IsRead {
			unreadIDs = append(unreadIDs, threadMsg.ID)
		}
	}
	markedRead := false
	defer func() {
		if markedRead {
			s.notifyUserChanged(cu.User.ID)
		}
	}()
	if len(unreadIDs) > 0 && !peek {
		if timing != nil {
			stop = timing.measure(&timing.readState)
		}
		if err := s.store.MarkMessagesReadForUser(ctx, cu.User.ID, unreadIDs, true, true); err == nil {
			markedRead = true
			if s.syncer != nil {
				for _, messageID := range unreadIDs {
					go func(userID, messageID int64) {
						_ = s.syncer.SyncReadStateForMessage(context.Background(), userID, messageID)
					}(cu.User.ID, messageID)
				}
			}
		}
		stop()
	}
	// Every physical row is read above before any of them is hidden: a hidden
	// copy is the same mail, and leaving its \Seen behind would keep the
	// conversation unread in the list the reader just read it from.
	if timing != nil {
		stop = timing.measure(&timing.thread)
	}
	collapse, err := s.store.CollapseThreadCopies(ctx, cu.User.ID, msg, threadMessages)
	stop()
	if err != nil {
		return nil, msg, err
	}
	threadMessages = collapse.Messages
	// The caller opens a row by id and reads it back out of what was rendered.
	// A row hidden here is followed to the one drawn in its place, so the thread
	// still expands the message that was asked for.
	if standIn, ok := collapse.StandIn[msg.ID]; ok {
		for _, threadMsg := range threadMessages {
			if threadMsg.ID == standIn {
				msg = threadMsg
				break
			}
		}
	}
	messageIDs := make([]int64, 0, len(threadMessages))
	for _, threadMsg := range threadMessages {
		messageIDs = append(messageIDs, threadMsg.ID)
	}
	attachmentsByMessage := map[int64][]store.Attachment{}
	if len(messageIDs) > 0 {
		if timing != nil {
			stop = timing.measure(&timing.attachments)
		}
		var err error
		attachmentsByMessage, err = s.store.ListAttachmentsForMessages(ctx, cu.User.ID, messageIDs)
		stop()
		if err != nil {
			return nil, msg, err
		}
	}
	headerCache := map[int64]mail.Header{}
	headerFor := func(threadMsg store.MessageRecord) mail.Header {
		if header, ok := headerCache[threadMsg.ID]; ok {
			return header
		}
		header := s.rawMessageHeader(ctx, cu.User.ID, threadMsg)
		headerCache[threadMsg.ID] = header
		return header
	}
	imapHosts, err := s.imapHosts(ctx, cu.User.ID)
	if err != nil {
		return nil, msg, err
	}
	for idx, threadMsg := range threadMessages {
		if !threadMsg.IsRead && !peek {
			threadMsg.IsRead = true
			threadMsg.ReadSyncPending = true
		}
		if timing != nil {
			stop = timing.measure(&timing.security)
		}
		threadMsg, err = s.ensureMessageSecurityState(ctx, cu.User.ID, threadMsg)
		stop()
		if err != nil {
			return nil, msg, err
		}
		if timing != nil {
			stop = timing.measure(&timing.attachments)
		}
		allAttachments := attachmentsByMessage[threadMsg.ID]
		expanded := idx == len(threadMessages)-1 || threadMsg.ID == msg.ID || len(threadMessages) == 1
		allAttachments, err = s.ensureMessageAttachments(ctx, cu.User.ID, threadMsg, allAttachments, expanded)
		stop()
		if err != nil {
			return nil, msg, err
		}
		if timing != nil {
			stop = timing.measure(&timing.body)
		}
		sourceHTML, sourceText, previewOnly := s.displayBodiesForMessage(ctx, cu.User.ID, threadMsg)
		stop()
		allAttachments = s.ensureInlineCIDAttachments(ctx, cu.User.ID, threadMsg, allAttachments, sourceHTML, expanded)
		attachments := visibleAttachments(allAttachments)
		displayMsg := threadMsg
		displayMsg.BodyHTML = sourceHTML
		displayMsg.BodyText = sourceText
		displayHTML, displayText, hiddenQuoted := previousCards.clip(sourceHTML, sourceText)
		remoteImages := remoteImageBlockingEnabled && hasRemoteImages(sourceHTML)
		imagesAllowed := showImages || !remoteImageBlockingEnabled
		// The reader trusted a sender, and all that names one is the From line.
		// Mail the receiving server says is not from there gets none of it.
		askTrust := trustedImageSourcesEnabled && remoteImages && !imagesAllowed
		imageTrustRefused := askTrust && mailparse.DMARCFailed(headerFor(threadMsg))
		if askTrust && !imageTrustRefused {
			hook, ok := trustedImageSourcesHook()
			if ok {
				if trusted, trustErr := hook.IsImageSenderTrusted(ctx, trustedDB, cu.User.ID, threadMsg.FromAddr); trustErr == nil && trusted {
					imagesAllowed = true
				}
			}
		}
		if timing != nil {
			stop = timing.measure(&timing.unsubscribe)
		}
		var oneClickUnsub bool
		oneClickSentAt := time.Time{}
		if oneClickUnsubscribeEnabled {
			oneClickTarget, ok := oneClickUnsubscribeTargetFromHeader(headerFor(threadMsg))
			oneClickUnsub = ok
			if oneClickUnsub {
				oneClickSentAt = s.recentOneClickUnsubscribeSentAt(ctx, cu.User.ID, threadMsg, oneClickTarget.String())
			}
		}
		stop()
		attachmentMatches, attachmentContentMatched, attachmentMatchTerms := attachmentSearchMatches(attachments, matchDetails[threadMsg.ID], query)
		if timing != nil {
			stop = timing.measure(&timing.headers)
		}
		header := headerFor(threadMsg)
		headerDetails := messageHeaderDetailsFromHeader(header, threadMsg)
		securityIndicators := messageSecurityIndicatorsFor(header, displayMsg, sourceHTML)
		stop()
		threadViews = append(threadViews, threadMessageView{
			Message:                  displayMsg,
			Attachments:              attachments,
			InlineAttachments:        allAttachments,
			HeaderDetails:            headerDetails,
			SecurityIndicators:       securityIndicators,
			SenderVerified:           senderDomainVerified(header, imapHosts[threadMsg.AccountID], displayMsg.FromAddr),
			OneClickUnsub:            oneClickUnsub,
			OneClickSentAt:           oneClickSentAt,
			AttachmentMatches:        attachmentMatches,
			AttachmentContentMatched: attachmentContentMatched,
			AttachmentMatchTerms:     attachmentMatchTerms,
			SenderName:               senderDisplayName(displayMsg.FromAddr),
			SenderEmail:              senderEmail(displayMsg.FromAddr),
			SenderInitial:            senderInitial(displayMsg.FromAddr),
			RecipientLine:            recipientLine(displayMsg),
			Snippet:                  threadSnippet(displayText, sourceText),
			DisplayBodyHTML:          displayHTML,
			DisplayBodyText:          displayText,
			HasHiddenQuoted:          hiddenQuoted,
			HasDisplayBody:           strings.TrimSpace(displayHTML) != "" || strings.TrimSpace(displayText) != "",
			BodyPreviewOnly:          previewOnly,
			HasRemoteImages:          remoteImages,
			ImagesAllowed:            imagesAllowed,
			ImageTrustRefused:        imageTrustRefused,
			ImageBlockRules:          imageBlockRules,
			Expanded:                 expanded,
			CanReplyAll:              canReplyAll(threadMsg, threadMessages, own),
			CopyIDs:                  collapse.CopyIDs[threadMsg.ID],
			FolderCopyIDs:            collapse.FolderCopyIDs[threadMsg.ID],
			HasCalendar:              s.messageCarriesCalendar(ctx, cu.User.ID, threadMsg, allAttachments, expanded),
		})
		previousCards.add(sourceHTML, sourceText)
		if threadMsg.ID == msg.ID {
			msg = displayMsg
		}
	}
	return threadViews, msg, nil
}

func (s *Server) ensureMessageSecurityState(ctx context.Context, userID int64, msg store.MessageRecord) (store.MessageRecord, error) {
	hasSecurityProvider, err := s.hasMessageSecurityProvider(ctx)
	if err != nil {
		return msg, err
	}
	if !hasSecurityProvider {
		return msg, nil
	}
	var raw []byte
	if strings.TrimSpace(msg.BlobPath) != "" || strings.TrimSpace(msg.BodyText+msg.BodyHTML) == "" {
		if data, err := s.rawMessageBytes(ctx, userID, msg); err == nil {
			raw = data
		}
	}
	state, handled, err := s.detectMessageSecurity(ctx, userID, raw, plugins.MessageBody{Purpose: "repair", Text: msg.BodyText, HTML: msg.BodyHTML})
	if err != nil {
		return msg, err
	}
	if !handled || (!state.Encrypted && !state.Signed) {
		return msg, nil
	}
	if state.Encrypted == msg.IsEncrypted && state.Signed == msg.IsSigned {
		return msg, nil
	}
	if err := s.store.UpdateMessageSecurityState(ctx, userID, msg.ID, state.Encrypted, state.Signed); err != nil {
		return msg, err
	}
	msg.IsEncrypted = state.Encrypted
	msg.IsSigned = state.Signed
	return msg, nil
}

const maxSyncAttachmentRepairBytes int64 = 256 * 1024

// inlineRepairAttemptMemory bounds how many messages per tenant the inline
// attachment repair remembers having tried.
const inlineRepairAttemptMemory = 4096

func (s *Server) ensureMessageAttachments(ctx context.Context, userID int64, msg store.MessageRecord, current []store.Attachment, allowSyncRepair bool) ([]store.Attachment, error) {
	if len(current) > 0 || !msg.HasAttachments {
		return current, nil
	}
	if !allowSyncRepair || msg.Size <= 0 || msg.Size > maxSyncAttachmentRepairBytes {
		// The background repair runs on its own context and would fetch a
		// pruned body from IMAP; a local-only request (a peek warming the
		// offline store) must not start one, see threadViewsForMessagePeek.
		if !localMailOnly(ctx) {
			s.repairMessageAttachmentsAsync(userID, msg)
		}
		return current, nil
	}
	repaired, err := s.repairMessageAttachments(ctx, userID, msg)
	if err != nil {
		return nil, err
	}
	if len(repaired) == 0 {
		return current, nil
	}
	return repaired, nil
}

// ensureInlineCIDAttachments repairs the one shape the repair above cannot see.
// A message whose only parts are inline pictures counts as carrying no
// attachments, so ensureMessageAttachments returns before it looks at anything,
// and a message indexed before inline parts without a filename were captured
// (mailparse.isCIDReferencedPart) has exactly that shape: a picture inside the
// message, no row to serve it from, and a broken image in the reader that
// nothing else would ever come back to. The body is the evidence - a cid: no
// row answers - so this runs only for the message the reader has open, and only
// while it has no attachment row at all, which is what stops it repeating once
// the parts are stored.
func (s *Server) ensureInlineCIDAttachments(ctx context.Context, userID int64, msg store.MessageRecord, current []store.Attachment, bodyHTML string, expanded bool) []store.Attachment {
	if !expanded || len(current) > 0 || !hasUnresolvedCIDRefs(bodyHTML, current) {
		return current
	}
	// A cid: nothing answers is not always a message with parts to recover: a
	// sender that referenced a part it never attached leaves one for good, and
	// that message would otherwise reparse its whole raw body on every render,
	// because a repair that stores nothing leaves the evidence exactly as it
	// found it. One attempt per message and process is enough - a repair that
	// did find the parts is remembered by the rows it wrote.
	if !s.claimInlineRepairAttempt(userID, msg.ID) {
		return current
	}
	if msg.Size > 0 && msg.Size <= maxSyncAttachmentRepairBytes {
		if repaired, err := s.repairMessageAttachments(ctx, userID, msg); err == nil && len(repaired) > 0 {
			return repaired
		}
		return current
	}
	// A message too large to reparse inside the request is repaired behind it,
	// and the reader is told to fetch the thread again when it worked. Not for
	// a local-only request: the repair fetches from IMAP on its own context.
	if !localMailOnly(ctx) {
		s.repairMessageAttachmentsAsync(userID, msg)
	}
	return current
}

// claimInlineRepairAttempt reports whether this process has yet to look inside
// the raw message for the inline parts of this message, and records that it is
// about to. The record is per process and deliberately forgettable: it exists to
// keep one render from paying for the last one, not to remember an answer, so a
// tenant that has opened more messages than inlineRepairAttemptMemory starts
// over rather than growing without bound.
func (s *Server) claimInlineRepairAttempt(userID, messageID int64) bool {
	if s == nil || userID <= 0 || messageID <= 0 {
		return false
	}
	s.attachmentRepairMu.Lock()
	defer s.attachmentRepairMu.Unlock()
	if s.inlineRepairAttempted == nil {
		s.inlineRepairAttempted = map[int64]map[int64]bool{}
	}
	attempted := s.inlineRepairAttempted[userID]
	if attempted == nil {
		attempted = map[int64]bool{}
		s.inlineRepairAttempted[userID] = attempted
	}
	if attempted[messageID] {
		return false
	}
	if len(attempted) >= inlineRepairAttemptMemory {
		attempted = map[int64]bool{}
		s.inlineRepairAttempted[userID] = attempted
	}
	attempted[messageID] = true
	return true
}

func (s *Server) repairMessageAttachments(ctx context.Context, userID int64, msg store.MessageRecord) ([]store.Attachment, error) {
	raw, err := s.rawMessageBytes(ctx, userID, msg)
	if err != nil {
		return nil, nil
	}
	parsed, err := mailparse.Parse(raw)
	if err != nil || len(parsed.Files) == 0 {
		return nil, nil
	}
	rows := make([]store.Attachment, 0, len(parsed.Files))
	for _, file := range parsed.Files {
		rows = append(rows, store.Attachment{
			UserID:      userID,
			MessageID:   msg.ID,
			BlobID:      msg.BlobID,
			Filename:    file.Filename,
			ContentType: file.ContentType,
			ContentID:   file.ContentID,
			IsInline:    file.IsInline,
			Size:        int64(len(file.Data)),
			BlobPath:    "",
		})
	}
	return s.store.ReplaceAttachmentsForMessage(ctx, userID, msg.ID, rows)
}

func (s *Server) repairMessageAttachmentsAsync(userID int64, msg store.MessageRecord) {
	// HasAttachments is deliberately not required here. It counts only the
	// attachments the reader sees listed, and ensureInlineCIDAttachments calls
	// this for messages that carry nothing but an inline picture, which is
	// counted as none. The caller that does care about the flag checks it
	// before it gets this far.
	if s == nil || s.store == nil || userID <= 0 || msg.ID <= 0 {
		return
	}
	s.attachmentRepairMu.Lock()
	if s.attachmentRepairRunning == nil {
		s.attachmentRepairRunning = map[int64]map[int64]bool{}
	}
	runningByUser := s.attachmentRepairRunning[userID]
	if runningByUser == nil {
		runningByUser = map[int64]bool{}
		s.attachmentRepairRunning[userID] = runningByUser
	}
	if runningByUser[msg.ID] {
		s.attachmentRepairMu.Unlock()
		return
	}
	runningByUser[msg.ID] = true
	s.attachmentRepairMu.Unlock()

	go func() {
		defer func() {
			s.attachmentRepairMu.Lock()
			if runningByUser := s.attachmentRepairRunning[userID]; runningByUser != nil {
				delete(runningByUser, msg.ID)
				if len(runningByUser) == 0 {
					delete(s.attachmentRepairRunning, userID)
				}
			}
			s.attachmentRepairMu.Unlock()
		}()
		repairCtx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		attachments, err := s.repairMessageAttachments(repairCtx, userID, msg)
		if err != nil {
			log.Printf("repair attachments user_id=%d message_id=%d: %v", userID, msg.ID, err)
			return
		}
		if len(attachments) > 0 {
			s.notifyUserChanged(userID)
		}
	}()
}

type threadSearchMatch struct {
	Terms  []string
	Fields []string
}

func (s *Server) threadSearchMatchDetails(ctx context.Context, user store.User, messages []store.MessageRecord, query string) map[int64]threadSearchMatch {
	userID := user.ID
	out := map[int64]threadSearchMatch{}
	query, _ = stripStarSearchOperators(strings.TrimSpace(query))
	cleanQuery, _, err := s.searchMailboxFilter(ctx, userID, query)
	if err != nil {
		return out
	}
	query = cleanQuery
	if query == "" || s.search == nil {
		return out
	}
	opts := searchOptionsForUser(user)
	for _, msg := range messages {
		hit, ok, err := s.search.MatchMessageWithOptions(ctx, userID, msg.ID, query, opts)
		if err != nil || !ok {
			continue
		}
		out[msg.ID] = threadSearchMatch{Terms: hit.Terms, Fields: hit.Fields}
	}
	return out
}

func attachmentSearchMatches(attachments []store.Attachment, match threadSearchMatch, query string) ([]string, bool, []string) {
	if !searchFieldsInclude(match.Fields, "attachment_names", "attachments", "attachment_types") {
		return nil, false, nil
	}
	needles := mergeSnippetTerms(match.Terms, searchSnippetTerms(query))
	var matches []string
	if searchFieldsInclude(match.Fields, "attachment_names") {
		for _, att := range attachments {
			name := attachmentDisplayName(att)
			if name != "" && attachmentNameMatches(name, needles) {
				matches = append(matches, name)
			}
		}
	}
	contentMatched := searchFieldsInclude(match.Fields, "attachments") && len(matches) == 0
	if len(matches) == 0 && !contentMatched {
		needles = nil
	}
	return uniqueStrings(matches, len(matches)), contentMatched, needles
}

func visibleAttachments(attachments []store.Attachment) []store.Attachment {
	out := make([]store.Attachment, 0, len(attachments))
	for _, att := range attachments {
		if isDisplayAttachment(att) {
			out = append(out, att)
		}
	}
	return out
}

func isDisplayAttachment(att store.Attachment) bool {
	if att.IsInline {
		return false
	}
	filename := strings.ToLower(strings.TrimSpace(att.Filename))
	contentID := strings.TrimSpace(att.ContentID)
	contentType := strings.ToLower(strings.TrimSpace(att.ContentType))
	if contentID != "" && strings.HasPrefix(contentType, "image/") {
		return false
	}
	if strings.HasPrefix(contentType, "image/") && strings.HasPrefix(filename, "outlook-") && att.Size <= 256*1024 {
		return false
	}
	return true
}

func attachmentDisplayName(att store.Attachment) string {
	name := strings.TrimSpace(att.Filename)
	if name == "" {
		name = strings.TrimSpace(att.ContentType)
	}
	if name == "" {
		name = "Attachment"
	}
	return name
}

func stringInSliceFold(value string, values []string) bool {
	value = strings.TrimSpace(value)
	for _, candidate := range values {
		if strings.EqualFold(value, strings.TrimSpace(candidate)) {
			return true
		}
	}
	return false
}
