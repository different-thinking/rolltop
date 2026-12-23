// File overview: Converters from store models into frontend API response shapes.

package web

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"

	mmcrypto "rolltop/backend/crypto"
	"rolltop/backend/plugins"
	"rolltop/backend/remoteimages"
	"rolltop/backend/store"
)

func safeUser(user store.User) apiUser {
	return apiUser{
		ID:                     user.ID,
		Email:                  user.Email,
		Name:                   user.Name,
		BackupEmail:            user.BackupEmail,
		IsAdmin:                user.IsAdmin,
		DateLocale:             user.DateLocale,
		DateFormat:             user.DateFormat,
		Theme:                  user.Theme,
		SearchPreset:           user.SearchPreset,
		SearchRecencyBias:      user.SearchRecencyBias,
		SearchFuzzy:            user.SearchFuzzy,
		SearchSenderBoost:      user.SearchSenderBoost,
		SearchSenderHistory:    user.SearchSenderHistory,
		SearchContactBoost:     user.SearchContactBoost,
		SearchAttachmentWeight: user.SearchAttachmentWeight,
		SearchCompactSplitting: user.SearchCompactSplitting,
	}
}

// apiAccountMailboxChoices renders per-account folder choices for the browser.
func apiAccountMailboxChoices(choices []store.SwipeArchiveMailbox) []apiAccountMailboxChoice {
	out := make([]apiAccountMailboxChoice, 0, len(choices))
	for _, choice := range choices {
		out = append(out, apiAccountMailboxChoice{AccountID: choice.AccountID, MailboxID: choice.MailboxID})
	}
	return out
}

func apiSwipePreferencesFromStore(preferences store.SwipePreferences) apiSwipePreferences {
	archiveMailboxes := make([]apiAccountMailboxChoice, 0, len(preferences.ArchiveMailboxes))
	for _, mailbox := range preferences.ArchiveMailboxes {
		archiveMailboxes = append(archiveMailboxes, apiAccountMailboxChoice{AccountID: mailbox.AccountID, MailboxID: mailbox.MailboxID})
	}
	return apiSwipePreferences{
		LeftAction:        preferences.LeftAction,
		LeftSnoozePreset:  preferences.LeftSnoozePreset,
		RightAction:       preferences.RightAction,
		RightSnoozePreset: preferences.RightSnoozePreset,
		ArchiveMailboxes:  archiveMailboxes,
	}
}

func apiMailboxes(boxes []store.MailboxSummary) []apiMailbox {
	out := make([]apiMailbox, 0, len(boxes))
	for _, box := range boxes {
		out = append(out, apiMailboxFromSummary(box))
	}
	return out
}

func apiMailboxFromSummary(box store.MailboxSummary) apiMailbox {
	return apiMailbox{
		ID:                 box.ID,
		AccountID:          box.AccountID,
		AccountEmail:       box.AccountEmail,
		AccountLabel:       box.AccountLabel,
		Name:               box.Name,
		MessageCount:       box.MessageCount,
		UnreadCount:        box.UnreadCount,
		SyncMode:           box.SyncMode,
		Role:               box.Role,
		Icon:               box.Icon,
		ShowInSidebar:      box.ShowInSidebar,
		ShowInAllMail:      box.ShowInAllMail,
		IncludeInSearch:    box.IncludeInSearch,
		LastUID:            box.LastUID,
		RemoteMessageCount: box.RemoteMessageCount,
		RemoteUnreadCount:  box.RemoteUnreadCount,
		RemoteUIDNext:      box.RemoteUIDNext,
		SyncPercent:        box.SyncPercent,
		LocalMessageCount:  box.LocalMessageCount,
		CachedMessageCount: box.CachedMessageCount,
		LocalSyncPercent:   box.LocalSyncPercent,
		SearchIndexedCount: box.SearchIndexedCount,
		SearchIndexTotal:   box.SearchIndexTotal,
		SearchIndexPercent: box.SearchIndexPercent,
		SearchIndexPurged:  box.SearchIndexPurged,
		SearchIndexKnown:   box.SearchIndexKnown,
	}
}

