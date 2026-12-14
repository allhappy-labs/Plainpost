package postgres

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

// contentCounts is how many rows of each family seedContent writes.
type contentCounts struct {
	bodies, drafts, largeDrafts, uploads, records, operations, events int
	draftBytes                                                        int // RFC 5322 size of the ordinary drafts; 0 is small
}

type seededUpload struct {
	key     DraftUploadKey
	content []byte
}

type seededRecord struct{ kind, id, payload string }

// seededContent is what seedContent wrote, through the repository (sealed).
type seededContent struct {
	inbox, drafts identity.LogicalMailboxID
	bodies        []string
	draftRows     []mail.Draft
	uploads       []seededUpload
	records       []seededRecord
	operations    []mail.OperationJournal
	events        []string
}

func seedContent(t *testing.T, repository *Repository, n contentCounts) seededContent {
	t.Helper()
	ctx := context.Background()
	seeded := seededContent{
		inbox:  logicalMailboxID(t, []byte("01234567890123456789012345678901")),
		drafts: logicalMailboxID(t, []byte("drafts-logical-mailbox-012345678")),
	}
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, seeded.inbox, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	for start, revision := 0, uint64(0); start < n.bodies; start, revision = start+100, revision+1 {
		var delta mail.ProviderDelta
		for i := start; i < min(start+100, n.bodies); i++ {
			id := fmt.Sprintf("m-%04d", i)
			one := liveContentDelta(seeded.inbox, id, "raw-"+id, "CANARY-BODY "+id, "<p>CANARY-HTML "+id+"</p>", revision)
			one.Messages[0].ListUnsubscribe = "<https://example.test/CANARY-UNSUBSCRIBE/" + id + ">"
			one.Messages[0].ListUnsubscribePost = "List-Unsubscribe=One-Click"
			if i == start {
				delta = one
			} else {
				delta.Messages = append(delta.Messages, one.Messages...)
				delta.Memberships = append(delta.Memberships, one.Memberships...)
			}
			seeded.bodies = append(seeded.bodies, id)
		}
		if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
			t.Fatalf("CommitProviderDelta(%d) = %v", start, err)
		}
	}
	if n.drafts+n.largeDrafts+n.operations > 0 {
		ensureLiveDrafts(t, repository, seeded.drafts)
		setLiveLogicalAuthorityEpoch(t, repository, seeded.drafts, 7)
	}
	for i := range n.drafts + n.largeDrafts {
		id := fmt.Sprintf("d-%03d", i)
		header := "Message-ID: <" + id + "@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\nSubject: CANARY-RFC\r\n\r\n"
		rfc := []byte(header + "CANARY-RFC body " + id)
		if i >= n.drafts {
			rfc = []byte(header + strings.Repeat("a", mail.MaxDraftRFC5322Bytes-len(header)))
		} else if n.draftBytes > len(rfc) {
			rfc = append(rfc, bytes.Repeat([]byte("b"), n.draftBytes-len(rfc))...)
		}
		draft := draftWithContent(seeded.drafts, id, "CANARY-MD "+id, rfc)
		draft.Body = "CANARY-DRAFT " + id
		if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
			t.Fatalf("SaveDraft(%s) = %v", id, err)
		}
		seeded.draftRows = append(seeded.draftRows, draft)
	}
	now := time.Now()
	for i := range n.uploads {
		content := draftUploadContent(DraftUploadChunkBytes+1000+i, byte(i))
		copy(content, "CANARY-UPLOAD")
		key := draftUploadKeyFor(content)
		putDraftUploadChunk(t, repository, key, content, 0, now)
		putDraftUploadChunk(t, repository, key, content, 1, now)
		seeded.uploads = append(seeded.uploads, seededUpload{key: key, content: content})
	}
	for i := range n.records {
		record := seededRecord{kind: userrecord.KindTemplate, id: fmt.Sprintf("tpl-%03d", i), payload: fmt.Sprintf(`{"name":"CANARY-REC %d"}`, i)}
		put(t, repository, "op-"+record.id, record.kind, record.id, record.payload)
		seeded.records = append(seeded.records, record)
	}
	for i := range n.operations {
		id := fmt.Sprintf("op-save-%03d", i)
		entry := saveDraftJournal(t, repository, seeded.drafts, id, []byte(`{"kind":"save_draft","rfc5322":"CANARY-OP `+id+`"}`))
		if _, err := repository.RecordDurableOperation(ctx, liveAccount, entry); err != nil {
			t.Fatalf("RecordDurableOperation(%s) = %v", id, err)
		}
		seeded.operations = append(seeded.operations, entry)
	}
	if n.events > 0 {
		if _, err := repository.pool.Exec(ctx, "INSERT INTO node_logical_mailboxes(account_id,id) VALUES($1,$2) ON CONFLICT DO NOTHING", liveAccount.String(), seeded.inbox.Bytes()); err != nil {
			t.Fatal(err)
		}
	}
	for i := range n.events {
		id := fmt.Sprintf("e-%03d", i)
		event := notification.Event{ID: id, Kind: protocolnotification.KindSnoozeReturned, MailboxID: identity.EncodeLogicalMailboxID(seeded.inbox), ThreadID: "t1", MessageID: "m1", Sender: "Back", Subject: "Lunch?", Preview: "CANARY-PREV " + id}
		if err := repository.Transact(ctx, func(tx notification.EventTx) error {
			return notification.EventPublisher{Sealer: repository.ContentSealer()}.PublishEvent(ctx, tx, liveAccount.String(), event)
		}); err != nil {
			t.Fatal(err)
		}
		seeded.events = append(seeded.events, id)
	}
	return seeded
}

