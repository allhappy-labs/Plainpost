package postgres

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

// liveContentKeys is the test binary's one key provider: every repository a
// test opens seals under it, so a second repository on the same schema (a
// restart, a second process) opens what the first sealed.
var liveContentKeys = tenantkeystest.NewEphemeral()

// withLiveSealer gives repository the process-wide test sealer.
func withLiveSealer(repository *Repository) *Repository {
	repository.SetContentSealer(contentseal.New(liveContentKeys, repository.TenantOf))
	return repository
}

func liveContentDelta(logical identity.LogicalMailboxID, messageID, rawID, text, html string, expected uint64) mail.ProviderDelta {
	delta := testDelta(logical, 1, messageID, "thread-"+messageID, rawID, text, expected)
	delta.Messages[0].Body = text
	delta.Messages[0].TextBody = mail.BodyValue{State: mail.BodyComplete, Value: text}
	if html == "" {
		delta.Messages[0].HTMLBody = mail.BodyValue{State: mail.BodyAbsent}
	} else {
		delta.Messages[0].HTMLBody = mail.BodyValue{State: mail.BodyComplete, Value: html}
	}
	return delta
}

// commitLiveContent commits one message as the provider page after expected.
func commitLiveContent(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, expected uint64, messageID, rawID, text, html string) {
	t.Helper()
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, liveContentDelta(logical, messageID, rawID, text, html, expected)); err != nil {
		t.Fatalf("CommitProviderDelta(%s) = %v", messageID, err)
	}
}

func TestLiveIngestStoresNoPlaintextBody(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	const text, html = "CANARY-TEXT-7f3a", "<p>CANARY-HTML-7f3a</p>"
	commitLiveContent(t, repository, logical, 0, "m-canary", "raw-canary", text, html)
	var body string
	var htmlBody *string
	var bodySealed, htmlSealed []byte
	if err := repository.pool.QueryRow(ctx, "SELECT body,html_body,body_sealed,html_body_sealed FROM node_message_bodies WHERE account_id=$1 AND message_id='m-canary'", liveAccount.String()).Scan(&body, &htmlBody, &bodySealed, &htmlSealed); err != nil {
		t.Fatal(err)
	}
	if body != "" || htmlBody != nil || bodySealed == nil || htmlSealed == nil {
		t.Fatalf("stored body=%q html=%v body_sealed=%d html_sealed=%d bytes; want only sealed columns", body, htmlBody, len(bodySealed), len(htmlSealed))
	}
	for _, sealed := range [][]byte{bodySealed, htmlSealed} {
		if bytes.Contains(sealed, []byte("CANARY")) || bytes.Contains(sealed, []byte("7f3a")) {
			t.Fatal("a sealed column contains the canary")
		}
	}
	var inMessages int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_messages WHERE account_id=$1 AND body<>''", liveAccount.String()).Scan(&inMessages); err != nil || inMessages != 0 {
		t.Fatalf("node_messages rows with a body = %d, %v", inMessages, err)
	}
	message, err := repository.ReadMessage(ctx, liveAccount, "m-canary")
	if err != nil {
		t.Fatal(err)
	}
	if message.Body != text || message.TextBody.Value != text || message.TextBody.State != mail.BodyComplete || message.HTMLBody.Value != html || message.HTMLBody.State != mail.BodyComplete {
		t.Fatalf("ReadMessage bodies = %q %#v %#v", message.Body, message.TextBody, message.HTMLBody)
	}
	results, err := repository.Search(ctx, liveAccount, "canary-text-7f3a", 10)
	if err != nil || len(results) != 1 {
		t.Fatalf("Search(canary) = %#v, %v; want the message (index built from plaintext)", results, err)
	}
}

