package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/backup/canaryscan"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

// keyContent is one tenant's §15 key-test content: every sealed family, a
// provider password in its secret store and an attachment, each carrying
// "CANARY-<tenant>-<kind>". Only the message subject, a readable header
// (§7.1), carries a canary in the clear.
type keyContent struct {
	seeded         isolationTenant
	label          string
	inbox, drafts  identity.LogicalMailboxID
	draft          mail.Draft
	upload         DraftUploadKey
	uploadContent  []byte
	operation      mail.OperationJournal
	passwordRef    secrets.SecretRef
	attachmentRef  attachment.AttachmentRef
	attachmentBody string
	// dataKey is the tenant's key handle as its secret store got it.
	dataKey tenantkeys.DataKey
	// store and attachments are the tenant node's open secret store and
	// attachment repository; a stopping node closes both.
	store       *secrets.PostgresSecretStore
	attachments *attachment.Repository
	blobs       attachment.BlobStore
}

const (
	keyMessageID   = "key-message"
	keyDraftID     = "key-draft"
	keyRecordID    = "key-template"
	keyEventID     = "key-snooze"
	keyOperationID = "key-save-draft"
)

func (c keyContent) canary(kind string) string { return "CANARY-" + c.label + "-" + kind }

// seedKeyContent writes c's content through the runtime repository in the
// tenant's context (so it is sealed under the tenant's key), and opens the
// tenant's secret store and attachment repository under that key.
func (f *tenantIsolationLive) seedKeyContent(t *testing.T, seeded isolationTenant, label string, seed byte, attachmentRoot string) *keyContent {
	t.Helper()
	ctx, repository := seeded.ctx, f.runtime
	c := &keyContent{seeded: seeded, label: label,
		inbox:  logicalMailboxID(t, bytes.Repeat([]byte{seed}, 32)),
		drafts: logicalMailboxID(t, bytes.Repeat([]byte{seed + 1}, 32)),
	}
	// A message: text and HTML bodies sealed, the subject readable.
	if err := repository.EnsureProviderMailbox(ctx, seeded.account, c.inbox, "KEY-INBOX", 1); err != nil {
		t.Fatal(err)
	}
	box := mail.ProviderMailbox{ID: "KEY-INBOX", Epoch: 1}
	text, html := c.canary("body"), "<p>"+c.canary("html")+"</p>"
	delta := mail.ProviderDelta{
		LogicalMailbox: c.inbox, Provider: box, Revision: 1, Cursor: cursorFor(1), BaselineComplete: true,
		Messages: []mail.Message{{
			ID: keyMessageID, ThreadID: "key-thread", Sender: "sender@example.test", Recipients: []string{"recipient@example.test"},
			Subject: c.canary("subject"), Body: text, ReceivedAt: time.Now().UTC(),
			TextBody: mail.BodyValue{State: mail.BodyComplete, Value: text}, HTMLBody: mail.BodyValue{State: mail.BodyComplete, Value: html},
			Attachments: []mail.Attachment{{PartID: "2", Filename: "attachment-" + keyMessageID, MIME: "text/plain", Size: 4}},
			// The List-Unsubscribe headers are sealed like the bodies (0082).
			ListUnsubscribe: "<https://lists.example.test/" + c.canary("unsubscribe") + ">", ListUnsubscribePost: c.canary("unsubscribe-post"),
		}},
		Memberships: []mail.Membership{{LogicalMailbox: c.inbox, Provider: box, RawID: "raw-" + keyMessageID, MessageID: keyMessageID}},
	}
	if _, err := repository.CommitProjectionDelta(ctx, seeded.account, delta); err != nil {
		t.Fatalf("CommitProjectionDelta: %v", err)
	}
	// A draft (body, Markdown and segmented RFC 5322 sealed).
	if err := repository.EnsureProviderMailbox(ctx, seeded.account, c.drafts, "Drafts", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_logical_mailboxes SET authority_epoch=7 WHERE account_id=$1 AND id=$2", seeded.account.String(), c.drafts.Bytes()); err != nil {
		t.Fatal(err)
	}
	rfc := []byte("Message-ID: <" + keyDraftID + "@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\nSubject: Plans\r\n\r\n" + c.canary("rfc"))
	c.draft = draftWithContent(c.drafts, keyDraftID, c.canary("markdown"), rfc)
	c.draft.Body = c.canary("draft")
	if err := repository.SaveDraft(ctx, seeded.account, c.draft, 0); err != nil {
		t.Fatalf("SaveDraft: %v", err)
	}
	// A pending draft upload of two chunks.
	c.uploadContent = draftUploadContent(DraftUploadChunkBytes+1000, seed)
	copy(c.uploadContent, c.canary("upload"))
	c.upload = draftUploadKeyFor(c.uploadContent)
	now := time.Now().UTC()
	for _, offset := range []int64{0, DraftUploadChunkBytes} {
		end := min(int64(len(c.uploadContent)), offset+DraftUploadChunkBytes)
		if _, err := repository.PutDraftUploadChunk(ctx, seeded.account, c.upload, offset, c.uploadContent[offset:end], now); err != nil {
			t.Fatalf("PutDraftUploadChunk(%d): %v", offset, err)
		}
	}
	// A user record.
	if _, err := repository.ApplyUserRecordWrite(ctx, seeded.account, userrecord.Write{OperationID: "op-" + keyRecordID, Kind: userrecord.KindTemplate, RecordID: keyRecordID,
		Payload: []byte(`{"name":"` + c.canary("record") + `"}`), Device: userRecordDevice(t)}); err != nil {
		t.Fatalf("ApplyUserRecordWrite: %v", err)
	}
	// A signed save_draft operation.
	c.operation = saveDraftJournal(t, repository, c.drafts, keyOperationID, []byte(`{"kind":"save_draft","rfc5322":"`+c.canary("operation")+`"}`))
	if _, err := repository.RecordDurableOperation(ctx, seeded.account, c.operation); err != nil {
		t.Fatalf("RecordDurableOperation: %v", err)
	}
	// A snooze-returned push with its preview.
	event := notification.Event{ID: keyEventID, Kind: protocolnotification.KindSnoozeReturned, MailboxID: identity.EncodeLogicalMailboxID(c.inbox),
		ThreadID: "key-thread", MessageID: keyMessageID, Sender: "Back", Subject: "Lunch?", Preview: c.canary("preview")}
	if err := repository.Transact(ctx, func(tx pgx.Tx) error {
		return notification.EventPublisher{Sealer: repository.ContentSealer()}.PublishEvent(ctx, tx, seeded.account.String(), event)
	}); err != nil {
		t.Fatalf("PublishEvent: %v", err)
	}
	// The tenant's secret store under its data key, with a provider password.
	key, err := f.keys.DataKey(ctx, seeded.record.ID)
	if err != nil {
		t.Fatalf("DataKey: %v", err)
	}
	c.dataKey = key
	if c.store, err = repository.NewSecretStore(ctx, tenantkeys.MasterKeySource(key), secrets.StoreOptions{}); err != nil {
		t.Fatalf("NewSecretStore: %v", err)
	}
	t.Cleanup(c.store.Close)
	if c.passwordRef, err = secrets.NewMailboxSecretRef(seeded.account, c.inbox, secrets.SecretKindProviderPassword); err != nil {
		t.Fatal(err)
	}
	if err := c.store.Put(ctx, c.passwordRef, []byte(c.canary("password"))); err != nil {
		t.Fatalf("Put provider password: %v", err)
	}
	// An attachment, its root key in the secret store.
	if c.blobs, err = attachment.NewFilesystemBlobStore(attachmentRoot, attachment.TenantNamespace(seeded.record.ID)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.blobs.(io.Closer).Close() })
	c.attachments = f.openKeyAttachments(t, c, c.store)
	if c.attachmentRef, err = attachment.NewAttachmentRef(seeded.account, c.inbox, keyMessageID, "2"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.attachments.Hydrate(ctx, c.attachmentRef); err != nil {
		t.Fatalf("Hydrate: %v", err)
	}
	c.attachmentBody = namespacePartBody(keyMessageID)
	return c
}