// makeLegacy rewrites every seeded row as a row written before 0077:
// plaintext columns, NULL envelopes. Such a row has no List-Unsubscribe
// (0082) either.
func makeLegacy(t *testing.T, repository *Repository, seeded seededContent) {
	t.Helper()
	ctx := context.Background()
	account := liveAccount.String()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := repository.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec(`UPDATE node_message_bodies SET body='CANARY-BODY '||message_id, body_sealed=NULL, html_body='<p>CANARY-HTML '||message_id||'</p>', html_body_sealed=NULL, list_unsubscribe_sealed=NULL, list_unsubscribe_post_sealed=NULL WHERE account_id=$1`, account)
	for _, draft := range seeded.draftRows {
		exec("UPDATE node_drafts SET body=$3, body_sealed=NULL, markdown_body=$4, markdown_body_sealed=NULL, rfc5322=$5, rfc5322_sealed=NULL, rfc5322_bytes=NULL WHERE account_id=$1 AND id=$2",
			account, string(draft.ID), draft.Body, draft.MarkdownBody, draft.RFC5322)
	}
	for _, upload := range seeded.uploads {
		for index := 0; int64(index)*DraftUploadChunkBytes < upload.key.TotalBytes; index++ {
			end := min(int64(len(upload.content)), int64(index+1)*DraftUploadChunkBytes)
			exec("UPDATE node_draft_upload_chunks SET content=$5, content_sealed=NULL WHERE account_id=$1 AND digest=$2 AND total_bytes=$3 AND chunk_index=$4",
				account, upload.key.Digest[:], upload.key.TotalBytes, index, upload.content[int64(index)*DraftUploadChunkBytes:end])
		}
	}
	for _, record := range seeded.records {
		exec("UPDATE node_user_records SET payload=$4, payload_sealed=NULL WHERE account_id=$1 AND kind=$2 AND record_id=$3", account, record.kind, record.id, []byte(record.payload))
	}
	if len(seeded.operations) > 0 {
		// The transition guard allows only sealing; going back needs it off.
		exec("ALTER TABLE node_operations DISABLE TRIGGER USER")
		for _, entry := range seeded.operations {
			exec("UPDATE node_operations SET canonical_bytes=$3, canonical_sealed=NULL WHERE account_id=$1 AND id=$2", account, entry.ID, entry.Canonical)
		}
		exec("ALTER TABLE node_operations ENABLE TRIGGER USER")
	}
	exec("UPDATE node_notification_events SET preview='CANARY-PREV '||event_id, preview_sealed=NULL WHERE account_id=$1", account)
	if plain := countPlaintextRows(t, repository); plain == 0 && (len(seeded.bodies)+len(seeded.draftRows)+len(seeded.uploads)+len(seeded.records)+len(seeded.operations)+len(seeded.events)) > 0 {
		t.Fatal("makeLegacy left no plaintext rows")
	}
}