func TestLiveLegacyPlaintextBodyStillReads(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	commitLiveContent(t, repository, logical, 0, "m-legacy", "raw-legacy", "sealed text", "")
	if _, err := repository.pool.Exec(ctx, "UPDATE node_message_bodies SET body='old', body_sealed=NULL WHERE account_id=$1 AND message_id='m-legacy'", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	message, err := repository.ReadMessage(ctx, liveAccount, "m-legacy")
	if err != nil || message.Body != "old" || message.TextBody.Value != "old" {
		t.Fatalf("ReadMessage(legacy) = %q, %v; want old", message.Body, err)
	}
}

func TestLiveSwappedSealedBodyFailsToOpen(t *testing.T) {
	t.Run("rows", func(t *testing.T) {
		repository, logical := liveRepository(t)
		ctx := context.Background()
		commitLiveContent(t, repository, logical, 0, "m1", "raw-1", "first body", "")
		commitLiveContent(t, repository, logical, 1, "m2", "raw-2", "second body", "")
		if _, err := repository.pool.Exec(ctx, "UPDATE node_message_bodies SET body_sealed=(SELECT body_sealed FROM node_message_bodies WHERE account_id=$1 AND message_id='m1') WHERE account_id=$1 AND message_id='m2'", liveAccount.String()); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.ReadMessage(ctx, liveAccount, "m2"); !errors.Is(err, contentseal.ErrCorrupt) {
			t.Fatalf("ReadMessage(m2 with m1's body) = %v, want ErrCorrupt", err)
		}
		if message, err := repository.ReadMessage(ctx, liveAccount, "m1"); err != nil || message.Body != "first body" {
			t.Fatalf("ReadMessage(m1) = %q, %v", message.Body, err)
		}
	})
	t.Run("tenants", func(t *testing.T) {
		f := newTenantIsolationLive(t)
		ctx := context.Background()
		if _, err := f.owner.raw.Exec(ctx, `UPDATE node_message_bodies SET body_sealed=(SELECT body_sealed FROM node_message_bodies WHERE tenant_id=$1 AND account_id=$2 AND message_id='message-1')
			WHERE tenant_id=$3 AND account_id=$4 AND message_id='message-1'`, f.a.record.ID.String(), f.a.account.String(), f.b.record.ID.String(), f.b.account.String()); err != nil {
			t.Fatal(err)
		}
		if _, err := f.runtime.ReadMessage(f.b.ctx, f.b.account, "message-1"); !errors.Is(err, contentseal.ErrCorrupt) {
			t.Fatalf("B ReadMessage with A's body = %v, want ErrCorrupt", err)
		}
		if message, err := f.runtime.ReadMessage(f.a.ctx, f.a.account, "message-1"); err != nil || message.Body != "first" {
			t.Fatalf("A ReadMessage = %q, %v", message.Body, err)
		}
	})
}

func TestLiveUserRecordPayloadSealed(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	const payload = `{"name":"CANARY-REC"}`
	put(t, repository, "op-canary", userrecord.KindTemplate, "tpl-canary", payload)
	var stored, sealed []byte
	var deleted bool
	if err := repository.pool.QueryRow(ctx, "SELECT payload,payload_sealed,deleted FROM node_user_records WHERE account_id=$1 AND record_id='tpl-canary'", liveAccount.String()).Scan(&stored, &sealed, &deleted); err != nil {
		t.Fatal(err)
	}
	if stored != nil || sealed == nil || deleted || bytes.Contains(sealed, []byte("CANARY")) {
		t.Fatalf("stored payload=%q sealed=%d bytes deleted=%t; want only an opaque sealed payload", stored, len(sealed), deleted)
	}
	page, err := repository.UserRecordChanges(ctx, liveAccount, 0, 10)
	if err != nil || len(page.Records) != 1 || string(page.Records[0].Payload) != payload {
		t.Fatalf("UserRecordChanges = %#v, %v", page, err)
	}
	records, err := repository.UserRecordsOfKind(ctx, liveAccount, userrecord.KindTemplate)
	if err != nil || len(records) != 1 || string(records[0].Payload) != payload {
		t.Fatalf("UserRecordsOfKind = %#v, %v", records, err)
	}
	if _, err := repository.ApplyUserRecordWrite(ctx, liveAccount, userrecord.Write{OperationID: "op-canary-delete", Kind: userrecord.KindTemplate, RecordID: "tpl-canary", Device: userRecordDevice(t)}); err != nil {
		t.Fatal(err)
	}
	if err := repository.pool.QueryRow(ctx, "SELECT payload,payload_sealed,deleted FROM node_user_records WHERE account_id=$1 AND record_id='tpl-canary'", liveAccount.String()).Scan(&stored, &sealed, &deleted); err != nil {
		t.Fatal(err)
	}
	if stored != nil || sealed != nil || !deleted {
		t.Fatalf("deleted record payload=%q sealed=%d deleted=%t; want both NULL", stored, len(sealed), deleted)
	}
}

func TestLiveMailRuleReadsSealedPayload(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	const rule = `{"kind":"mail_rule.v1","id":"block"}`
	const status = `{"kind":"mail_rule_status.v1","ruleID":"block"}`
	put(t, repository, "op-rule", userrecord.KindMailRule, "block", rule)
	put(t, repository, "op-status", userrecord.KindMailRuleStatus, "block", status)
	apply := liveApplyPayload("run-sealed")
	putLiveApplyRequest(t, repository, "run-sealed", apply)
	var plain int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_user_records WHERE account_id=$1 AND (payload IS NOT NULL OR payload_sealed IS NULL)", liveAccount.String()).Scan(&plain); err != nil || plain != 0 {
		t.Fatalf("unsealed records = %d, %v", plain, err)
	}
	if payload, found, err := repository.RuleRecord(ctx, liveAccount, "block"); err != nil || !found || string(payload) != rule {
		t.Fatalf("RuleRecord = %q, %t, %v", payload, found, err)
	}
	if payload, found, err := repository.RuleStatusRecord(ctx, liveAccount, "block"); err != nil || !found || string(payload) != status {
		t.Fatalf("RuleStatusRecord = %q, %t, %v", payload, found, err)
	}
	var records [][]byte
	if err := repository.Transact(ctx, func(tx notification.EventTx) (err error) {
		records, err = repository.RuleRecordsTx(ctx, tx, liveAccount)
		return err
	}); err != nil || len(records) != 1 || string(records[0]) != rule {
		t.Fatalf("RuleRecordsTx = %q, %v", records, err)
	}
	requests, err := repository.PendingApplyRequests(ctx, liveAccount, time.Now().Add(time.Hour), 10)
	if err != nil || len(requests) != 1 || requests[0].RunID != "run-sealed" || !bytes.Equal(requests[0].Payload, apply) {
		t.Fatalf("PendingApplyRequests = %#v, %v", requests, err)
	}
}