// openKeyAttachments opens c's attachment repository over store.
func (f *tenantIsolationLive) openKeyAttachments(t *testing.T, c *keyContent, store secrets.SecretStore) *attachment.Repository {
	t.Helper()
	repository, err := f.runtime.NewAttachmentRepository(c.seeded.ctx, store, namespacePartSource{}, c.blobs, 100<<20)
	if err != nil {
		t.Fatalf("NewAttachmentRepository: %v", err)
	}
	t.Cleanup(func() { _ = repository.Close() })
	if err := repository.StartMaintenance(c.seeded.ctx, c.seeded.account); err != nil {
		t.Fatalf("StartMaintenance: %v", err)
	}
	return repository
}

func newKeyAttachmentRoot(t *testing.T) string {
	t.Helper()
	return attachmenttest.Root(t)
}

// keyRead is one of the content reads a tenant node makes.
type keyRead struct {
	name string
	read func() (string, error)
}

// reads are c's content reads through repository (and keys for the secret
// store), each returning the value that carries its canary.
func (c *keyContent) reads(repository *Repository, keys tenantkeys.Provider) []keyRead {
	ctx, account := c.seeded.ctx, c.seeded.account
	return []keyRead{
		{"ReadMessage", func() (string, error) {
			message, err := repository.ReadMessage(ctx, account, keyMessageID)
			return message.TextBody.Value + "|" + message.HTMLBody.Value + "|" + message.Body + "|" + message.ListUnsubscribe + "|" + message.ListUnsubscribePost, err
		}},
		{"ReadDraft", func() (string, error) {
			draft, err := repository.ReadDraft(ctx, account, keyDraftID)
			return draft.Body + "|" + draft.MarkdownBody + "|" + string(draft.RFC5322), err
		}},
		{"ReadDraftContentRange", func() (string, error) {
			chunk, err := repository.ReadDraftContentRange(ctx, account, keyDraftID, 0, DraftUploadChunkBytes)
			return string(chunk.Chunk), err
		}},
		{"ReadDraftUploadContent", func() (string, error) {
			content, err := repository.ReadDraftUploadContent(ctx, account, c.upload.Digest, c.upload.TotalBytes, time.Now().UTC())
			return string(content), err
		}},
		{"UserRecordChanges", func() (string, error) {
			page, err := repository.UserRecordChanges(ctx, account, 0, userrecord.MaxPageSize)
			var out []string
			for _, record := range page.Records {
				out = append(out, string(record.Payload))
			}
			return strings.Join(out, "|"), err
		}},
		{"ReadDurableOperation", func() (string, error) {
			operation, err := repository.ReadDurableOperation(ctx, account, keyOperationID)
			return string(operation.Canonical), err
		}},
		{"PendingNotificationEvents", func() (string, error) {
			events, err := repository.PendingNotificationEvents(ctx, account, 100)
			var out []string
			for _, event := range events {
				out = append(out, event.Preview)
			}
			return strings.Join(out, "|"), err
		}},
		{"secret store", func() (string, error) {
			key, err := keys.DataKey(ctx, c.seeded.record.ID)
			if err != nil {
				return "", err
			}
			store, err := repository.NewSecretStore(ctx, tenantkeys.MasterKeySource(key), secrets.StoreOptions{})
			if err != nil {
				return "", err
			}
			defer store.Close()
			password, err := store.Get(ctx, c.passwordRef)
			return string(password), err
		}},
	}
}