// readContent is every seeded row as the repository's readers return it.
func readContent(t *testing.T, repository *Repository, seeded seededContent) map[string]string {
	t.Helper()
	ctx := context.Background()
	out := map[string]string{}
	digest := func(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }
	for _, id := range seeded.bodies {
		message, err := repository.ReadMessage(ctx, liveAccount, mail.MessageID(id))
		if err != nil {
			t.Fatalf("ReadMessage(%s) = %v", id, err)
		}
		out["body/"+id] = message.Body + "|" + message.TextBody.Value + "|" + message.HTMLBody.Value + "|" + message.ListUnsubscribe + "|" + message.ListUnsubscribePost
	}
	for _, draft := range seeded.draftRows {
		back, err := repository.ReadDraft(ctx, liveAccount, draft.ID)
		if err != nil {
			t.Fatalf("ReadDraft(%s) = %v", draft.ID, err)
		}
		out["draft/"+string(draft.ID)] = back.Body + "|" + back.MarkdownBody + "|" + digest(back.RFC5322)
	}
	for _, upload := range seeded.uploads {
		for index := 0; int64(index)*DraftUploadChunkBytes < upload.key.TotalBytes; index++ {
			var chunk []byte
			if err := repository.transact(ctx, func(tx pgx.Tx) (err error) {
				chunk, err = repository.readDraftUploadChunk(ctx, tx, liveAccount, upload.key, index)
				return err
			}); err != nil {
				if errors.Is(err, mail.ErrConflict) { // not stored
					continue
				}
				t.Fatalf("readDraftUploadChunk = %v", err)
			}
			out[fmt.Sprintf("chunk/%x/%d", upload.key.Digest[:4], index)] = digest(chunk)
		}
	}
	if len(seeded.records) > 0 {
		page, err := repository.UserRecordChanges(ctx, liveAccount, 0, userrecord.MaxPageSize)
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range page.Records {
			out["record/"+record.Kind+"/"+record.RecordID] = string(record.Payload)
		}
	}
	for _, entry := range seeded.operations {
		read, err := repository.ReadDurableOperation(ctx, liveAccount, entry.ID)
		if err != nil {
			t.Fatalf("ReadDurableOperation(%s) = %v", entry.ID, err)
		}
		out["operation/"+entry.ID] = string(read.Canonical)
	}
	if len(seeded.events) > 0 {
		events, err := repository.PendingNotificationEvents(ctx, liveAccount, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			out["event/"+event.EventID] = event.Preview
		}
	}
	return out
}

// liveContentTables names each family's table, a row label and its
// plaintext and sealed columns.
var liveContentTables = []struct {
	table, label  string
	plain, sealed []string
}{
	{"node_message_bodies", "message_id", []string{"body", "html_body", "list_unsubscribe", "list_unsubscribe_post"}, []string{"body_sealed", "html_body_sealed", "list_unsubscribe_sealed", "list_unsubscribe_post_sealed"}},
	{"node_drafts", "id", []string{"body", "markdown_body", "rfc5322"}, []string{"body_sealed", "markdown_body_sealed", "rfc5322_sealed"}},
	{"node_draft_upload_chunks", "encode(digest,'hex')||'/'||chunk_index", []string{"content"}, []string{"content_sealed"}},
	{"node_operations", "id", []string{"canonical_bytes"}, []string{"canonical_sealed"}},
	{"node_user_records", "kind||'/'||record_id", []string{"payload"}, []string{"payload_sealed"}},
	{"node_notification_events", "event_id", []string{"preview"}, []string{"preview_sealed"}},
}

// countPlaintextRows counts content rows that still hold plaintext.
func countPlaintextRows(t *testing.T, repository *Repository) int64 {
	t.Helper()
	var total int64
	for _, table := range liveContentTables {
		var conditions []string
		for _, column := range table.plain {
			conditions = append(conditions, "COALESCE(octet_length("+column+"),0)>0")
		}
		var n int64
		if err := repository.pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table.table+" WHERE "+strings.Join(conditions, " OR ")).Scan(&n); err != nil {
			t.Fatal(err)
		}
		total += n
	}
	return total
}

