package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"rolltop/backend/mailparse"
)

// shipmentTestMessage stores one message so a shipment has mail to hang off.
func shipmentTestMessage(t *testing.T, ctx context.Context, db *Store, user User, account MailAccount,
	mailbox Mailbox, uid uint32, subject string, date time.Time,
) MessageRecord {
	t.Helper()
	raw := []byte(fmt.Sprintf("Message-ID: <parcel-%d@example.test>\r\nSubject: %s\r\n\r\nBody\r\n", uid, subject))
	messageID := fmt.Sprintf("<parcel-%d@example.test>", uid)
	fingerprint := MessageArrivalFingerprint(raw, messageID, date, int64(len(raw)))
	path := fmt.Sprintf("users/%d/shipment-tests/uid-%d.eml", user.ID, uid)
	blob, err := db.CreateBlob(ctx, BlobRecord{UserID: user.ID, Kind: "message", Path: path,
		SHA256: fingerprint.RawSHA256, Size: int64(len(raw))})
	if err != nil {
		t.Fatal(err)
	}
	message, err := db.CreateMessage(ctx, CreateMessage{
		UserID: user.ID, AccountID: account.ID, MailboxID: mailbox.ID, BlobID: blob.ID,
		MessageIDHeader: messageID, CanonicalSHA256: fingerprint.CanonicalSHA256,
		MessageIDHash: fingerprint.MessageIDHash, ThreadKey: messageID,
		Subject: subject, FromAddr: "noreply@dhl.de", Date: date,
		InternalDate: date, UID: uid, UIDValidity: mailbox.UIDValidity,
		Size: fingerprint.Size, BlobPath: path,
	})
	if err != nil {
		t.Fatal(err)
	}
	return message
}

func shipmentTestSetup(t *testing.T, email string) (*Store, context.Context, User, MailAccount, Mailbox) {
	t.Helper()
	ctx := context.Background()
	db := openArrivalTestStore(t)
	t.Cleanup(func() { db.Close() })
	user := createPendingMoveTestUser(t, ctx, db, email)
	account := createPendingMoveTestAccount(t, ctx, db, user, "primary")
	mailbox := arrivalTestMailbox(t, ctx, db, user, account, "INBOX", 42)
	return db, ctx, user, account, mailbox
}

// The shop's dispatch note and the carrier's own mail name the same number, and
// that has to be one parcel with both mails behind it.
func TestReplaceMessageShipmentsMergesMessagesOntoOneParcel(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-merge@example.test")
	shipped := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	arriving := time.Date(2026, 9, 3, 7, 0, 0, 0, time.UTC)

	first := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Bestellung versendet", shipped)
	if err := db.ReplaceMessageShipments(ctx, user.ID, first.ID, shipped.Unix(), []mailparse.DeliveryNotice{{
		Carrier: "dhl", TrackingNumber: "00340434212345678901", Status: mailparse.DeliveryAnnounced,
	}}); err != nil {
		t.Fatal(err)
	}
	second := shipmentTestMessage(t, ctx, db, user, account, mailbox, 2, "Ihr Paket kommt heute", arriving)
	if err := db.ReplaceMessageShipments(ctx, user.ID, second.ID, arriving.Unix(), []mailparse.DeliveryNotice{{
		Carrier: "dhl", TrackingNumber: "00340434212345678901", ExpectedDate: "2026-09-03",
		WindowStart: "10:12", WindowEnd: "13:12", Status: mailparse.DeliveryOutForDelivery,
	}}); err != nil {
		t.Fatal(err)
	}

	shipments, err := db.ListShipments(ctx, user.ID, "2026-09-03")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 1 {
		t.Fatalf("want one parcel, got %d", len(shipments))
	}
	parcel := shipments[0]
	if parcel.ExpectedDate != "2026-09-03" || parcel.Status != mailparse.DeliveryOutForDelivery {
		t.Errorf("parcel = %+v, want the later message's day and status", parcel)
	}
	if parcel.WindowStart != "10:12" || parcel.WindowEnd != "13:12" {
		t.Errorf("window = %q..%q", parcel.WindowStart, parcel.WindowEnd)
	}
	if len(parcel.Messages) != 2 {
		t.Fatalf("want both messages behind the parcel, got %d", len(parcel.Messages))
	}
	if parcel.Messages[0].MessageID != second.ID {
		t.Errorf("messages are not newest first: %+v", parcel.Messages)
	}

	expected, err := db.ShipmentsExpectedOn(ctx, user.ID, "2026-09-03")
	if err != nil {
		t.Fatal(err)
	}
	if expected.Count != 1 {
		t.Errorf("count for the day = %d, want 1", expected.Count)
	}
	if expected.Carrier != "dhl" {
		t.Errorf("carrier = %q, want the single parcel's own", expected.Carrier)
	}
}