func apiMailboxFromStore(box store.Mailbox) apiMailbox {
	return apiMailbox{
		ID:                 box.ID,
		AccountID:          box.AccountID,
		AccountLabel:       "",
		Name:               box.Name,
		SyncMode:           box.SyncMode,
		Role:               box.Role,
		Icon:               box.Icon,
		ShowInSidebar:      box.ShowInSidebar,
		ShowInAllMail:      box.ShowInAllMail,
		IncludeInSearch:    box.IncludeInSearch,
		LastUID:            box.LastUID,
		RemoteMessageCount: box.RemoteMessageCount,
		RemoteUnreadCount:  box.RemoteUnreadCount,
		RemoteUIDNext:      box.RemoteUIDNext,
	}
}

func apiMailboxFromStoreForAccount(box store.Mailbox, account store.MailAccount) apiMailbox {
	out := apiMailboxFromStore(box)
	out.AccountEmail = account.Email
	out.AccountLabel = account.Label
	return out
}

func apiAccountFromStore(account store.MailAccount) apiAccount {
	return apiAccount{
		ID:                  account.ID,
		Email:               account.Email,
		Label:               account.Label,
		Host:                account.Host,
		Port:                account.Port,
		Username:            account.Username,
		UseTLS:              account.UseTLS,
		SMTPHost:            account.SMTPHost,
		SMTPPort:            account.SMTPPort,
		SMTPUsername:        account.SMTPUsername,
		SMTPUseTLS:          account.SMTPUseTLS,
		SMTPSameAsIMAP:      sameSMTPSettings(account),
		Mailbox:             account.Mailbox,
		SyncIntervalMinutes: account.SyncIntervalMinutes,
		AuthType:            store.NormalizeAuthType(account.AuthType),
		GoogleConnectionID:  account.GoogleConnectionID,
		SyncStartAt:         apiSyncStartDate(account.SyncStartAt),
	}
}

// apiSyncStartDate renders the cutoff as a plain calendar date, which is what
// the form edits and what IMAP compares against.
func apiSyncStartDate(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return at.UTC().Format("2006-01-02")
}

// apiAccountsWithGoogleIdentity labels OAuth accounts with the Google address
// they authenticate as. Without it the settings list would show a mailbox whose
// sign-in method is invisible, and there is no way to tell which of several
// connected Google accounts it belongs to.
//
// A connection that no longer exists is left unnamed rather than reported as an
// error: the account still needs to be visible so it can be repaired.
func (s *Server) apiAccountsWithGoogleIdentity(ctx context.Context, userID int64, accounts []store.MailAccount) []apiAccount {
	out := apiAccountsFromStore(accounts)
	if s.googleAuth == nil {
		return out
	}
	needed := false
	for _, account := range out {
		if account.GoogleConnectionID > 0 {
			needed = true
			break
		}
	}
	if !needed {
		return out
	}
	connections, err := s.googleAuth.List(ctx, userID)
	if err != nil {
		return out
	}
	byID := make(map[int64]string, len(connections))
	for _, connection := range connections {
		byID[connection.ID] = connection.GoogleEmail
	}
	for index := range out {
		out[index].GoogleEmail = byID[out[index].GoogleConnectionID]
	}
	return out
}

func apiAccountsFromStore(accounts []store.MailAccount) []apiAccount {
	out := make([]apiAccount, 0, len(accounts))
	for _, account := range accounts {
		out = append(out, apiAccountFromStore(account))
	}
	return out
}

func apiSMTPAccountFromStore(account store.SMTPAccount) apiSMTPAccount {
	return apiSMTPAccount{
		ID:                 account.ID,
		Label:              account.Label,
		Host:               account.Host,
		Port:               account.Port,
		Username:           account.Username,
		UseTLS:             account.UseTLS,
		AuthType:           store.NormalizeAuthType(account.AuthType),
		GoogleConnectionID: account.GoogleConnectionID,
		HasPassword:        account.EncryptedPassword != "",
	}
}

func apiSMTPAccountsFromStore(accounts []store.SMTPAccount) []apiSMTPAccount {
	out := make([]apiSMTPAccount, 0, len(accounts))
	for _, account := range accounts {
		out = append(out, apiSMTPAccountFromStore(account))
	}
	return out
}