// sealedValues is every stored envelope, by table/row/column.
func sealedValues(t *testing.T, repository *Repository) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, table := range liveContentTables {
		rows, err := repository.pool.Query(context.Background(), "SELECT "+table.label+"::text, "+strings.Join(table.sealed, ",")+" FROM "+table.table)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var label string
			values := make([][]byte, len(table.sealed))
			targets := []any{&label}
			for i := range values {
				targets = append(targets, &values[i])
			}
			if err := rows.Scan(targets...); err != nil {
				t.Fatal(err)
			}
			for i, value := range values {
				if value != nil {
					out[table.table+"/"+label+"/"+table.sealed[i]] = value
				}
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func noBackfillSleep(ctx context.Context, _ time.Duration) error { return ctx.Err() }

func liveBackfill(repository *Repository) *contentseal.Backfill {
	return &contentseal.Backfill{Store: repository, Sealer: repository.ContentSealer(), Sleep: noBackfillSleep}
}

func contentSealVersion(t *testing.T, repository *Repository) (uint64, bool) {
	t.Helper()
	var version uint64
	err := repository.pool.QueryRow(context.Background(), "SELECT key_version FROM node_content_seal_state").Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return version, true
}

func TestLiveBackfillSealsLegacyRows(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	seeded := seedContent(t, repository, contentCounts{bodies: 1000, drafts: 49, largeDrafts: 1, uploads: 3, records: 50, operations: 20, events: 10})
	makeLegacy(t, repository, seeded)
	before := readContent(t, repository, seeded)
	if len(before) != 1000+50+6+50+20+10 {
		t.Fatalf("read %d rows before, want every seeded row", len(before))
	}
	version, err := repository.ContentSealer().CurrentVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if pending, err := repository.PendingContentSeal(ctx, version); err != nil || pending != 1000+50+6+50+20+10 {
		t.Fatalf("PendingContentSeal before = %d, %v", pending, err)
	}
	if complete, err := repository.ContentSealComplete(ctx, version); err != nil || complete {
		t.Fatalf("ContentSealComplete before = %t, %v", complete, err)
	}
	if err := liveBackfill(repository).Run(ctx); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if plain := countPlaintextRows(t, repository); plain != 0 {
		t.Fatalf("%d rows still hold plaintext", plain)
	}
	for _, table := range liveContentTables {
		var unsealed int64
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM "+table.table+" WHERE "+strings.Join(table.sealed, " IS NULL AND ")+" IS NULL").Scan(&unsealed); err != nil || unsealed != 0 {
			t.Fatalf("%s rows with no envelope = %d, %v", table.table, unsealed, err)
		}
	}
	for label, value := range sealedValues(t, repository) {
		if bytes.Contains(value, []byte("CANARY")) {
			t.Fatalf("%s holds the canary", label)
		}
		if v, err := contentseal.Version(value); err != nil || v != version {
			t.Fatalf("%s version = %d, %v", label, v, err)
		}
	}
	if after := readContent(t, repository, seeded); !reflect.DeepEqual(after, before) {
		for key, want := range before {
			if after[key] != want {
				t.Fatalf("%s read %q after, %q before", key, after[key], want)
			}
		}
		t.Fatalf("reads changed: %d after, %d before", len(after), len(before))
	}
	if got, ok := contentSealVersion(t, repository); !ok || got != version {
		t.Fatalf("node_content_seal_state = %d, %t; want %d", got, ok, version)
	}
	if pending, err := repository.PendingContentSeal(ctx, version); err != nil || pending != 0 {
		t.Fatalf("PendingContentSeal = %d, %v", pending, err)
	}
	if complete, err := repository.ContentSealComplete(ctx, version); err != nil || !complete {
		t.Fatalf("ContentSealComplete = %t, %v", complete, err)
	}
	// The search index was built from plaintext at ingest and is unchanged.
	if results, err := repository.Search(ctx, liveAccount, "canary-body", 5); err != nil || len(results) == 0 {
		t.Fatalf("Search after the backfill = %d results, %v", len(results), err)
	}
}

func TestLiveBackfillResumesAfterRestart(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	seeded := seedContent(t, repository, contentCounts{bodies: 10})
	makeLegacy(t, repository, seeded)
	before := readContent(t, repository, seeded)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	pauses := 0
	first := &contentseal.Backfill{Store: repository, Sealer: repository.ContentSealer(), Limit: 2, Sleep: func(ctx context.Context, d time.Duration) error {
		if d == contentseal.DefaultBackfillPause {
			if pauses++; pauses == 3 {
				cancel()
			}
		}
		return ctx.Err()
	}}
	if err := first.Run(runCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("first Run = %v, want context.Canceled", err)
	}
	sealedBefore := sealedValues(t, repository)
	if len(sealedBefore) != 2*3*2 {
		t.Fatalf("after 3 batches of 2 bodies %d envelopes are stored, want 12", len(sealedBefore))
	}
	if _, ok := contentSealVersion(t, repository); ok {
		t.Fatal("a cancelled run marked the tenant")
	}
	if err := liveBackfill(repository).Run(ctx); err != nil {
		t.Fatalf("second Run = %v", err)
	}
	sealedAfter := sealedValues(t, repository)
	for label, value := range sealedBefore {
		if !bytes.Equal(sealedAfter[label], value) {
			t.Fatalf("%s was sealed a second time", label)
		}
	}
	if len(sealedAfter) != 2*10 || countPlaintextRows(t, repository) != 0 {
		t.Fatalf("envelopes = %d, plaintext rows = %d", len(sealedAfter), countPlaintextRows(t, repository))
	}
	if after := readContent(t, repository, seeded); !reflect.DeepEqual(after, before) {
		t.Fatal("reads changed")
	}
}

func TestLiveBackfillLocksOneBatch(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	seeded := seedContent(t, repository, contentCounts{bodies: 5})
	makeLegacy(t, repository, seeded)
	updateWithTimeout := func(id string) error {
		tx, err := repository.pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout='100ms'"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "UPDATE node_message_bodies SET text_state=text_state WHERE account_id=$1 AND message_id=$2", liveAccount.String(), id); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	var outside, inside error
	calls := 0
	repository.contentBackfillHook = func(_ context.Context, family contentseal.Family, rows int, _ int64) {
		if family != contentseal.FamilyMessageBodies || calls > 0 {
			return
		}
		calls++
		if rows != 2 {
			t.Errorf("first body batch locked %d rows, want 2", rows)
		}
		outside = updateWithTimeout(seeded.bodies[4])
		inside = updateWithTimeout(seeded.bodies[0])
	}
	b := liveBackfill(repository)
	b.Limit = 2
	if err := b.Run(ctx); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if calls != 1 {
		t.Fatal("the batch hook did not run")
	}
	if outside != nil {
		t.Fatalf("a row outside the batch could not be updated during it: %v", outside)
	}
	var pgError *pgconn.PgError
	if !errors.As(inside, &pgError) || pgError.Code != "55P03" {
		t.Fatalf("a row inside the batch updated during it = %v, want lock_not_available", inside)
	}
}

func TestLiveBackfillSkipsRowsALiveWriterHolds(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	seeded := seedContent(t, repository, contentCounts{bodies: 3})
	makeLegacy(t, repository, seeded)
	held := seeded.bodies[1]
	writer, err := repository.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx)
	var body string
	if err := writer.QueryRow(ctx, "SELECT body FROM node_message_bodies WHERE account_id=$1 AND message_id=$2 FOR UPDATE", liveAccount.String(), held).Scan(&body); err != nil {
		t.Fatal(err)
	}
	next, sealed, done, err := repository.SealContentBatch(ctx, contentseal.FamilyMessageBodies, nil, 200, 32<<20)
	if err != nil || sealed != 2 || !done || len(next) == 0 {
		t.Fatalf("SealContentBatch with a held row = %q, %d, %t, %v; want 2 sealed and done", next, sealed, done, err)
	}
	var plain string
	if err := repository.pool.QueryRow(ctx, "SELECT body FROM node_message_bodies WHERE account_id=$1 AND message_id=$2", liveAccount.String(), held).Scan(&plain); err != nil || plain != body {
		t.Fatalf("held row body = %q, %v; want it untouched", plain, err)
	}
	// The live writer rewrites the row, sealed, and commits.
	_, envelope, err := repository.sealText(ctx, contentseal.BodyText, messageBodyRow(liveAccount.String(), held), body)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(ctx, "UPDATE node_message_bodies SET body='', body_sealed=$3 WHERE account_id=$1 AND message_id=$2", liveAccount.String(), held, envelope); err != nil {
		t.Fatal(err)
	}
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := liveBackfill(repository).Run(ctx); err != nil {
		t.Fatalf("Run = %v", err)
	}
	var stored []byte
	if err := repository.pool.QueryRow(ctx, "SELECT body_sealed FROM node_message_bodies WHERE account_id=$1 AND message_id=$2", liveAccount.String(), held).Scan(&stored); err != nil || !bytes.Equal(stored, envelope) {
		t.Fatalf("the writer's envelope was replaced (%v): the row was sealed twice", err)
	}
	if countPlaintextRows(t, repository) != 0 {
		t.Fatal("plaintext remains")
	}
}

// A held row whose writer does not rewrite its content (a state-only update)
// is still plaintext after the pass: Run walks again instead of marking.
func TestLiveBackfillWalksAgainForAHeldRowLeftPlain(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	seeded := seedContent(t, repository, contentCounts{bodies: 3})
	makeLegacy(t, repository, seeded)
	writer, err := repository.pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(ctx)
	if _, err := writer.Exec(ctx, "UPDATE node_message_bodies SET text_state=text_state WHERE account_id=$1 AND message_id=$2", liveAccount.String(), seeded.bodies[2]); err != nil {
		t.Fatal(err)
	}
	b := liveBackfill(repository)
	waits := 0
	b.Sleep = func(ctx context.Context, d time.Duration) error {
		if d == contentseal.BackfillPassRetryDelay {
			if waits++; waits == 1 {
				if err := writer.Commit(ctx); err != nil {
					t.Error(err)
				}
			}
		}
		return ctx.Err()
	}
	if err := b.Run(ctx); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if waits != 1 || countPlaintextRows(t, repository) != 0 {
		t.Fatalf("pass waits = %d, plaintext rows = %d", waits, countPlaintextRows(t, repository))
	}
	if _, ok := contentSealVersion(t, repository); !ok {
		t.Fatal("not marked")
	}
}

// liveFileKeys writes a version-1 and a version-2 master key file.
func liveFileKeys(t *testing.T) (v1, v2 string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"v1", "v2"} {
		key := make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), key, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "v1"), filepath.Join(dir, "v2")
}