// keyReadCanary is the canary each read must return.
var keyReadCanary = map[string][]string{
	"ReadMessage":               {"body", "html", "unsubscribe", "unsubscribe-post"},
	"ReadDraft":                 {"draft", "markdown", "rfc"},
	"ReadDraftContentRange":     {"rfc"},
	"ReadDraftUploadContent":    {"upload"},
	"UserRecordChanges":         {"record"},
	"ReadDurableOperation":      {"operation"},
	"PendingNotificationEvents": {"preview"},
	"secret store":              {"password"},
}

// requireCanaries runs every read of c and requires its canaries.
func (c *keyContent) requireCanaries(t *testing.T, repository *Repository, keys tenantkeys.Provider) {
	t.Helper()
	for _, read := range c.reads(repository, keys) {
		value, err := read.read()
		if err != nil {
			t.Errorf("tenant %s %s: %v", c.label, read.name, err)
			continue
		}
		for _, kind := range keyReadCanary[read.name] {
			if !strings.Contains(value, c.canary(kind)) {
				t.Errorf("tenant %s %s does not return %s", c.label, read.name, c.canary(kind))
			}
		}
	}
}

// requireDestroyed requires every content read of c to fail with
// ErrDestroyed, and its secret store to be refused.
func (c *keyContent) requireDestroyed(t *testing.T, repository *Repository, keys tenantkeys.Provider) {
	t.Helper()
	for _, read := range c.reads(repository, keys) {
		value, err := read.read()
		if !errors.Is(err, tenantkeys.ErrDestroyed) {
			t.Errorf("tenant %s %s after its key was destroyed = %v; want ErrDestroyed", c.label, read.name, err)
		}
		if strings.Contains(strings.ToLower(value), "canary-") {
			t.Errorf("tenant %s %s returned content after its key was destroyed", c.label, read.name)
		}
	}
}