func apiMailIdentityFromStore(identity store.MailIdentity) apiMailIdentity {
	return apiMailIdentity{
		ID:               identity.ID,
		ContactID:        identity.ContactID,
		ContactEmailID:   identity.ContactEmailID,
		SMTPAccountID:    identity.SMTPAccountID,
		IMAPAccountID:    identity.IMAPAccountID,
		SentMailboxID:    identity.SentMailboxID,
		ArchiveMailboxID: identity.ArchiveMailboxID,
		DraftsMailboxID:  identity.DraftsMailboxID,
		Email:            identity.Email,
		DisplayName:      identity.DisplayName,
		Signature:        identity.Signature,
		AutocryptEnabled: identity.AutocryptEnabled,
		IsPrimary:        identity.IsPrimary,
	}
}

func apiMailIdentitiesFromStore(identities []store.MailIdentity) []apiMailIdentity {
	out := make([]apiMailIdentity, 0, len(identities))
	for _, identity := range identities {
		out = append(out, apiMailIdentityFromStore(identity))
	}
	return out
}

func sameSMTPSettings(account store.MailAccount) bool {
	return strings.EqualFold(strings.TrimSpace(account.SMTPHost), strings.TrimSpace(account.Host)) &&
		strings.TrimSpace(account.SMTPUsername) == strings.TrimSpace(account.Username) &&
		account.EncryptedSMTPPassword == account.EncryptedPassword &&
		account.SMTPUseTLS == account.UseTLS
}

func (s *Server) accountCredentialNotice(ctx context.Context, userID int64) (bool, string) {
	accounts, err := s.store.ListMailAccountsForUser(ctx, userID)
	if err != nil || len(accounts) == 0 {
		return false, ""
	}
	for _, account := range accounts {
		if strings.TrimSpace(account.EncryptedPassword) == "" {
			continue
		}
		if _, err := mmcrypto.DecryptString(s.masterKey, account.EncryptedPassword); err != nil {
			label := strings.TrimSpace(account.Email)
			if label == "" {
				label = strings.TrimSpace(account.Username)
			}
			if label == "" {
				label = "one IMAP account"
			}
			return true, fmt.Sprintf("IMAP password required for %s: the saved password cannot be decrypted with the current ROLLTOP_MASTER_KEY. Re-enter the IMAP password to restore sync and full-message loading.", label)
		}
	}
	return false, ""
}

func apiMessageFromRecord(msg store.MessageRecord, snippet string) apiMessage {
	return apiMessage{
		ID:             msg.ID,
		AccountID:      msg.AccountID,
		MailboxID:      msg.MailboxID,
		Subject:        msg.Subject,
		FromAddr:       msg.FromAddr,
		ToAddr:         msg.ToAddr,
		CCAddr:         msg.CCAddr,
		Date:           timeString(msg.Date),
		DateShort:      shortDateString(msg.Date),
		IsRead:         msg.IsRead,
		IsStarred:      msg.IsStarred,
		HasAttachments: msg.HasAttachments,
		IsEncrypted:    msg.IsEncrypted,
		IsSigned:       msg.IsSigned,
		Category:       msg.Category,
		Snippet:        snippet,
	}
}

func apiConversations(conversations []conversationView) []apiConversation {
	out := make([]apiConversation, 0, len(conversations))
	for _, conv := range conversations {
		out = append(out, apiConversation{
			Message:                  apiMessageFromRecord(conv.Message, conv.Snippet),
			MessageIDs:               conv.MessageIDs,
			MessageAccountIDs:        conv.MessageAccountIDs,
			StarredMessageID:         conv.StarredMessageID,
			Participants:             conv.Participants,
			RecipientParticipants:    conv.RecipientParticipants,
			Count:                    conv.Count,
			IsRead:                   conv.IsRead,
			HasAttachments:           conv.HasAttachments,
			AttachmentNames:          conv.AttachmentNames,
			AttachmentMatches:        conv.AttachmentMatches,
			AttachmentContentMatched: conv.AttachmentContentMatched,
			Snippet:                  conv.Snippet,
			MatchTerms:               conv.MatchTerms,
			MatchQueryTerms:          conv.MatchQueryTerms,
			SnoozedUntil:             timeString(conv.SnoozedUntil),
			ListDate:                 timeString(conv.ListDate),
		})
	}
	return out
}