func liveFileSealer(t *testing.T, repository *Repository, source secrets.FileMasterKeySource) *contentseal.Sealer {
	t.Helper()
	keys, err := tenantkeys.NewFileProvider(source)
	if err != nil {
		t.Fatal(err)
	}
	return contentseal.New(keys, repository.TenantOf)
}

func TestLiveBackfillResealsPreviousVersion(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	v1, v2 := liveFileKeys(t)
	repository.SetContentSealer(liveFileSealer(t, repository, secrets.FileMasterKeySource{CurrentPath: v1, CurrentVersion: 1}))
	// One draft spans two segments.
	seeded := seedContent(t, repository, contentCounts{bodies: 3, drafts: 2, draftBytes: contentseal.SegmentBytes + 100, uploads: 1, records: 2, operations: 2, events: 2})
	// A complete pass under v1.
	if err := liveBackfill(repository).Run(ctx); err != nil {
		t.Fatal(err)
	}
	if got, ok := contentSealVersion(t, repository); !ok || got != 1 {
		t.Fatalf("marked %d, %t; want 1", got, ok)
	}
	before := readContent(t, repository, seeded)
	sealedV1 := sealedValues(t, repository)
	repository.SetContentSealer(liveFileSealer(t, repository, secrets.FileMasterKeySource{CurrentPath: v2, CurrentVersion: 2, PreviousPath: v1, PreviousVersion: 1}))
	if pending, err := repository.PendingContentSeal(ctx, 2); err != nil || pending != 3+2+2+2+2+2 {
		t.Fatalf("PendingContentSeal(2) = %d, %v", pending, err)
	}
	if err := liveBackfill(repository).Run(ctx); err != nil {
		t.Fatalf("Run under v2 = %v", err)
	}
	sealedV2 := sealedValues(t, repository)
	if len(sealedV2) != len(sealedV1) {
		t.Fatalf("envelopes = %d, want %d", len(sealedV2), len(sealedV1))
	}
	for label, value := range sealedV2 {
		if v, err := contentseal.Version(value); err != nil || v != 2 {
			t.Fatalf("%s version = %d, %v; want 2", label, v, err)
		}
	}
	var segments int64
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_drafts WHERE rfc5322_bytes > $1 AND substring(rfc5322_sealed from $2 for 8) = $3", contentseal.SegmentBytes, contentseal.SegmentOffset(1)+2, binary.BigEndian.AppendUint64(nil, 2)).Scan(&segments); err != nil || segments != 2 {
		t.Fatalf("drafts whose second segment is v2 = %d, %v", segments, err)
	}
	if after := readContent(t, repository, seeded); !reflect.DeepEqual(after, before) {
		t.Fatal("reads changed")
	}
	if got, ok := contentSealVersion(t, repository); !ok || got != 2 {
		t.Fatalf("marked %d, %t; want 2", got, ok)
	}
	if pending, err := repository.PendingContentSeal(ctx, 2); err != nil || pending != 0 {
		t.Fatalf("PendingContentSeal(2) = %d, %v", pending, err)
	}
	// The guard allows a reseal under another version only when nothing else
	// changes, and never under the same version.
	operation := seeded.operations[0].ID
	for _, update := range []string{
		"UPDATE node_operations SET canonical_sealed=overlay(canonical_sealed placing '\\x0000000000000003'::bytea from 2 for 8), attempt=attempt+1 WHERE account_id=$1 AND id=$2",
		"UPDATE node_operations SET canonical_sealed=canonical_sealed||'\\x00'::bytea WHERE account_id=$1 AND id=$2",
	} {
		var pgError *pgconn.PgError
		if _, err := repository.pool.Exec(ctx, update, liveAccount.String(), operation); !errors.As(err, &pgError) || pgError.Code != "23514" {
			t.Fatalf("%s = %v, want 23514", update, err)
		}
	}
}

