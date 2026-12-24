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
	"net/textproto"
	"regexp"
	"strings"
	"time"

	"rolltop/backend/googletoken"
	"rolltop/backend/logging"
	"rolltop/backend/netguard"
	"rolltop/backend/smtpclient"
	"rolltop/backend/store"
	"rolltop/backend/syncer"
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

	// sendDeferredCode names a send that failed over nothing the message can
	// change. The outbox keeps such a message in line.
	sendDeferredCode = "send_deferred"
)

var composeSubmissionPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// errSubmissionClaimed is a name another send already holds.
var errSubmissionClaimed = errors.New("this message is already being sent")

// errSendNotScheduled is a send that background work on the mailbox kept waiting
// for too long. The mail server was never asked.
var errSendNotScheduled = errors.New("message was not sent because delivery could not be scheduled safely")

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

// sendCanWait reports whether a failed send says nothing about the message, so
// that the same one may go through later: the outgoing server could not be
// reached or answered "not now" (SMTP 4xx), or the send never got its turn. A
// login the server refuses, for now or for good, is not among them. Offering it
// again every minute is how an account gets locked.
func sendCanWait(err error) bool {
	if errors.Is(err, errSendNotScheduled) {
		return true
	}
	var unknown *smtpclient.DeliveryUnknownError
	if errors.As(err, &unknown) || errors.Is(err, netguard.ErrPrivateMailServer) {
		return false
	}
	var login googletoken.AuthError
	loggingIn := errors.As(err, &login)
	var reply *textproto.Error
	if errors.As(err, &reply) {
		return reply.Code == 421 || (reply.Code/100 == 4 && !loggingIn)
	}
	if loggingIn {
		// The connection may have gone in the middle of the login.
		err = login.Err
	}
	return syncer.ClassifyRemoteError(err) == syncer.RemoteErrorTransient
}

// writeSendFailure answers a send that did not go through.
func writeSendFailure(w http.ResponseWriter, form composeForm, err error) {
	var unknown *smtpclient.DeliveryUnknownError
	switch {
	case errors.Is(err, errSubmissionClaimed), form.submissionID != "" && errors.As(err, &unknown):
		writeSendUnconfirmed(w)
	case sendCanWait(err):
		writeSendError(w, http.StatusBadRequest, err.Error(), sendDeferredCode)
	default:
		writeAPIError(w, http.StatusBadRequest, err.Error())
	}
}

func writeSendUnconfirmed(w http.ResponseWriter) {
	writeSendError(w, http.StatusConflict, sendUnconfirmedMessage, sendUnconfirmedCode)
}

func writeSendError(w http.ResponseWriter, status int, message, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": message, "code": code})
}