func (s *Server) apiThreadMessages(ctx context.Context, userID int64, views []threadMessageView) []apiThreadMessage {
	return s.apiThreadMessagesTimed(ctx, userID, views, nil)
}

func (s *Server) apiThreadMessagesTimed(ctx context.Context, userID int64, views []threadMessageView, timing *searchTiming) []apiThreadMessage {
	out := make([]apiThreadMessage, 0, len(views))
	attachmentPreviewEnabled := s.pluginEnabled(ctx, plugins.AttachmentPreview)
	backendPlugins, _ := s.enabledBackendPlugins(ctx)
	messageIDs := make([]int64, 0, len(views))
	for _, view := range views {
		messageIDs = append(messageIDs, view.Message.ID)
	}
	messageAnnotations := s.pluginMessageAnnotations(ctx, userID, messageIDs, backendPlugins)
	// Which of these messages carried an Autocrypt header, so the client can gate
	// its per-message key-import probe instead of fetching every full source.
	// This lookup must not fail the thread, but a nil map on error would set the
	// flag false for every message and silently suppress the probe thread-wide —
	// the opposite of falling back. So on error the flag is forced true for all
	// messages, which restores the prior behaviour (the client probes each), at
	// the cost of the extra fetches only for the duration of the fault.
	autocryptHeaders, autocryptHeaderErr := s.store.MessagesWithAutocryptHeaderForUser(ctx, userID, messageIDs)
	if autocryptHeaderErr != nil {
		log.Printf("thread autocrypt-header lookup failed user_id=%d messages=%d: %v", userID, len(messageIDs), autocryptHeaderErr)
	}
	bimiEnabled := s.pluginEnabled(ctx, plugins.BIMIBrandIcons)
	gravatarEnabled := s.pluginEnabled(ctx, plugins.GravatarSenderIcons)
	var userDB *sql.DB
	if bimiEnabled || gravatarEnabled {
		userDB, _ = s.store.UserDB(ctx, userID)
	}
	senderVisualOpts := senderVisualOptions{
		userDB:          userDB,
		bimiEnabled:     bimiEnabled,
		gravatarEnabled: gravatarEnabled,
		cache:           map[string]senderVisualCacheEntry{},
	}
	s.preloadSenderVisualOptions(ctx, userID, views, &senderVisualOpts, timing)
	for _, view := range views {
		atts := make([]apiAttachment, 0, len(view.Attachments))
		for _, att := range view.Attachments {
			name := attachmentDisplayName(att)
			nameMatched := stringInSliceFold(name, view.AttachmentMatches)
			contentMatched := view.AttachmentContentMatched
			var matchTerms []string
			if nameMatched || contentMatched {
				matchTerms = view.AttachmentMatchTerms
			}
			var preview *apiAttachmentPreview
			if attachmentPreviewEnabled {
				preview = s.attachmentPreview(att)
			}
			attachmentActions := s.pluginAttachmentActions(ctx, backendPlugins, att)
			atts = append(atts, apiAttachment{
				ID:                    att.ID,
				Filename:              att.Filename,
				ContentType:           att.ContentType,
				Size:                  att.Size,
				DownloadURL:           fmt.Sprintf("/attachments/%d/download", att.ID),
				Matched:               nameMatched || contentMatched,
				ContentMatched:        contentMatched,
				MatchTerms:            matchTerms,
				Actions:               attachmentActions,
				PGPPublicKeyCandidate: hasAttachmentAction(attachmentActions, "pgp-public-key-import"),
				Preview:               preview,
			})
		}
		var senderVisual *apiSenderVisual
		stop := func() {}
		if timing != nil {
			stop = timing.measure(&timing.senderVisual)
		}
		if visual, ok := s.senderVisualWithOptions(ctx, userID, view.SenderEmail, view.SenderVerified, senderVisualOpts); ok {
			v := visual
			senderVisual = &v
		}
		stop()
		fullDoc := ""
		if timing != nil {
			stop = timing.measure(&timing.bodyDoc)
		}
		if view.HasHiddenQuoted {
			fullHTML := view.Message.BodyHTML
			if view.ImagesAllowed {
				fullHTML = remoteimages.ReplaceCached(fullHTML, s.remoteImageURLs(ctx, userID, fullHTML, view.ImageBlockRules))
			}
			fullDoc = emailDocumentWithInlineAttachments(fullHTML, view.Message.BodyText, view.ImagesAllowed, view.ImageBlockRules, view.InlineAttachments)
		}
		bodyHTML := view.DisplayBodyHTML
		if view.ImagesAllowed {
			bodyHTML = remoteimages.ReplaceCached(bodyHTML, s.remoteImageURLs(ctx, userID, bodyHTML, view.ImageBlockRules))
		}
		bodyDoc := emailDocumentWithInlineAttachments(bodyHTML, view.DisplayBodyText, view.ImagesAllowed, view.ImageBlockRules, view.InlineAttachments)
		stop()
		apiMsg := apiMessageFromRecord(view.Message, view.Snippet)
		apiMsg.Annotations = messageAnnotations[view.Message.ID]
		out = append(out, apiThreadMessage{
			Message:            apiMsg,
			Attachments:        atts,
			HeaderDetails:      apiHeaderDetails(view.HeaderDetails),
			SecurityIndicators: apiMessageSecurityIndicatorsFrom(view.SecurityIndicators),
			OneClickUnsub:      view.OneClickUnsub,
			OneClickSentAt:     timeString(view.OneClickSentAt),
			SenderName:         view.SenderName,
			SenderEmail:        view.SenderEmail,
			SenderInitial:      view.SenderInitial,
			SenderVerified:     view.SenderVerified,
			SenderVisual:       senderVisual,
			RecipientLine:      view.RecipientLine,
			Snippet:            view.Snippet,
			BodyDoc:            bodyDoc,
			FullBodyDoc:        fullDoc,
			HasHiddenQuoted:    view.HasHiddenQuoted,
			HasDisplayBody:     view.HasDisplayBody,
			BodyPreviewOnly:    view.BodyPreviewOnly,
			HasRemoteImages:    view.HasRemoteImages,
			ImagesAllowed:      view.ImagesAllowed,
			ImageTrustRefused:  view.ImageTrustRefused,
			Expanded:           view.Expanded,
			ReplySubject:       replySubject(view.Message.Subject),
			CanReplyAll:        view.CanReplyAll,
			HasAutocryptHeader: autocryptHeaderErr != nil || autocryptHeaders[view.Message.ID],
			CopyIDs:            view.CopyIDs,
			FolderCopyIDs:      view.FolderCopyIDs,
			HasCalendar:        view.HasCalendar,
		})
	}
	// The parcel a message named is attached after the loop for the same reason
	// the annotations are looked up before it: one query for the thread rather
	// than one per message.
	shipments := s.messageShipments(ctx, userID, messageIDs)
	invoices := s.messageInvoices(ctx, userID, messageIDs)
	trips := s.messageTrips(ctx, userID, messageIDs)
	for i := range out {
		out[i].Message.Shipment = shipments[out[i].Message.ID]
		out[i].Message.Invoice = invoices[out[i].Message.ID]
		out[i].Message.Trip = trips[out[i].Message.ID]
	}
	return out
}