func TestLiveBackfillBatchBoundedByBytes(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	seeded := seedContent(t, repository, contentCounts{largeDrafts: 3})
	makeLegacy(t, repository, seeded)
	before := readContent(t, repository, seeded)
	type batch struct {
		rows  int
		bytes int64
	}
	var mu sync.Mutex
	var drafts []batch
	repository.contentBackfillHook = func(_ context.Context, family contentseal.Family, rows int, plaintext int64) {
		if family == contentseal.FamilyDrafts {
			mu.Lock()
			drafts = append(drafts, batch{rows, plaintext})
			mu.Unlock()
		}
	}
	if err := liveBackfill(repository).Run(ctx); err != nil {
		t.Fatalf("Run = %v", err)
	}
	sealedBatches := 0
	for _, b := range drafts {
		if b.rows > 1 || b.bytes > 36<<20 {
			t.Fatalf("a draft batch held %d rows and %d bytes; want one 35 MiB draft at most", b.rows, b.bytes)
		}
		if b.rows == 1 {
			sealedBatches++
		}
	}
	if sealedBatches != 3 {
		t.Fatalf("draft batches that sealed a row = %d (%v), want 3", sealedBatches, drafts)
	}
	if after := readContent(t, repository, seeded); !reflect.DeepEqual(after, before) {
		t.Fatal("reads changed")
	}
}