func TestLiveNotificationPreviewSealed(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	event := notification.Event{ID: "e-canary", Kind: protocolnotification.KindSnoozeReturned, MailboxID: identity.EncodeLogicalMailboxID(logical), ThreadID: "t1", MessageID: "m1", Sender: "Back from snooze", Subject: "Lunch?", Preview: "CANARY-PREV"}
	if err := repository.Transact(ctx, func(tx notification.EventTx) error {
		return notification.EventPublisher{Sealer: repository.ContentSealer()}.PublishEvent(ctx, tx, liveAccount.String(), event)
	}); err != nil {
		t.Fatal(err)
	}
	var preview string
	var sealed []byte
	if err := repository.pool.QueryRow(ctx, "SELECT preview,preview_sealed FROM node_notification_events WHERE account_id=$1 AND event_id='e-canary'", liveAccount.String()).Scan(&preview, &sealed); err != nil {
		t.Fatal(err)
	}
	if preview != "" || sealed == nil || bytes.Contains(sealed, []byte("CANARY")) {
		t.Fatalf("stored preview=%q sealed=%d bytes; want only an opaque sealed preview", preview, len(sealed))
	}
	pending, err := repository.PendingNotificationEvents(ctx, liveAccount, 10)
	if err != nil || len(pending) != 1 || pending[0].Preview != "CANARY-PREV" {
		t.Fatalf("PendingNotificationEvents = %#v, %v", pending, err)
	}
	// A publisher without a sealer refuses a preview rather than storing it.
	unsealed := event
	unsealed.ID = "e-unsealed"
	if err := repository.Transact(ctx, func(tx notification.EventTx) error {
		return notification.EventPublisher{}.PublishEvent(ctx, tx, liveAccount.String(), unsealed)
	}); !errors.Is(err, tenantkeys.ErrUnavailable) {
		t.Fatalf("PublishEvent without a sealer = %v, want ErrUnavailable", err)
	}
}