// rawSealed is one of c's stored envelopes, as the owner (which bypasses
// RLS) reads it, and the field, row key and segments it opens with.
type rawSealed struct {
	name     string
	field    contentseal.Field
	row      contentseal.RowKey
	sealed   []byte
	segments int // DraftRFC5322 only
	canary   string
}

func (f *tenantIsolationLive) rawSealedValues(t *testing.T, c *keyContent) []rawSealed {
	t.Helper()
	ctx, account, tenantID := context.Background(), c.seeded.account.String(), c.seeded.record.ID.String()
	scan := func(query string, args []any, targets ...any) {
		t.Helper()
		if err := f.owner.raw.QueryRow(ctx, query, append([]any{tenantID, account}, args...)...).Scan(targets...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	var body, html, unsubscribe, unsubscribePost, draftBody, markdown, rfc, record, operation, preview, chunk []byte
	var rfcBytes int64
	scan("SELECT body_sealed, html_body_sealed, list_unsubscribe_sealed, list_unsubscribe_post_sealed FROM node_message_bodies WHERE tenant_id=$1 AND account_id=$2 AND message_id=$3", []any{keyMessageID}, &body, &html, &unsubscribe, &unsubscribePost)
	scan("SELECT body_sealed, markdown_body_sealed, rfc5322_sealed, rfc5322_bytes FROM node_drafts WHERE tenant_id=$1 AND account_id=$2 AND id=$3", []any{keyDraftID}, &draftBody, &markdown, &rfc, &rfcBytes)
	scan("SELECT payload_sealed FROM node_user_records WHERE tenant_id=$1 AND account_id=$2 AND kind=$3 AND record_id=$4", []any{userrecord.KindTemplate, keyRecordID}, &record)
	scan("SELECT canonical_sealed FROM node_operations WHERE tenant_id=$1 AND account_id=$2 AND id=$3", []any{keyOperationID}, &operation)
	scan("SELECT preview_sealed FROM node_notification_events WHERE tenant_id=$1 AND account_id=$2 AND event_id=$3", []any{keyEventID}, &preview)
	scan("SELECT content_sealed FROM node_draft_upload_chunks WHERE tenant_id=$1 AND account_id=$2 AND digest=$3 AND total_bytes=$4 AND chunk_index=0", []any{c.upload.Digest[:], c.upload.TotalBytes}, &chunk)
	return []rawSealed{
		{"message body", contentseal.BodyText, messageBodyRow(account, keyMessageID), body, 0, c.canary("body")},
		{"message HTML", contentseal.BodyHTML, messageBodyRow(account, keyMessageID), html, 0, c.canary("html")},
		{"message List-Unsubscribe", contentseal.ListUnsubscribe, messageBodyRow(account, keyMessageID), unsubscribe, 0, c.canary("unsubscribe")},
		{"message List-Unsubscribe-Post", contentseal.ListUnsubscribePost, messageBodyRow(account, keyMessageID), unsubscribePost, 0, c.canary("unsubscribe-post")},
		{"draft body", contentseal.DraftBody, draftRow(account, keyDraftID), draftBody, 0, c.canary("draft")},
		{"draft Markdown", contentseal.DraftMarkdown, draftRow(account, keyDraftID), markdown, 0, c.canary("markdown")},
		{"draft RFC 5322", contentseal.DraftRFC5322, draftRow(account, keyDraftID), rfc, contentseal.SegmentCount(rfcBytes), c.canary("rfc")},
		{"user record", contentseal.UserRecordPayload, userRecordRow(account, userrecord.KindTemplate, keyRecordID), record, 0, c.canary("record")},
		{"operation", contentseal.OperationCanonical, operationRow(account, keyOperationID), operation, 0, c.canary("operation")},
		{"preview", contentseal.NotificationPreview, notificationEventRow(account, keyEventID), preview, 0, c.canary("preview")},
		{"upload chunk", contentseal.DraftUploadChunk, draftUploadChunkRow(account, c.upload, 0), chunk, 0, c.canary("upload")},
	}
}

func (value rawSealed) open(ctx context.Context, sealer *contentseal.Sealer) ([]byte, error) {
	if value.segments > 0 {
		return sealer.OpenSegments(ctx, value.field, value.row, value.sealed, 0, value.segments, value.segments)
	}
	return sealer.Open(ctx, value.field, value.row, value.sealed)
}

// providerSecretStore is a tenant's secret store as a new node gets it:
// each call takes the data key from the provider and opens the store under
// it (keyedSecretStoreFactory's path). It records the last open error.
type providerSecretStore struct {
	repository *Repository
	keys       tenantkeys.Provider
	tenant     tenant.ID
	mu         sync.Mutex
	err        error
}

func (s *providerSecretStore) with(ctx context.Context, fn func(*secrets.PostgresSecretStore) error) error {
	ctx = tenant.WithID(ctx, s.tenant)
	key, err := s.keys.DataKey(ctx, s.tenant)
	var store *secrets.PostgresSecretStore
	if err == nil {
		store, err = s.repository.NewSecretStore(ctx, tenantkeys.MasterKeySource(key), secrets.StoreOptions{})
	}
	s.mu.Lock()
	s.err = err
	s.mu.Unlock()
	if err != nil {
		return err
	}
	defer store.Close()
	return fn(store)
}

func (s *providerSecretStore) lastError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *providerSecretStore) Get(ctx context.Context, ref secrets.SecretRef) (value []byte, err error) {
	err = s.with(ctx, func(store *secrets.PostgresSecretStore) error {
		value, err = store.Get(ctx, ref)
		return err
	})
	return value, err
}

func (s *providerSecretStore) Put(ctx context.Context, ref secrets.SecretRef, value []byte) error {
	return s.with(ctx, func(store *secrets.PostgresSecretStore) error { return store.Put(ctx, ref, value) })
}

func (s *providerSecretStore) Delete(ctx context.Context, ref secrets.SecretRef) error {
	return s.with(ctx, func(store *secrets.PostgresSecretStore) error { return store.Delete(ctx, ref) })
}

func (s *providerSecretStore) Rotate(ctx context.Context, version secrets.KeyVersion) error {
	return s.with(ctx, func(store *secrets.PostgresSecretStore) error { return store.Rotate(ctx, version) })
}

// otherTenantsKey gives every tenant the data key of tenant from.
type otherTenantsKey struct {
	tenantkeys.Provider
	from tenant.ID
}

func (k otherTenantsKey) DataKey(ctx context.Context, _ tenant.ID) (tenantkeys.DataKey, error) {
	return k.Provider.DataKey(ctx, k.from)
}

// TestLiveDestroyingTenantKeyMakesItsContentUnreadable is §15: destroying
// A's key leaves every sealed family of A, its secret store and its
// attachments unreadable, A's envelopes open under no other tenant's key,
// and B reads all of its content and claims its due jobs.
func TestLiveDestroyingTenantKeyMakesItsContentUnreadable(t *testing.T) {
	f := newTenantIsolationLive(t)
	root := newKeyAttachmentRoot(t)
	a := f.seedKeyContent(t, f.a, "A", 0x41, root)
	b := f.seedKeyContent(t, f.b, "B", 0x61, root)
	for _, c := range []*keyContent{a, b} {
		c.requireCanaries(t, f.runtime, f.keys)
		reader, err := c.attachments.Open(c.seeded.ctx, c.attachmentRef)
		if err != nil {
			t.Fatalf("tenant %s attachment Open before the destroy: %v", c.label, err)
		}
		got, _ := io.ReadAll(reader)
		_ = reader.Close()
		if string(got) != c.attachmentBody {
			t.Fatalf("tenant %s attachment = %q, want %q", c.label, got, c.attachmentBody)
		}
	}
	// The provider-backed store path the post-destroy checks take reads
	// both tenants' attachments now.
	for _, c := range []*keyContent{a, b} {
		repository := f.openKeyAttachments(t, c, &providerSecretStore{repository: f.runtime, keys: f.keys, tenant: c.seeded.record.ID})
		reader, err := repository.Open(c.seeded.ctx, c.attachmentRef)
		if err != nil {
			t.Fatalf("tenant %s attachment through the provider's store: %v", c.label, err)
		}
		got, _ := io.ReadAll(reader)
		_ = reader.Close()
		if string(got) != c.attachmentBody {
			t.Fatalf("tenant %s attachment = %q, want %q", c.label, got, c.attachmentBody)
		}
		if err := repository.Close(); err != nil {
			t.Fatal(err)
		}
	}
	rawA := f.rawSealedValues(t, a)
	// The raw opens are sound: under its own key each envelope opens to its canary.
	for _, value := range rawA {
		opened, err := value.open(a.seeded.ctx, f.runtime.ContentSealer())
		if err != nil || !strings.Contains(string(opened), value.canary) {
			t.Fatalf("A's %s under A's key = %v; want its canary", value.name, err)
		}
	}

	if err := f.keys.Destroy(context.Background(), a.seeded.record.ID); err != nil {
		t.Fatalf("Destroy(A): %v", err)
	}
	if f.transit.KeyExists(tenantkeys.TransitKeyName(a.seeded.record.ID)) {
		t.Fatal("A's Transit key still exists after Destroy")
	}

	// A: every content read is refused as destroyed, its secret store with
	// it, also under a provider that never cached A's key.
	a.requireDestroyed(t, f.runtime, f.keys)
	cold := f.openBaoProvider(t, f.runtime)
	if _, err := cold.DataKey(a.seeded.ctx, a.seeded.record.ID); !errors.Is(err, tenantkeys.ErrDestroyed) {
		t.Fatalf("a cold provider's DataKey(A) = %v, want ErrDestroyed", err)
	}
	// The key handle A's store was opened with is gone: no new store opens.
	if _, err := f.runtime.NewSecretStore(a.seeded.ctx, tenantkeys.MasterKeySource(a.dataKey), secrets.StoreOptions{}); !errors.Is(err, secrets.ErrKeyUnavailable) {
		t.Fatalf("NewSecretStore(A) with its destroyed key's handle = %v, want ErrKeyUnavailable", err)
	}
	// A's node stops (its stores close). A new node gets its secret store
	// through the provider, as keyedSecretStoreFactory does; the attachment
	// root A's blobs are wrapped under lives in that store, so no attachment
	// repository of A can load it and no attachment of A opens. The same path
	// reads B's attachment below, and read A's before the destroy.
	if err := a.attachments.Close(); err != nil {
		t.Fatal(err)
	}
	a.store.Close()
	storeA := &providerSecretStore{repository: f.runtime, keys: f.keys, tenant: a.seeded.record.ID}
	if reopened, err := f.runtime.NewAttachmentRepository(a.seeded.ctx, storeA, namespacePartSource{}, a.blobs, 100<<20); err == nil {
		if err := reopened.StartMaintenance(a.seeded.ctx, a.seeded.account); err == nil {
			t.Error("A's attachment root loaded after its key was destroyed")
		}
		if reader, err := reopened.Open(a.seeded.ctx, a.attachmentRef); err == nil {
			_ = reader.Close()
			t.Error("A's attachment opened after its key was destroyed")
		}
		_ = reopened.Close()
	} else if !errors.Is(err, attachment.ErrUnavailable) {
		t.Errorf("A's attachment repository after the destroy = %v, want ErrUnavailable", err)
	}
	if err := storeA.lastError(); !errors.Is(err, tenantkeys.ErrDestroyed) {
		t.Errorf("A's secret store through the provider after the destroy = %v, want ErrDestroyed", err)
	}
	// A's envelopes open under no other tenant's key.
	borrowed := contentseal.New(otherTenantsKey{Provider: f.keys, from: b.seeded.record.ID}, func(context.Context) (tenant.ID, error) { return a.seeded.record.ID, nil })
	for _, value := range rawA {
		if _, err := value.open(a.seeded.ctx, borrowed); !errors.Is(err, contentseal.ErrCorrupt) {
			t.Errorf("A's %s under B's key = %v, want ErrCorrupt", value.name, err)
		}
	}

	// B: every read returns its canaries, its raw envelopes open, its
	// attachment reads back through a fresh store, and its due jobs are claimable.
	b.requireCanaries(t, f.runtime, f.keys)
	for _, value := range f.rawSealedValues(t, b) {
		opened, err := value.open(b.seeded.ctx, f.runtime.ContentSealer())
		if err != nil || !strings.Contains(string(opened), value.canary) {
			t.Errorf("B's %s after A's destroy = %v; want its canary", value.name, err)
		}
	}
	if err := b.attachments.Close(); err != nil {
		t.Fatal(err)
	}
	b.store.Close()
	reader, err := f.openKeyAttachments(t, b, &providerSecretStore{repository: f.runtime, keys: f.keys, tenant: b.seeded.record.ID}).Open(b.seeded.ctx, b.attachmentRef)
	if err != nil {
		t.Fatalf("B's attachment after A's destroy: %v", err)
	}
	got, _ := io.ReadAll(reader)
	_ = reader.Close()
	if string(got) != b.attachmentBody {
		t.Fatalf("B's attachment = %q, want %q", got, b.attachmentBody)
	}
	claims, err := f.runtime.ClaimDueJobs(b.seeded.ctx, "key-test", time.Now().Add(2*time.Hour), time.Minute, 10)
	if err != nil || len(claims) == 0 {
		t.Fatalf("ClaimDueJobs in B's context = %d claims, %v; want B's due job", len(claims), err)
	}
	for _, claim := range claims {
		if claim.Job.AccountID != b.seeded.account.String() {
			t.Fatalf("B's claim is for account %s", claim.Job.AccountID)
		}
	}
}

// liveDumpTools is how a test runs pg_dump and pg_restore: directly, or
// through PLAINPOST_TEST_PG_DUMP_PREFIX / PLAINPOST_TEST_PG_RESTORE_PREFIX
// (a wrapper that execs them inside the PostgreSQL 18 container).
type liveDumpTools struct{ dump, restore []string }

func liveDumpToolsOrSkip(t *testing.T) liveDumpTools {
	t.Helper()
	tools := liveDumpTools{dump: strings.Fields(os.Getenv("PLAINPOST_TEST_PG_DUMP_PREFIX")), restore: strings.Fields(os.Getenv("PLAINPOST_TEST_PG_RESTORE_PREFIX"))}
	if len(tools.restore) == 0 {
		tools.restore = tools.dump
	}
	if len(tools.dump) == 0 {
		for _, tool := range []string{"pg_dump", "pg_restore"} {
			if _, err := exec.LookPath(tool); err != nil {
				t.Skip("PostgreSQL 18 client tools are unavailable; set PLAINPOST_TEST_PG_DUMP_PREFIX and PLAINPOST_TEST_PG_RESTORE_PREFIX")
			}
		}
	}
	return tools
}

// command runs binary through prefix. The URL's password travels in
// PGPASSWORD, never on the command line.
func (tools liveDumpTools) run(t *testing.T, prefix []string, binary, password string, stdin io.Reader, args ...string) []byte {
	t.Helper()
	argv := append(append(append([]string(nil), prefix...), binary), args...)
	command := exec.Command(argv[0], argv[1:]...)
	command.Env = append(os.Environ(), "PGPASSWORD="+password)
	command.Stdin = stdin
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		t.Fatalf("%s: %v: %s", binary, err, stderr.String())
	}
	return stdout.Bytes()
}

