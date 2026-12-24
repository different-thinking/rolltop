// File overview: Sends a browser can ask about again. The composer names every
// send, and the outbox a browser keeps while it is offline sends the same name
// for as long as it has no answer (frontend lib/mailOutbox.ts). While the first
// request is still working the repeat waits for it (answerOnce); after that,
// and after a restart, the row the send left behind answers for it.

package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"rolltop/backend/logging"
	"rolltop/backend/smtpclient"
	"rolltop/backend/store"
)

const (
	// composeRequestTimeout bounds a send that outlived the browser that asked
	// for it. Large attachments over a slow SMTP server take minutes.
	composeRequestTimeout = 10 * time.Minute
	// composeSettleTimeout bounds writing down what became of a send, which must
	// happen even when the send itself ran out of time.
	composeSettleTimeout = 10 * time.Second

	// sendUnconfirmedCode names the one answer that is neither sent nor refused.
	sendUnconfirmedCode    = "send_unconfirmed"
	sendUnconfirmedMessage = "The connection broke off while this message was being sent, so it may have arrived already. Check with the recipient or in Sent before sending it again."
)

var composeSubmissionPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// errSubmissionClaimed is a name another send already holds.
var errSubmissionClaimed = errors.New("this message is already being sent")

// composeSubmissionID reads the name of a send, or "" when the browser gave none
// this server would keep.
func composeSubmissionID(r *http.Request) string {
	id := strings.TrimSpace(r.Header.Get(repeatedRequestHeader))
	if !composeSubmissionPattern.MatchString(id) {
		return ""
	}
	return id
}

// composeRequestContext lets a named send finish without its browser: the reader
// who lost the connection asks again and is told what became of it. A send
// without a name ends with its request, as nobody could learn the outcome.
func (s *Server) composeRequestContext(r *http.Request, submissionID string) (context.Context, context.CancelFunc) {
	if submissionID == "" {
		return r.Context(), func() {}
	}
	return s.detachedRequestContext(r, composeRequestTimeout)
}

// answerRecordedSubmission answers a send whose name was used before, and
// reports whether it did.
func (s *Server) answerRecordedSubmission(ctx context.Context, w http.ResponseWriter, r *http.Request, userID int64, form composeForm) bool {
	if form.submissionID == "" {
		return false
	}
	recorded, err := s.store.GetComposeSubmission(ctx, userID, form.submissionID)
	if store.IsNotFound(err) {
		return false
	}
	if err != nil {
		// Sending without knowing could mail the message a second time.
		s.serverError(w, r, err)
		return true
	}
	if recorded.State != store.ComposeSubmissionSent {
		writeSendUnconfirmed(w)
		return true
	}
	// The process that sent it may have ended before it got to the draft.
	defer s.retireSentDraftAfterResponse(userID, form.DraftMessageID)
	writeJSON(w, map[string]any{"ok": true, "sent": true, "archived_mailbox": ""})
	return true
}

func (s *Server) claimSubmission(ctx context.Context, userID int64, submissionID, messageID string) error {
	if submissionID == "" {
		return nil
	}
	claimed, err := s.store.ClaimComposeSubmission(ctx, userID, submissionID, messageID)
	if err != nil {
		return err
	}
	if !claimed {
		return errSubmissionClaimed
	}
	return nil
}

// settleSubmission writes down what the SMTP server made of a named send. The
// claim is given back only when nothing can have been delivered.
func (s *Server) settleSubmission(ctx context.Context, userID int64, submissionID string, sendErr error) {
	if submissionID == "" {
		return
	}
	var unknown *smtpclient.DeliveryUnknownError
	if errors.As(sendErr, &unknown) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), composeSettleTimeout)
	defer cancel()
	var err error
	if sendErr == nil {
		err = s.store.MarkComposeSubmissionSent(ctx, userID, submissionID)
	} else {
		err = s.store.ReleaseComposeSubmission(ctx, userID, submissionID)
	}
	if err != nil {
		// The row stays on 'sending', and a repeat is told to check first.
		logging.Errorf("settle compose submission user_id=%d sent=%t: %v", userID, sendErr == nil, err)
	}
}

func writeSendUnconfirmed(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": sendUnconfirmedMessage, "code": sendUnconfirmedCode})
}