func TestLiveContentKeysUnsetIsUnavailable(t *testing.T) {
	repository, _ := liveSchemaUnsealed(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	logical := logicalMailboxID(t, []byte("01234567890123456789012345678901"))
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, liveContentDelta(logical, "m-unset", "raw-unset", "text", "", 0)); !errors.Is(err, tenantkeys.ErrUnavailable) {
		t.Fatalf("CommitProviderDelta without a sealer = %v, want ErrUnavailable", err)
	}
	var messages, bodies int
	if err := repository.pool.QueryRow(ctx, "SELECT (SELECT count(*) FROM node_messages),(SELECT count(*) FROM node_message_bodies)").Scan(&messages, &bodies); err != nil || messages != 0 || bodies != 0 {
		t.Fatalf("rows written = %d messages, %d bodies, %v; want none", messages, bodies, err)
	}
	if _, err := repository.TenantOf(ctx); err != nil {
		t.Fatalf("TenantOf(single) = %v", err)
	}
	if _, err := repository.ApplyUserRecordWrite(ctx, liveAccount, userrecord.Write{OperationID: "op-unset", Kind: userrecord.KindTemplate, RecordID: "tpl", Payload: []byte(`{}`), Device: userRecordDevice(t)}); !errors.Is(err, tenantkeys.ErrUnavailable) {
		t.Fatalf("ApplyUserRecordWrite without a sealer = %v, want ErrUnavailable", err)
	}
}

func TestLiveTenantOfRefusesMultiWithoutTenant(t *testing.T) {
	_, schema := liveSchema(t)
	repository := openLiveSchemaRepository(t, schema, tenant.Multi, nil)
	if _, err := repository.TenantOf(context.Background()); !errors.Is(err, tenant.ErrNoTenant) {
		t.Fatalf("TenantOf(multi, no tenant) = %v, want ErrNoTenant", err)
	}
	id := tenant.NewID()
	if got, err := repository.TenantOf(tenant.WithID(context.Background(), id)); err != nil || got != id {
		t.Fatalf("TenantOf(multi, %s) = %s, %v", id, got, err)
	}
}

func TestLiveReadyRefusesP04SchemaForP03Binary(t *testing.T) {
	ctx := context.Background()
	embedded, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(embedded) < 77 || embedded[75].name != "0076_tenant_keys.sql" || embedded[76].name != "0077_content_sealing.sql" || !embedded[75].expand || embedded[76].expand {
		t.Fatal("0076 must be the expand tenant key migration and 0077 the content sealing contract migration")
	}
	migrated, _ := liveSchema(t)
	migrateLiveSet(t, migrated, embedded[:77])
	err = validateNodeMigrations(ctx, migrated.pool, embedded[:76])
	if err == nil || err.Error() != "node database schema is ahead of embedded migrations" {
		t.Fatalf("P0-3+0076 binary on a 0077 schema = %v, want ahead-of-embedded refusal", err)
	}
	at76, _ := liveSchema(t)
	migrateLiveSet(t, at76, embedded[:76])
	if err := validateNodeMigrations(ctx, at76.pool, embedded[:75]); err != nil {
		t.Fatalf("P0-3 binary on a 0076 schema = %v, want accepted (expand)", err)
	}
}