// commandURL is rawURL for a client tool: database name replaced, no
// password and only sslmode kept; the password is returned apart.
func commandURL(t *testing.T, rawURL, database string) (string, string) {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	password, _ := parsed.User.Password()
	parsed.User = url.User(parsed.User.Username())
	if database != "" {
		parsed.Path = "/" + database
	}
	query := url.Values{}
	if mode := parsed.Query().Get("sslmode"); mode != "" {
		query.Set("sslmode", mode)
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), password
}

// TestLiveDestroyedTenantKeyUnreadableInRestoredBackup is §15: a backup of
// both tenants holds no plaintext content, and once A's key is destroyed a
// restore of that backup reads B's content but none of A's.
func TestLiveDestroyedTenantKeyUnreadableInRestoredBackup(t *testing.T) {
	f := newTenantIsolationLive(t)
	tools := liveDumpToolsOrSkip(t)
	sourceURL := os.Getenv("TEST_POSTGRES_URL")
	adminURL := os.Getenv("TEST_POSTGRES_ADMIN_URL")
	if adminURL == "" {
		adminURL = sourceURL // the isolation suite's TEST_POSTGRES_URL is a superuser
	}
	root := newKeyAttachmentRoot(t)
	a := f.seedKeyContent(t, f.a, "A", 0x41, root)
	b := f.seedKeyContent(t, f.b, "B", 0x61, root)
	ctx := context.Background()

	// pg_dump as the migrator, a superuser that bypasses RLS, so the archive
	// holds both tenants (a non-bypass owner is refused under FORCE RLS).
	dumpURL, password := commandURL(t, sourceURL, "")
	archive := tools.run(t, tools.dump, "pg_dump", password, nil, "--format=custom", "--schema="+f.schema, "--dbname="+dumpURL)
	sql := tools.run(t, tools.restore, "pg_restore", password, bytes.NewReader(archive), "--file=-")
	canaryscan.RequireNoPlaintext(t, sql, a.canary("subject"), b.canary("subject"))

	if err := f.keys.Destroy(ctx, a.seeded.record.ID); err != nil {
		t.Fatalf("Destroy(A): %v", err)
	}

	// pg_restore into a fresh database under the same schema name: P0-3's
	// definer functions pin search_path to it.
	database := fmt.Sprintf("plainpost_key_restore_%d", time.Now().UnixNano())
	admin, err := pgxpool.New(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{database}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+pgx.Identifier{database}.Sanitize()+" WITH (FORCE)")
	})
	restoreURL, _ := commandURL(t, sourceURL, database)
	tools.run(t, tools.restore, "pg_restore", password, bytes.NewReader(archive), "--exit-on-error", "--single-transaction", "--dbname="+restoreURL)

	// A new multi repository on the restored database, logged in as the
	// runtime role, with a cold OpenBao provider over the same Transit.
	cfg, err := pgxpool.ParseConfig(sourceURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = database
	cfg.ConnConfig.User, cfg.ConnConfig.Password = f.role, liveRuntimePassword
	cfg.ConnConfig.RuntimeParams["search_path"] = f.schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	restored := newRepository(pool, tenant.Multi)
	if err := restored.CheckTenancy(ctx); err != nil {
		t.Fatalf("CheckTenancy on the restored database: %v", err)
	}
	keys := f.openBaoProvider(t, restored)
	restored.SetContentSealer(contentseal.New(keys, restored.TenantOf))
	// The restored row of A's key has no destroyed_at: the missing Transit
	// key decides.
	if wrapped, found, err := restored.TenantKey(a.seeded.ctx); err != nil || !found || wrapped.DestroyedAt != nil {
		t.Fatalf("A's restored key row = %+v, %t, %v; want a row without destroyed_at", wrapped, found, err)
	}
	a.requireDestroyed(t, restored, keys)
	b.requireCanaries(t, restored, keys)
}