// The backfill reads mail newest-first, so an older message is read after a
// newer one routinely. It must not undo what the newer one established.
func TestReplaceMessageShipmentsIgnoresOlderClaims(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-order@example.test")
	early := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	late := time.Date(2026, 9, 3, 16, 0, 0, 0, time.UTC)

	delivered := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Zugestellt", late)
	if err := db.ReplaceMessageShipments(ctx, user.ID, delivered.ID, late.Unix(), []mailparse.DeliveryNotice{{
		Carrier: "gls", TrackingNumber: "12345678901", ExpectedDate: "2026-09-03", Status: mailparse.DeliveryDelivered,
	}}); err != nil {
		t.Fatal(err)
	}
	announced := shipmentTestMessage(t, ctx, db, user, account, mailbox, 2, "Versendet", early)
	if err := db.ReplaceMessageShipments(ctx, user.ID, announced.ID, early.Unix(), []mailparse.DeliveryNotice{{
		Carrier: "gls", TrackingNumber: "12345678901", ExpectedDate: "2026-09-05", Status: mailparse.DeliveryAnnounced,
	}}); err != nil {
		t.Fatal(err)
	}

	shipments, err := db.ListShipments(ctx, user.ID, "2026-09-03")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 1 {
		t.Fatalf("want one parcel, got %d", len(shipments))
	}
	if shipments[0].Status != mailparse.DeliveryDelivered || shipments[0].ExpectedDate != "2026-09-03" {
		t.Errorf("an older message overwrote a newer one: %+v", shipments[0])
	}
	// It is still evidence for the parcel, though.
	if len(shipments[0].Messages) != 2 {
		t.Errorf("want both messages linked, got %d", len(shipments[0].Messages))
	}
	// A delivered parcel is not what "coming today" means.
	expected, err := db.ShipmentsExpectedOn(ctx, user.ID, "2026-09-03")
	if err != nil {
		t.Fatal(err)
	}
	if expected.Count != 0 {
		t.Errorf("count = %d, want 0 for a parcel that has arrived", expected.Count)
	}
}

// Re-reading a message under a new generation replaces what it said rather than
// adding to it, and stamps it either way.
func TestReplaceMessageShipmentsReplacesAndStamps(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-restamp@example.test")
	date := time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC)
	message := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Versand", date)

	pending, err := db.ListMessagesNeedingDeliveryScan(ctx, user.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != message.ID {
		t.Fatalf("want the new message pending a scan, got %+v", pending)
	}
	if err := db.ReplaceMessageShipments(ctx, user.ID, message.ID, date.Unix(), []mailparse.DeliveryNotice{{
		Carrier: "ups", TrackingNumber: "1Z999AA10123456784", Status: mailparse.DeliveryAnnounced,
	}}); err != nil {
		t.Fatal(err)
	}
	if pending, err = db.ListMessagesNeedingDeliveryScan(ctx, user.ID, 10); err != nil {
		t.Fatal(err)
	} else if len(pending) != 0 {
		t.Errorf("a scanned message is still pending: %+v", pending)
	}
	// A second reading that finds nothing detaches the message, which is what
	// keeps a corrected rule from leaving its old answer behind.
	if err := db.ReplaceMessageShipments(ctx, user.ID, message.ID, date.Unix(), nil); err != nil {
		t.Fatal(err)
	}
	shipments, err := db.ListShipments(ctx, user.ID, "2026-09-02")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 0 {
		t.Errorf("a parcel with no message left is still listed: %+v", shipments)
	}
}