func apiMessageSecurityIndicatorsFrom(indicators messageSecurityIndicators) *apiMessageSecurityIndicators {
	reported := apiReportedAuthenticationFrom(indicators.ReportedAuthentication)
	signals := make([]apiMessageSecuritySignal, 0, len(indicators.Signals))
	for _, signal := range indicators.Signals {
		if signal.Kind == "" {
			continue
		}
		signals = append(signals, apiMessageSecuritySignal{
			Kind:        signal.Kind,
			DisplayHost: signal.DisplayHost,
			TargetHost:  signal.TargetHost,
			Scheme:      signal.Scheme,
		})
	}
	if reported == nil && len(signals) == 0 {
		return nil
	}
	return &apiMessageSecurityIndicators{ReportedAuthentication: reported, Signals: signals}
}

func apiReportedAuthenticationFrom(reported reportedAuthentication) *apiReportedAuthentication {
	toAPI := func(value *reportedAuthenticationResult) *apiReportedAuthenticationResult {
		if value == nil || value.Result == "" || value.Source == "" {
			return nil
		}
		return &apiReportedAuthenticationResult{Result: value.Result, Source: value.Source}
	}
	out := &apiReportedAuthentication{SPF: toAPI(reported.SPF), DKIM: toAPI(reported.DKIM), DMARC: toAPI(reported.DMARC)}
	if out.SPF == nil && out.DKIM == nil && out.DMARC == nil {
		return nil
	}
	return out
}