func TestLiveBackfillDropsExpiredUploads(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	now := time.Now()
	live := draftUploadContent(DraftUploadChunkBytes+500, 3)
	copy(live, "CANARY-LIVE")
	liveKey := draftUploadKeyFor(live)
	putDraftUploadChunk(t, repository, liveKey, live, 0, now)
	expired := draftUploadContent(DraftUploadChunkBytes+700, 4)
	expiredKey := draftUploadKeyFor(expired)
	putDraftUploadChunk(t, repository, expiredKey, expired, 0, now.Add(-25*time.Hour))
	putDraftUploadChunk(t, repository, expiredKey, expired, 1, now.Add(-25*time.Hour))
	makeLegacy(t, repository, seededContent{uploads: []seededUpload{{key: liveKey, content: live}, {key: expiredKey, content: expired}}})
	if uploads, chunks := countDraftUploadRows(t, repository); uploads != 2 || chunks != 3 {
		t.Fatalf("seeded %d uploads, %d chunks", uploads, chunks)
	}
	if err := liveBackfill(repository).Run(ctx); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if uploads, chunks := countDraftUploadRows(t, repository); uploads != 1 || chunks != 1 {
		t.Fatalf("after Run %d uploads, %d chunks; want only the live upload's chunk", uploads, chunks)
	}
	var plain, sealed []byte
	if err := repository.pool.QueryRow(ctx, "SELECT content, content_sealed FROM node_draft_upload_chunks WHERE account_id=$1 AND digest=$2", liveAccount.String(), liveKey.Digest[:]).Scan(&plain, &sealed); err != nil || len(plain) != 0 || sealed == nil {
		t.Fatalf("live chunk plain=%d sealed=%d, %v", len(plain), len(sealed), err)
	}
	if received := putDraftUploadChunk(t, repository, liveKey, live, 1, now); received != liveKey.TotalBytes {
		t.Fatalf("the sealed upload did not complete: received %d of %d", received, liveKey.TotalBytes)
	}
	content, err := repository.ReadDraftUploadContent(ctx, liveAccount, liveKey.Digest, liveKey.TotalBytes, now)
	if err != nil || !bytes.Equal(content, live) {
		t.Fatalf("ReadDraftUploadContent = %d bytes, %v", len(content), err)
	}
}