func TestLive0077ConstraintsLoosenedNotDropped(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	for _, constraint := range []struct{ table, name string }{
		{"node_message_bodies", "node_message_bodies_text_value"},
		{"node_message_bodies", "node_message_bodies_html_value"},
		{"node_message_bodies", "node_message_body_bytes"},
		{"node_message_bodies", "node_message_bodies_html_bound"},
		{"node_drafts", "node_drafts_markdown_within_draft_cap"},
		{"node_draft_upload_chunks", "node_draft_upload_chunks_length"},
		{"node_operations", "node_operations_canonical"},
		{"node_operations", "node_operations_identity_shape"},
		{"node_user_records", "node_user_records_check"},
		{"node_user_records", "node_user_records_payload_check"},
	} {
		var validated bool
		if err := repository.pool.QueryRow(ctx, "SELECT convalidated FROM pg_constraint WHERE conrelid=$1::regclass AND conname=$2", constraint.table, constraint.name).Scan(&validated); err != nil || !validated {
			t.Fatalf("%s.%s validated=%t err=%v; want present and validated", constraint.table, constraint.name, validated, err)
		}
	}
	commitLiveContent(t, repository, logical, 0, "m-shape", "raw-shape", "text", "")
	_, err := repository.pool.Exec(ctx, "UPDATE node_message_bodies SET html_state='complete', html_body=NULL, html_body_sealed=NULL WHERE account_id=$1 AND message_id='m-shape'", liveAccount.String())
	var pgError *pgconn.PgError
	if !errors.As(err, &pgError) || pgError.Code != "23514" {
		t.Fatalf("complete HTML with no value = %v, want 23514", err)
	}
	_, err = repository.pool.Exec(ctx, "UPDATE node_message_bodies SET body='also plain' WHERE account_id=$1 AND message_id='m-shape'", liveAccount.String())
	if !errors.As(err, &pgError) || pgError.Code != "23514" {
		t.Fatalf("plaintext beside a sealed body = %v, want 23514", err)
	}
}

// A preview that no longer opens does not hold back the account's later pushes: its
// event goes out without the preview. A key outage still keeps every event pending.
func TestLiveCorruptNotificationPreviewDoesNotBlockTheQueue(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2)", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"e-corrupt", "e-good"} {
		event := notification.Event{ID: id, Kind: protocolnotification.KindSnoozeReturned, MailboxID: identity.EncodeLogicalMailboxID(logical), ThreadID: "t1", MessageID: "m1", Sender: "Back from snooze", Subject: "Lunch?", Preview: "preview of " + id}
		if err := repository.Transact(ctx, func(tx notification.EventTx) error {
			return notification.EventPublisher{Sealer: repository.ContentSealer()}.PublishEvent(ctx, tx, liveAccount.String(), event)
		}); err != nil {
			t.Fatal(err)
		}
	}
	// The first event's preview is sealed for another row: it can never open.
	if _, err := repository.pool.Exec(ctx, "UPDATE node_notification_events SET preview_sealed=(SELECT preview_sealed FROM node_notification_events WHERE account_id=$1 AND event_id='e-good') WHERE account_id=$1 AND event_id='e-corrupt'", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	pending, err := repository.PendingNotificationEvents(ctx, liveAccount, 10)
	if err != nil || len(pending) != 2 {
		t.Fatalf("PendingNotificationEvents = %#v, %v; want both events", pending, err)
	}
	if pending[0].EventID != "e-corrupt" || pending[0].Preview != "" || pending[1].EventID != "e-good" || pending[1].Preview != "preview of e-good" {
		t.Fatalf("pending = %#v; want the corrupt preview empty and the next one intact", pending)
	}

	sealer := repository.ContentSealer()
	repository.SetContentSealer(nil)
	defer repository.SetContentSealer(sealer)
	if _, err := repository.PendingNotificationEvents(ctx, liveAccount, 10); !errors.Is(err, tenantkeys.ErrUnavailable) {
		t.Fatalf("PendingNotificationEvents during a key outage = %v, want ErrUnavailable (events stay pending)", err)
	}
}