func (s *Server) pluginAttachmentActions(ctx context.Context, backendPlugins []plugins.BackendPlugin, att store.Attachment) []apiAttachmentAction {
	info := plugins.AttachmentInfo{
		ID:          att.ID,
		Filename:    attachmentDisplayName(att),
		ContentType: att.ContentType,
		Size:        att.Size,
		Inline:      att.IsInline,
	}
	var out []apiAttachmentAction
	for _, backendPlugin := range backendPlugins {
		provider, ok := backendPlugin.(plugins.AttachmentActionProvider)
		if !ok {
			continue
		}
		for _, action := range provider.AttachmentActions(ctx, s, info) {
			out = append(out, apiAttachmentAction{
				PluginID: backendPlugin.ID(),
				Kind:     action.Kind,
				Label:    action.Label,
				Metadata: action.Metadata,
			})
		}
	}
	return out
}

func hasAttachmentAction(actions []apiAttachmentAction, kind string) bool {
	for _, action := range actions {
		if action.Kind == kind {
			return true
		}
	}
	return false
}

func apiContactFromStore(c store.Contact) apiContact {
	out := apiContact{
		ID:             c.ID,
		NamePrefix:     c.NamePrefix,
		GivenName:      c.GivenName,
		AdditionalName: c.AdditionalName,
		FamilyName:     c.FamilyName,
		NameSuffix:     c.NameSuffix,
		DisplayName:    c.DisplayName,
		Nickname:       c.Nickname,
		Organization:   c.Organization,
		Department:     c.Department,
		JobTitle:       c.JobTitle,
		Birthday:       c.Birthday,
		Notes:          c.Notes,
		Categories:     c.Categories,
		IsMe:           c.IsMe,
		IsPrimary:      c.IsPrimary,
		Source:         contactSource(c),
		Emails:         make([]apiContactEmail, 0, len(c.Emails)),
		Phones:         make([]apiContactPhone, 0, len(c.Phones)),
		Addresses:      make([]apiContactAddress, 0, len(c.Addresses)),
		URLs:           make([]apiContactURL, 0, len(c.URLs)),
	}
	if c.IsGoogleContact() {
		out.GoogleConnectionID = c.GoogleConnectionID
	}
	if c.Icon != nil {
		out.IconURL = fmt.Sprintf("/contacts/%d/icon", c.ID)
	}
	for _, email := range c.Emails {
		out.Emails = append(out.Emails, apiContactEmail{ID: email.ID, Label: email.Label, Email: email.Email, IsPrimary: email.IsPrimary})
	}
	for _, phone := range c.Phones {
		out.Phones = append(out.Phones, apiContactPhone{ID: phone.ID, Label: phone.Label, Number: phone.Number, IsPrimary: phone.IsPrimary})
	}
	for _, addr := range c.Addresses {
		out.Addresses = append(out.Addresses, apiContactAddress{
			ID: addr.ID, Label: addr.Label, Street: addr.Street, Locality: addr.Locality, Region: addr.Region,
			PostalCode: addr.PostalCode, Country: addr.Country, IsPrimary: addr.IsPrimary,
		})
	}
	for _, url := range c.URLs {
		out.URLs = append(out.URLs, apiContactURL{ID: url.ID, Label: url.Label, URL: url.URL, IsPrimary: url.IsPrimary})
	}
	return out
}

func apiContactsFromStore(contacts []store.Contact) []apiContact {
	out := make([]apiContact, 0, len(contacts))
	for _, contact := range contacts {
		out = append(out, apiContactFromStore(contact))
	}
	return out
}

func apiHeaderDetails(details []messageHeaderDetail) []apiHeaderItem {
	out := make([]apiHeaderItem, 0, len(details))
	for _, detail := range details {
		out = append(out, apiHeaderItem{Label: detail.Label, Value: detail.Value})
	}
	return out
}