// A row the job cannot open (tampered, or sealed under a version the key no
// longer has) is skipped and reported; every other row is sealed, the tenant
// stays unmarked, and a second Run returns the same report instead of stalling.
func TestLiveBackfillSkipsRowsItCannotOpen(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	seeded := seedContent(t, repository, contentCounts{bodies: 4, records: 2})
	makeLegacy(t, repository, seeded)
	// m-0001 is sealed under version 9, which the key does not have.
	_, envelope, err := repository.sealText(ctx, contentseal.BodyText, messageBodyRow(liveAccount.String(), "m-0001"), "x")
	if err != nil {
		t.Fatal(err)
	}
	binary.BigEndian.PutUint64(envelope[1:9], 9)
	if _, err := repository.pool.Exec(ctx, "UPDATE node_message_bodies SET body='', body_sealed=$2, html_state='absent', html_body=NULL WHERE account_id=$1 AND message_id='m-0001'", liveAccount.String(), envelope); err != nil {
		t.Fatal(err)
	}
	version, err := repository.ContentSealer().CurrentVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		b := liveBackfill(repository)
		if err := b.Run(ctx); !errors.Is(err, contentseal.ErrRowsSkipped) {
			t.Fatalf("Run = %v, want ErrRowsSkipped", err)
		}
		skipped := b.Skipped()
		if len(skipped) != 1 || skipped[0].Family != contentseal.FamilyMessageBodies {
			t.Fatalf("Skipped = %v", skipped)
		}
		parts, err := contentseal.DecodeCursor(skipped[0].Key, 2)
		if err != nil || string(parts[0]) != liveAccount.String() || string(parts[1]) != "m-0001" {
			t.Fatalf("skipped row = %q, %v", parts, err)
		}
		if plain := countPlaintextRows(t, repository); plain != 0 {
			t.Fatalf("%d plaintext rows remain beside the skipped one", plain)
		}
		if _, ok := contentSealVersion(t, repository); ok {
			t.Fatal("a tenant with an unopenable row was marked complete")
		}
		if pending, err := repository.PendingContentSeal(ctx, version); err != nil || pending != 1 {
			t.Fatalf("PendingContentSeal = %d, %v; want the skipped row", pending, err)
		}
	}
}

// The cursor of every family round-trips the row key the repository binds,
// and a malformed cursor is refused rather than restarting the walk.
func TestLiveBackfillRefusesAMalformedCursor(t *testing.T) {
	repository, _ := liveRepository(t)
	if _, _, _, err := repository.SealContentBatch(context.Background(), contentseal.FamilyDrafts, []byte{0, 0, 0, 9, 'x'}, 10, 1<<20); err == nil {
		t.Fatal("a malformed cursor was accepted")
	}
	if _, _, _, err := repository.SealContentBatch(context.Background(), contentseal.Family("other"), nil, 10, 1<<20); err == nil {
		t.Fatal("an unknown family was accepted")
	}
}