// A message that names a number without saying whose it is still describes a
// parcel, and an empty carrier is its own identity rather than a wildcard.
func TestReplaceMessageShipmentsKeepsUnclaimedNumbersApart(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-unclaimed@example.test")
	date := time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC)
	message := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Versand", date)
	if err := db.ReplaceMessageShipments(ctx, user.ID, message.ID, date.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "", TrackingNumber: "12345678901", ExpectedDate: "2026-09-02", Status: mailparse.DeliveryAnnounced},
		{Carrier: "dpd", TrackingNumber: "12345678901", ExpectedDate: "2026-09-02", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}
	shipments, err := db.ListShipments(ctx, user.ID, "2026-09-02")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 2 {
		t.Fatalf("want two parcels, got %d: %+v", len(shipments), shipments)
	}
}

func TestListShipmentsRejectsAMalformedDay(t *testing.T) {
	db, ctx, user, _, _ := shipmentTestSetup(t, "parcel-day@example.test")
	if _, err := db.ListShipments(ctx, user.ID, "3. September"); err == nil {
		t.Fatal("want an error for a day that is not YYYY-MM-DD")
	}
}

// The message list asks for a whole page at once, and a message that named
// several parcels still has to render as one row.
func TestShipmentsForMessagesSummarizesPerMessage(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-rows@example.test")
	date := time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC)
	many := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Zwei Pakete", date)
	none := shipmentTestMessage(t, ctx, db, user, account, mailbox, 2, "Newsletter", date)
	if err := db.ReplaceMessageShipments(ctx, user.ID, many.ID, date.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "dhl", TrackingNumber: "00340434212345678901", ExpectedDate: "2026-09-05", Status: mailparse.DeliveryAnnounced},
		{Carrier: "dhl", TrackingNumber: "00340434212345678902", ExpectedDate: "2026-09-03", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.ReplaceMessageShipments(ctx, user.ID, none.ID, date.Unix(), nil); err != nil {
		t.Fatal(err)
	}

	found, err := db.ShipmentsForMessages(ctx, user.ID, []int64{many.ID, none.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := found[none.ID]; ok {
		t.Error("a message that named no parcel came back with one")
	}
	summary, ok := found[many.ID]
	if !ok {
		t.Fatal("the message that named two parcels came back with none")
	}
	if summary.Count != 2 {
		t.Errorf("count = %d, want 2", summary.Count)
	}
	// The nearest day is the one the row shows.
	if summary.ExpectedDate != "2026-09-03" {
		t.Errorf("expected date = %q, want the nearer of the two", summary.ExpectedDate)
	}
}

// A parcel still coming outranks one that has arrived, whatever their days say.
func TestShipmentsForMessagesPrefersAnOpenParcel(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-open@example.test")
	date := time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC)
	message := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Sammelmail", date)
	if err := db.ReplaceMessageShipments(ctx, user.ID, message.ID, date.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "gls", TrackingNumber: "11111111111", ExpectedDate: "2026-09-01", Status: mailparse.DeliveryDelivered},
		{Carrier: "gls", TrackingNumber: "22222222222", ExpectedDate: "2026-09-09", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}
	found, err := db.ShipmentsForMessages(ctx, user.ID, []int64{message.ID})
	if err != nil {
		t.Fatal(err)
	}
	if found[message.ID].TrackingNumber != "22222222222" {
		t.Errorf("row shows %+v, want the parcel that has not arrived", found[message.ID])
	}
}

func TestShipmentsForMessagesIsUserScoped(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-scope@example.test")
	other := createPendingMoveTestUser(t, ctx, db, "parcel-scope-other@example.test")
	date := time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC)
	message := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Versand", date)
	if err := db.ReplaceMessageShipments(ctx, user.ID, message.ID, date.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "dpd", TrackingNumber: "12345678901234", ExpectedDate: "2026-09-03", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}
	found, err := db.ShipmentsForMessages(ctx, other.ID, []int64{message.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 0 {
		t.Errorf("another reader's message id returned %+v", found)
	}
	shipments, err := db.ListShipments(ctx, other.ID, "2026-09-03")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 0 {
		t.Errorf("another reader's parcels are listed: %+v", shipments)
	}
}

// A re-reading that finds nothing detaches the message, and does so for the
// whole batch in one statement rather than one transaction per message.
func TestClearMessageShipmentsDetachesAndStamps(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-clear@example.test")
	date := time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC)
	first := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Versand", date)
	second := shipmentTestMessage(t, ctx, db, user, account, mailbox, 2, "Newsletter", date)
	if err := db.ReplaceMessageShipments(ctx, user.ID, first.ID, date.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "dhl", TrackingNumber: "00340434212345678901", ExpectedDate: "2026-09-02", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.ClearMessageShipments(ctx, user.ID, []int64{first.ID, second.ID}); err != nil {
		t.Fatal(err)
	}
	shipments, err := db.ListShipments(ctx, user.ID, "2026-09-02")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 0 {
		t.Errorf("a detached parcel is still listed: %+v", shipments)
	}
	pending, err := db.ListMessagesNeedingDeliveryScan(ctx, user.ID, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Errorf("cleared messages are still pending a scan: %+v", pending)
	}
}

// An unreadable message keeps what an earlier reading found. Blob retention
// prunes raw mail, so clearing here would throw a parcel away on the first pass
// after its message aged out.
func TestMarkMessagesDeliveryScannedKeepsWhatWasFound(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-unreadable@example.test")
	date := time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC)
	message := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Versand", date)
	if err := db.ReplaceMessageShipments(ctx, user.ID, message.ID, date.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "dhl", TrackingNumber: "00340434212345678901", ExpectedDate: "2026-09-02", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkMessagesDeliveryScanned(ctx, user.ID, []int64{message.ID}); err != nil {
		t.Fatal(err)
	}
	shipments, err := db.ListShipments(ctx, user.ID, "2026-09-02")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 1 {
		t.Errorf("stamping an unreadable message dropped its parcel: %+v", shipments)
	}
}

// An undated parcel ages by the date of the mail that announced it. Reading an
// old mailbox writes those rows today, and by the row's age every parcel ever
// shipped would sit in the undated group for two months.
func TestListShipmentsAgesUndatedParcelsByTheMessageDate(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-aging@example.test")
	old := time.Date(2024, 3, 4, 9, 0, 0, 0, time.UTC)
	message := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Versandbestätigung von 2024", old)
	if err := db.ReplaceMessageShipments(ctx, user.ID, message.ID, old.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "hermes", TrackingNumber: "11223344556677", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}
	shipments, err := db.ListShipments(ctx, user.ID, "2026-09-03")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 0 {
		t.Errorf("a parcel announced two years ago is listed as still coming: %+v", shipments)
	}
}

// The case the reader is left with: a parcel from weeks ago that the carrier
// never reported delivered. Saying so must take it off the open list, and must
// survive the mail continuing to say what it always said.
func TestSetShipmentManualStatusOutranksTheMail(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-manual@example.test")
	date := time.Date(2026, 8, 20, 9, 0, 0, 0, time.UTC)
	message := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Ihr Paket ist unterwegs", date)
	if err := db.ReplaceMessageShipments(ctx, user.ID, message.ID, date.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "dhl", TrackingNumber: "00340434212345678901", ExpectedDate: "2026-08-21", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}
	shipments, err := db.ListShipments(ctx, user.ID, "2026-08-28")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 1 || shipments[0].EffectiveStatus() != mailparse.DeliveryAnnounced {
		t.Fatalf("want one open parcel, got %+v", shipments)
	}

	updated, err := db.SetShipmentManualStatus(ctx, user.ID, shipments[0].ID, ShipmentManualDelivered)
	if err != nil {
		t.Fatal(err)
	}
	if updated.EffectiveStatus() != mailparse.DeliveryDelivered {
		t.Errorf("effective status = %q after the reader said it arrived", updated.EffectiveStatus())
	}
	if updated.Status != mailparse.DeliveryAnnounced {
		t.Errorf("the mail's own answer was overwritten: %q", updated.Status)
	}
	expected, err := db.ShipmentsExpectedOn(ctx, user.ID, "2026-08-21")
	if err != nil {
		t.Fatal(err)
	}
	if expected.Count != 0 {
		t.Errorf("a parcel the reader marked arrived is still expected: %d", expected.Count)
	}

	// Taking the correction back returns the carrier's answer, not a stale one.
	reverted, err := db.SetShipmentManualStatus(ctx, user.ID, shipments[0].ID, ShipmentManualNone)
	if err != nil {
		t.Fatal(err)
	}
	if reverted.EffectiveStatus() != mailparse.DeliveryAnnounced {
		t.Errorf("effective status = %q after taking the correction back", reverted.EffectiveStatus())
	}
}

// A number that was never a parcel goes away entirely -- from the list, from
// the header count, and from the message rows that named it.
func TestSetShipmentManualStatusDismissedHidesItEverywhere(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-dismiss@example.test")
	date := time.Date(2026, 9, 3, 9, 0, 0, 0, time.UTC)
	message := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Rechnung", date)
	if err := db.ReplaceMessageShipments(ctx, user.ID, message.ID, date.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "", TrackingNumber: "12345678901", ExpectedDate: "2026-09-03", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}
	shipments, err := db.ListShipments(ctx, user.ID, "2026-09-03")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 1 {
		t.Fatalf("want one parcel to dismiss, got %d", len(shipments))
	}
	if _, err := db.SetShipmentManualStatus(ctx, user.ID, shipments[0].ID, ShipmentManualDismissed); err != nil {
		t.Fatal(err)
	}
	if shipments, err = db.ListShipments(ctx, user.ID, "2026-09-03"); err != nil {
		t.Fatal(err)
	} else if len(shipments) != 0 {
		t.Errorf("a dismissed parcel is still listed: %+v", shipments)
	}
	expected, err := db.ShipmentsExpectedOn(ctx, user.ID, "2026-09-03")
	if err != nil {
		t.Fatal(err)
	}
	if expected.Count != 0 {
		t.Errorf("a dismissed parcel is still expected: %d", expected.Count)
	}
	found, err := db.ShipmentsForMessages(ctx, user.ID, []int64{message.ID})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 0 {
		t.Errorf("a dismissed parcel still marks its message: %+v", found)
	}
}

func TestSetShipmentManualStatusRefusesAnUnknownValueAndAStrangersParcel(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-manual-guard@example.test")
	other := createPendingMoveTestUser(t, ctx, db, "parcel-manual-guard-other@example.test")
	date := time.Date(2026, 9, 3, 9, 0, 0, 0, time.UTC)
	message := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Versand", date)
	if err := db.ReplaceMessageShipments(ctx, user.ID, message.ID, date.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "gls", TrackingNumber: "12345678901", ExpectedDate: "2026-09-03", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}
	shipments, err := db.ListShipments(ctx, user.ID, "2026-09-03")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.SetShipmentManualStatus(ctx, user.ID, shipments[0].ID, "erledigt"); err == nil {
		t.Error("an unknown manual status was accepted")
	}
	if _, err := db.SetShipmentManualStatus(ctx, other.ID, shipments[0].ID, ShipmentManualDelivered); !IsNotFound(err) {
		t.Errorf("another reader could correct this parcel: %v", err)
	}
}

// An undated parcel marked as arrived has to stay visible. The Rückgängig that
// takes the correction back lives on the row, so a row that disappears is a
// correction that cannot be undone.
func TestSetShipmentManualStatusKeepsAnUndatedParcelVisible(t *testing.T) {
	db, ctx, user, account, mailbox := shipmentTestSetup(t, "parcel-undated-manual@example.test")
	date := time.Date(2026, 8, 25, 9, 0, 0, 0, time.UTC)
	message := shipmentTestMessage(t, ctx, db, user, account, mailbox, 1, "Bestellung versandbereit", date)
	if err := db.ReplaceMessageShipments(ctx, user.ID, message.ID, date.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "hermes", TrackingNumber: "11223344556677", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}
	shipments, err := db.ListShipments(ctx, user.ID, "2026-08-28")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 1 {
		t.Fatalf("want the undated parcel listed, got %d", len(shipments))
	}
	if _, err := db.SetShipmentManualStatus(ctx, user.ID, shipments[0].ID, ShipmentManualDelivered); err != nil {
		t.Fatal(err)
	}
	shipments, err = db.ListShipments(ctx, user.ID, "2026-08-28")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 1 {
		t.Fatalf("the parcel vanished when it was marked arrived, leaving no way to undo it: %+v", shipments)
	}
	if shipments[0].EffectiveStatus() != mailparse.DeliveryDelivered {
		t.Errorf("effective status = %q", shipments[0].EffectiveStatus())
	}
	// And it is still undoable.
	reverted, err := db.SetShipmentManualStatus(ctx, user.ID, shipments[0].ID, ShipmentManualNone)
	if err != nil {
		t.Fatal(err)
	}
	if reverted.EffectiveStatus() != mailparse.DeliveryAnnounced {
		t.Errorf("undo left %q", reverted.EffectiveStatus())
	}
}

// Mail in a Junk folder is no evidence of a parcel. Reporting a fake delivery
// notice as spam has to take the parcel it invented off every read, while a
// parcel another, legitimate message also names stays.
func TestShipmentsIgnoreMailInJunk(t *testing.T) {
	db, ctx, user, account, inbox := shipmentTestSetup(t, "parcel-junk@example.test")
	junk := arrivalTestMailbox(t, ctx, db, user, account, "Junk", 43)
	handle, err := db.dataDB(ctx, user.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handle.ExecContext(ctx, `UPDATE mailboxes SET role = 'junk' WHERE user_id = ? AND id = ?`, user.ID, junk.ID); err != nil {
		t.Fatal(err)
	}
	date := time.Date(2026, 9, 3, 9, 0, 0, 0, time.UTC)
	phish := shipmentTestMessage(t, ctx, db, user, account, junk, 1, "Ihre DPD Sendung", date)
	if err := db.ReplaceMessageShipments(ctx, user.ID, phish.ID, date.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "dpd", TrackingNumber: "98168999926808372", ExpectedDate: "2026-09-03", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}
	genuine := shipmentTestMessage(t, ctx, db, user, account, inbox, 2, "Ihr Paket kommt", date)
	if err := db.ReplaceMessageShipments(ctx, user.ID, genuine.ID, date.Unix(), []mailparse.DeliveryNotice{
		{Carrier: "dhl", TrackingNumber: "00340434212345678901", ExpectedDate: "2026-09-03", Status: mailparse.DeliveryAnnounced},
	}); err != nil {
		t.Fatal(err)
	}

	shipments, err := db.ListShipments(ctx, user.ID, "2026-09-03")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipments) != 1 || shipments[0].Carrier != "dhl" {
		t.Fatalf("want only the real parcel listed, got %+v", shipments)
	}
	expected, err := db.ShipmentsExpectedOn(ctx, user.ID, "2026-09-03")
	if err != nil {
		t.Fatal(err)
	}
	if expected.Count != 1 || expected.Carrier != "dhl" {
		t.Errorf("want only the real parcel expected, got %+v", expected)
	}
	found, err := db.ShipmentsForMessages(ctx, user.ID, []int64{phish.ID, genuine.ID})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := found[phish.ID]; ok {
		t.Errorf("the junk message still carries a parcel: %+v", found[phish.ID])
	}
	if _, ok := found[genuine.ID]; !ok {
		t.Error("the real message lost its parcel")
	}
}