func apiSyncRunPtr(run *store.SyncRun) *apiSyncRun {
	if run == nil {
		return nil
	}
	out := apiSyncRunFrom(*run)
	return &out
}

func apiSyncRunFrom(run store.SyncRun) apiSyncRun {
	return apiSyncRun{
		ID:                 run.ID,
		AccountID:          run.AccountID,
		Status:             run.Status,
		StartedAt:          timeString(run.StartedAt),
		FinishedAt:         timeString(run.FinishedAt),
		UpdatedAt:          timeString(run.UpdatedAt),
		MessagesSeen:       run.MessagesSeen,
		MessagesStored:     run.MessagesStored,
		MessagesSkipped:    run.MessagesSkipped,
		NewMessages:        run.NewMessages,
		LatestNewFrom:      run.LatestNewFrom,
		LatestNewSubject:   run.LatestNewSubject,
		LatestNewMessageID: run.LatestNewMessageID,
		MessagesTotal:      run.MessagesTotal,
		MailboxesDone:      run.MailboxesDone,
		MailboxesTotal:     run.MailboxesTotal,
		CurrentMailbox:     run.CurrentMailbox,
		CurrentUID:         run.CurrentUID,
		Error:              run.Error,
	}
}

func apiSyncRuns(runs []store.SyncRun) []apiSyncRun {
	out := make([]apiSyncRun, 0, len(runs))
	for _, run := range runs {
		out = append(out, apiSyncRunFrom(run))
	}
	return out
}

func apiSyncFolders(views []syncFolderView) []apiSyncFolder {
	out := make([]apiSyncFolder, 0, len(views))
	for _, view := range views {
		out = append(out, apiSyncFolder{
			Mailbox:    apiMailboxFromSummary(view.Mailbox),
			IsRunning:  view.IsRunning,
			LastRun:    apiSyncRunPtr(view.LastRun),
			CanSyncNow: view.CanSyncNow,
		})
	}
	return out
}

func apiFolderProgressFromViews(views []syncFolderView) []apiFolderProgress {
	out := make([]apiFolderProgress, 0, len(views))
	for _, view := range views {
		box := view.Mailbox
		out = append(out, apiFolderProgress{
			MailboxID:          box.ID,
			MessageCount:       box.MessageCount,
			UnreadCount:        box.UnreadCount,
			LastUID:            box.LastUID,
			RemoteMessageCount: box.RemoteMessageCount,
			RemoteUnreadCount:  box.RemoteUnreadCount,
			RemoteUIDNext:      box.RemoteUIDNext,
			SyncPercent:        box.SyncPercent,
			LocalMessageCount:  box.LocalMessageCount,
			CachedMessageCount: box.CachedMessageCount,
			LocalSyncPercent:   box.LocalSyncPercent,
			SearchIndexedCount: box.SearchIndexedCount,
			SearchIndexTotal:   box.SearchIndexTotal,
			SearchIndexPercent: box.SearchIndexPercent,
			SearchIndexPurged:  box.SearchIndexPurged,
			SearchIndexKnown:   box.SearchIndexKnown,
			IsRunning:          view.IsRunning,
		})
	}
	return out
}

func apiPluginSettings(settings []store.PluginSetting) []apiPluginSetting {
	out := make([]apiPluginSetting, 0, len(settings))
	for _, setting := range settings {
		out = append(out, apiPluginSetting{
			ID:               setting.ID,
			Name:             setting.Name,
			Description:      setting.Description,
			Enabled:          setting.Enabled,
			EnabledByDefault: setting.EnabledByDefault,
			Heavy:            setting.Heavy,
			Experimental:     setting.Experimental,
		})
	}
	return out
}

func (s *Server) apiAdminPluginSettings(settings []store.PluginSetting) []apiPluginSetting {
	out := apiPluginSettings(settings)
	for i := range out {
		out[i].BackendError = s.backendPluginFailure(out[i].ID)
	}
	return out
}

func timeString(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Local().Format(time.RFC3339)
}

func shortDateString(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	local := t.Local()
	now := time.Now().Local()
	if local.Year() == now.Year() && local.YearDay() == now.YearDay() {
		return local.Format("3:04 PM")
	}
	if local.Year() == now.Year() {
		return local.Format("Jan 2")
	}
	return local.Format("1/2/06")
}
