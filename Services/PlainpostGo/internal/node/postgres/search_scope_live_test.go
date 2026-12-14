package postgres

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// scopeMailbox is one logical mailbox under test and the provider revision
// its next page commits after.
type scopeMailbox struct {
	logical  identity.LogicalMailboxID
	revision uint64
}

func newScopeMailbox(t *testing.T, repository *Repository, fill byte) *scopeMailbox {
	t.Helper()
	logical := logicalMailboxID(t, bytes.Repeat([]byte{fill}, 32))
	if err := repository.EnsureProviderMailbox(context.Background(), liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	return &scopeMailbox{logical: logical}
}

// scopeMessage is a message whose subject is "Quarterly", whose sender is
// ada@example.test and whose text body, HTML body and attachment name hold
// the given words only.
func scopeMessage(id, body string) mail.Message {
	return mail.Message{
		ID: mail.MessageID(id), ThreadID: mail.ThreadID("thread-" + id),
		From:       []mail.Address{{DisplayName: "Ada", Mailbox: "ada@example.test"}},
		To:         []mail.Address{{Mailbox: "bob@example.test"}},
		Subject:    "Quarterly",
		Body:       body,
		TextBody:   mail.BodyValue{State: mail.BodyComplete, Value: body},
		HTMLBody:   mail.BodyValue{State: mail.BodyComplete, Value: "<p>" + body + "html</p>"},
		ReceivedAt: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC),
		Attachments: []mail.Attachment{{
			PartID: "2", Filename: body + "llama.pdf", MIME: "application/pdf", Size: 3,
		}},
	}
}

// commit commits messages as the mailbox's next provider page (200 a page).
func (box *scopeMailbox) commit(t *testing.T, repository *Repository, messages ...mail.Message) {
	t.Helper()
	for len(messages) > 0 {
		page := messages[:min(200, len(messages))]
		messages = messages[len(page):]
		delta := mail.ProviderDelta{
			LogicalMailbox:   box.logical,
			Provider:         mail.ProviderMailbox{ID: "inbox", Epoch: 1},
			ExpectedRevision: box.revision, Revision: box.revision + 1,
			ExpectedCursor: cursorFor(box.revision), Cursor: cursorFor(box.revision + 1),
		}
		for _, message := range page {
			delta.Messages = append(delta.Messages, message)
			delta.Memberships = append(delta.Memberships, mail.Membership{
				LogicalMailbox: box.logical, Provider: delta.Provider, RawID: "raw-" + string(message.ID), MessageID: message.ID,
			})
		}
		if _, err := repository.CommitProjectionDelta(context.Background(), liveAccount, delta); err != nil {
			t.Fatalf("CommitProjectionDelta = %v", err)
		}
		box.revision++
	}
}

func (box *scopeMailbox) commitMany(t *testing.T, repository *Repository, prefix string, count int, body string) {
	t.Helper()
	messages := make([]mail.Message, 0, count)
	for index := range count {
		messages = append(messages, scopeMessage(fmt.Sprintf("%s-%04d", prefix, index), body))
	}
	box.commit(t, repository, messages...)
}

// searchCount is how many of the mailbox's messages a v1 search for query
// finds (at most 201).
func searchCount(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, query string) int {
	t.Helper()
	page, err := repository.SearchPage(context.Background(), liveAccount, false, []identity.LogicalMailboxID{logical}, query, nil, 201)
	if err != nil {
		t.Fatalf("SearchPage(%q) = %v", query, err)
	}
	return len(page.Results)
}

// scopeCounts maps search_scope to the count of the mailbox's rows holding it.
func scopeCounts(t *testing.T, repository *Repository, logical identity.LogicalMailboxID) map[int16]int {
	t.Helper()
	rows, err := repository.pool.Query(context.Background(), `SELECT message.search_scope,count(*) FROM node_messages AS message
		WHERE message.account_id=$1 AND EXISTS (SELECT 1 FROM node_memberships AS membership WHERE membership.account_id=message.account_id AND membership.message_id=message.id AND membership.logical_mailbox=$2)
		GROUP BY 1`, liveAccount.String(), logical.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	counts, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (struct {
		scope int16
		count int
	}, error) {
		var value struct {
			scope int16
			count int
		}
		return value, row.Scan(&value.scope, &value.count)
	})
	if err != nil {
		t.Fatal(err)
	}
	result := map[int16]int{}
	for _, value := range counts {
		result[value.scope] = value.count
	}
	return result
}

func messageScope(t *testing.T, repository *Repository, id string) int16 {
	t.Helper()
	var scope int16
	if err := repository.pool.QueryRow(context.Background(), "SELECT search_scope FROM node_messages WHERE account_id=$1 AND id=$2", liveAccount.String(), id).Scan(&scope); err != nil {
		t.Fatal(err)
	}
	return scope
}

// rebuildAll runs RebuildSearchBatch until nothing remains and returns the
// number of batches.
func rebuildAll(t *testing.T, repository *Repository) int {
	t.Helper()
	for batches := 1; ; batches++ {
		_, remaining, err := repository.RebuildSearchBatch(context.Background(), liveAccount, 500)
		if err != nil {
			t.Fatalf("RebuildSearchBatch = %v", err)
		}
		if !remaining {
			return batches
		}
		if batches > 100 {
			t.Fatal("RebuildSearchBatch never finished")
		}
	}
}

func putSearchSettings(t *testing.T, repository *Repository, update SearchSettingsUpdate) {
	t.Helper()
	if _, err := repository.PutSearchSettings(context.Background(), liveAccount, true, update); err != nil {
		t.Fatalf("PutSearchSettings = %v", err)
	}
}

func requireNotRebuilding(t *testing.T, repository *Repository) {
	t.Helper()
	settings, err := repository.SearchSettings(context.Background(), liveAccount, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, mailbox := range settings.Accounts {
		if mailbox.Rebuilding {
			t.Fatalf("mailbox %x still rebuilding: %+v", mailbox.Logical.Bytes(), settings)
		}
	}
}

func TestLiveCommitHonoursTheSetting(t *testing.T) {
	repository, _ := liveRepository(t)
	m1, m2 := newScopeMailbox(t, repository, 0x41), newScopeMailbox(t, repository, 0x42)
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: true, Overrides: map[identity.LogicalMailboxID]SearchOverride{m1.logical: SearchOverrideOff}})
	m1.commit(t, repository, scopeMessage("m1-message", "zebra"))
	m2.commit(t, repository, scopeMessage("m2-message", "zebra"))
	if scope := messageScope(t, repository, "m1-message"); scope != searchScopeHeaders {
		t.Fatalf("M1 (off) message search_scope = %d, want 1", scope)
	}
	if scope := messageScope(t, repository, "m2-message"); scope != searchScopeFull {
		t.Fatalf("M2 (on) message search_scope = %d, want 2", scope)
	}
	if got := searchCount(t, repository, m1.logical, "zebra"); got != 0 {
		t.Fatalf("M1 search for a body word found %d, want 0", got)
	}
	if got := searchCount(t, repository, m1.logical, "zebrallama.pdf"); got != 0 {
		t.Fatalf("M1 search for an attachment name found %d, want 0", got)
	}
	for _, header := range []string{"Quarterly", "ada@example.test", "bob@example.test"} {
		if got := searchCount(t, repository, m1.logical, header); got != 1 {
			t.Fatalf("M1 search for header %q found %d, want 1", header, got)
		}
	}
	if got := searchCount(t, repository, m2.logical, "zebra"); got != 1 {
		t.Fatalf("M2 search for a body word found %d, want 1", got)
	}
	// A recommit of the message keeps the scope its mailbox's setting asks for.
	m1.commit(t, repository, scopeMessage("m1-message", "walrus"))
	if scope := messageScope(t, repository, "m1-message"); scope != searchScopeHeaders {
		t.Fatalf("recommitted M1 message search_scope = %d, want 1", scope)
	}
	if got := searchCount(t, repository, m1.logical, "walrus"); got != 0 {
		t.Fatalf("recommitted M1 message body found %d, want 0", got)
	}
}

func TestLiveCommitFollowsTheConfigDefault(t *testing.T) {
	repository, _ := liveRepository(t)
	box := newScopeMailbox(t, repository, 0x41)
	repository.SetSearchBodyIndexDefault(false)
	box.commit(t, repository, scopeMessage("default-off", "zebra"))
	if scope := messageScope(t, repository, "default-off"); scope != searchScopeHeaders {
		t.Fatalf("search_scope under an off config default = %d, want 1", scope)
	}
	// A stored choice wins over the config default.
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: true})
	rebuildAll(t, repository)
	box.commit(t, repository, scopeMessage("stored-on", "zebra"))
	if scope := messageScope(t, repository, "stored-on"); scope != searchScopeFull {
		t.Fatalf("search_scope under a stored on = %d, want 2", scope)
	}
}

func TestLiveTurningOffRemovesBodyTerms(t *testing.T) {
	repository, _ := liveRepository(t)
	box := newScopeMailbox(t, repository, 0x41)
	box.commitMany(t, repository, "off", 1200, "zebra")
	if counts := scopeCounts(t, repository, box.logical); counts[searchScopeFull] != 1200 {
		t.Fatalf("scopes before = %v, want 1200 full", counts)
	}
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	if batches := rebuildAll(t, repository); batches != 3 {
		t.Fatalf("rebuild took %d batches of 500, want 3", batches)
	}
	if counts := scopeCounts(t, repository, box.logical); counts[searchScopeHeaders] != 1200 || len(counts) != 1 {
		t.Fatalf("scopes after = %v, want 1200 headers-only", counts)
	}
	if got := searchCount(t, repository, box.logical, "zebra"); got != 0 {
		t.Fatalf("search for a body-only word found %d, want 0", got)
	}
	if got := searchCount(t, repository, box.logical, "Quarterly"); got != 201 {
		t.Fatalf("search for the subject found %d, want 201 (the page bound)", got)
	}
	requireNotRebuilding(t, repository)
}

func TestLiveTurningOnRestoresBodyTerms(t *testing.T) {
	repository, _ := liveRepository(t)
	box := newScopeMailbox(t, repository, 0x41)
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	box.commitMany(t, repository, "on", 1200, "zebra")
	if got := searchCount(t, repository, box.logical, "zebra"); got != 0 {
		t.Fatalf("headers-only search for a body word found %d, want 0", got)
	}
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: true})
	if batches := rebuildAll(t, repository); batches != 3 {
		t.Fatalf("rebuild took %d batches of 500, want 3", batches)
	}
	if counts := scopeCounts(t, repository, box.logical); counts[searchScopeFull] != 1200 || len(counts) != 1 {
		t.Fatalf("scopes after = %v, want 1200 full", counts)
	}
	// The bodies are sealed: the rebuild read them through the open path.
	if got := searchCount(t, repository, box.logical, "zebra"); got != 201 {
		t.Fatalf("search for a body word found %d, want 201 (the page bound)", got)
	}
	// Beside a plain part the HTML part isn't indexed: search reads the plain part, as the device does
	// (bodytext.SearchableBodyText).
	if got := searchCount(t, repository, box.logical, "zebrahtml"); got != 0 {
		t.Fatalf("search for a word of the HTML beside a plain part found %d, want 0", got)
	}
	requireNotRebuilding(t, repository)
}

func TestLiveCommitDuringRebuildEndsInTheFinalScope(t *testing.T) {
	repository, _ := liveRepository(t)
	box := newScopeMailbox(t, repository, 0x41)
	box.commitMany(t, repository, "flip", 1200, "zebra")
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	if rewritten, remaining, err := repository.RebuildSearchBatch(context.Background(), liveAccount, 500); err != nil || rewritten != 500 || !remaining {
		t.Fatalf("first batch = %d, %t, %v; want 500, true", rewritten, remaining, err)
	}
	box.commit(t, repository, scopeMessage("newcomer", "walrus"))
	if scope := messageScope(t, repository, "newcomer"); scope != searchScopeHeaders {
		t.Fatalf("message committed while off: search_scope %d, want 1", scope)
	}
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: true})
	rebuildAll(t, repository)
	if counts := scopeCounts(t, repository, box.logical); counts[searchScopeFull] != 1201 || len(counts) != 1 {
		t.Fatalf("scopes after = %v, want 1201 full", counts)
	}
	page, err := repository.SearchPage(context.Background(), liveAccount, true, nil, "walrus", nil, 10)
	if err != nil || len(page.Results) != 1 || page.Results[0].MessageID != "newcomer" {
		t.Fatalf("search for the newcomer's body word = %+v, %v", page.Results, err)
	}
	requireNotRebuilding(t, repository)
}

// The batch holds the rows it rewrites locked from the read to the write, so
// a commit of the same message waits and its newer document wins (F2).
func TestLiveRebuildDoesNotOverwriteAConcurrentCommit(t *testing.T) {
	repository, _ := liveRepository(t)
	box := newScopeMailbox(t, repository, 0x41)
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	box.commit(t, repository, scopeMessage("raced", "zebra"))
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: true})
	committed := make(chan error, 1)
	hooked := false
	repository.searchRebuildHook = func(context.Context, identity.LogicalMailboxID) error {
		if hooked {
			return nil
		}
		hooked = true
		delta := mail.ProviderDelta{
			LogicalMailbox: box.logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1},
			ExpectedRevision: box.revision, Revision: box.revision + 1,
			ExpectedCursor: cursorFor(box.revision), Cursor: cursorFor(box.revision + 1),
			Messages: []mail.Message{scopeMessage("raced", "walrus")},
			Memberships: []mail.Membership{{
				LogicalMailbox: box.logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "raw-raced", MessageID: "raced",
			}},
		}
		go func() {
			_, err := repository.CommitProjectionDelta(context.Background(), liveAccount, delta)
			committed <- err
		}()
		select {
		case err := <-committed:
			t.Errorf("a commit of a row the batch holds finished during the batch: %v", err)
			committed <- err
		case <-time.After(500 * time.Millisecond):
		}
		return nil
	}
	rebuildAll(t, repository)
	repository.searchRebuildHook = nil
	if err := <-committed; err != nil {
		t.Fatalf("concurrent commit = %v", err)
	}
	if got := searchCount(t, repository, box.logical, "walrus"); got != 1 {
		t.Fatalf("the concurrent commit's body word found %d, want 1", got)
	}
	if got := searchCount(t, repository, box.logical, "zebra"); got != 0 {
		t.Fatalf("the rebuild's stale body word found %d, want 0", got)
	}
}

func TestLiveRebuildBatchBumpsTheSearchRevisionOnlyWhenItRewrites(t *testing.T) {
	repository, _ := liveRepository(t)
	box := newScopeMailbox(t, repository, 0x41)
	box.commitMany(t, repository, "rev", 3, "zebra")
	revision := func() uint64 {
		var value uint64
		if err := repository.pool.QueryRow(context.Background(), "SELECT revision FROM node_search_revisions WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), box.logical.Bytes()).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	before := revision()
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	if rewritten, remaining, err := repository.RebuildSearchBatch(context.Background(), liveAccount, 2); err != nil || rewritten != 2 || !remaining {
		t.Fatalf("first batch = %d, %t, %v", rewritten, remaining, err)
	}
	if got := revision(); got != before+1 {
		t.Fatalf("revision after a rewriting batch = %d, want %d", got, before+1)
	}
	if rewritten, remaining, err := repository.RebuildSearchBatch(context.Background(), liveAccount, 2); err != nil || rewritten != 1 || remaining {
		t.Fatalf("second batch = %d, %t, %v", rewritten, remaining, err)
	}
	if got := revision(); got != before+2 {
		t.Fatalf("revision after the second batch = %d, want %d", got, before+2)
	}
	// An empty queue rewrites nothing and bumps nothing.
	if rewritten, remaining, err := repository.RebuildSearchBatch(context.Background(), liveAccount, 2); err != nil || rewritten != 0 || remaining {
		t.Fatalf("empty batch = %d, %t, %v", rewritten, remaining, err)
	}
	// A queued rebuild with nothing to rewrite finishes without a bump.
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: true})
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	if rewritten, remaining, err := repository.RebuildSearchBatch(context.Background(), liveAccount, 2); err != nil || rewritten != 0 || remaining {
		t.Fatalf("no-op batch = %d, %t, %v", rewritten, remaining, err)
	}
	if got := revision(); got != before+2 {
		t.Fatalf("revision after a no-op batch = %d, want %d", got, before+2)
	}
	requireNotRebuilding(t, repository)
}

// A rebuild to headers never opens a sealed body, so it works with no key.
func TestLiveRebuildToHeadersNeedsNoKey(t *testing.T) {
	repository, _ := liveRepository(t)
	box := newScopeMailbox(t, repository, 0x41)
	box.commitMany(t, repository, "nokey", 3, "zebra")
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	repository.SetContentSealer(nil)
	if _, remaining, err := repository.RebuildSearchBatch(context.Background(), liveAccount, 500); err != nil || remaining {
		t.Fatalf("headers rebuild without a key = %t, %v", remaining, err)
	}
	if counts := scopeCounts(t, repository, box.logical); counts[searchScopeHeaders] != 3 {
		t.Fatalf("scopes = %v, want 3 headers-only", counts)
	}
}

// F1: the effective setting of an account with no stored choice is the cell
// default; when that changes, ReconcileSearchScopes queues the mailboxes
// whose rows no longer match, and drops a queued rebuild that no longer
// applies.
func TestLiveRebuilderReconcilesAConfigDefaultChange(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	m1 := newScopeMailbox(t, repository, 0x41)
	m1.commitMany(t, repository, "m1", 3, "zebra")
	if queued, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil || queued != 0 {
		t.Fatalf("ReconcileSearchScopes with matching rows = %d, %v; want 0", queued, err)
	}
	// M2 is new: its applied scope is unknown until the next reconcile.
	m2 := newScopeMailbox(t, repository, 0x42)
	repository.SetSearchBodyIndexDefault(false)
	// M2 has no rows, so nothing of it needs rewriting.
	if queued, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil || queued != 1 {
		t.Fatalf("ReconcileSearchScopes after the default changed = %d, %v; want 1", queued, err)
	}
	settings, err := repository.SearchSettings(ctx, liveAccount, false)
	if err != nil || len(settings.Accounts) != 2 || settings.Accounts[0].Logical != m1.logical || !settings.Accounts[0].Rebuilding || settings.Accounts[1].Logical != m2.logical || settings.Accounts[1].Rebuilding {
		t.Fatalf("SearchSettings = %+v, %v; want M1 rebuilding only", settings, err)
	}
	// Reconciling again keeps the queued rebuild's progress.
	if _, err := repository.pool.Exec(ctx, "UPDATE node_search_rebuilds SET after_message='m1-0000'"); err != nil {
		t.Fatal(err)
	}
	if queued, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil || queued != 1 {
		t.Fatalf("second ReconcileSearchScopes = %d, %v", queued, err)
	}
	var after string
	if err := repository.pool.QueryRow(ctx, "SELECT after_message FROM node_search_rebuilds").Scan(&after); err != nil || after != "m1-0000" {
		t.Fatalf("after_message = %q, %v; want the progress kept", after, err)
	}
	// The default changes back before the rebuild ran: M1's queued rebuild
	// no longer applies. M2's applied scope is now known to be headers-only
	// (it was read under off), so it is queued; it has no rows to rewrite.
	repository.SetSearchBodyIndexDefault(true)
	if queued, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil || queued != 1 {
		t.Fatalf("ReconcileSearchScopes after the default changed back = %d, %v; want 1 (M2)", queued, err)
	}
	var queuedM1 int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_search_rebuilds WHERE logical_mailbox=$1", m1.logical.Bytes()).Scan(&queuedM1); err != nil || queuedM1 != 0 {
		t.Fatalf("M1 queued rebuilds = %d, %v; want 0", queuedM1, err)
	}
	repository.SetSearchBodyIndexDefault(false)
	if _, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	rebuildAll(t, repository)
	if counts := scopeCounts(t, repository, m1.logical); counts[searchScopeHeaders] != 3 || len(counts) != 1 {
		t.Fatalf("scopes after = %v, want 3 headers-only", counts)
	}
	// A stored choice pins the account: the cell default no longer applies.
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	repository.SetSearchBodyIndexDefault(true)
	if queued, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil || queued != 0 {
		t.Fatalf("ReconcileSearchScopes with a stored choice = %d, %v; want 0", queued, err)
	}
}

// F11: in headers-only mode no body text reaches any table, the search
// document included. Every row of every table in the schema (pg_class, so no
// table is skipped for want of a privilege) is read as text (bytea as hex)
// and searched for the body canaries. One message is an orphan: its
// membership went away while the index was on (I2).
func TestLiveHeadersOnlyDumpHoldsNoBodyCanary(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	box := newScopeMailbox(t, repository, 0x41)
	// Attachment names are readable metadata (node_attachments), so the
	// canaries are in the bodies only.
	canaryMessage := func(id, body string) mail.Message {
		message := scopeMessage(id, body)
		message.Attachments[0].Filename = "llama.pdf"
		return message
	}
	// One message turned off by a rebuild, one orphaned under the full
	// index (its membership deleted outside a projection commit, as a
	// provider reimport does), one written headers-only.
	box.commit(t, repository, canaryMessage("before", "canarybodyrebuilt"), canaryMessage("orphan", "canarybodyorphan"))
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_memberships WHERE account_id=$1 AND message_id='orphan'", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if scope := messageScope(t, repository, "orphan"); scope != searchScopeFull {
		t.Fatalf("orphan search_scope before = %d, want 2", scope)
	}
	repository.SetSearchBodyIndexDefault(false)
	if _, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	rebuildAll(t, repository)
	box.commit(t, repository, canaryMessage("after", "canarybodycommitted"))
	tables, err := repository.pool.Query(ctx, "SELECT relname FROM pg_class WHERE relnamespace=current_schema()::regnamespace AND relkind IN ('r','p') ORDER BY 1")
	if err != nil {
		t.Fatal(err)
	}
	names, err := pgx.CollectRows(tables, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(names, "node_messages") || !slices.Contains(names, "node_search_applied") {
		t.Fatalf("tables = %v, want the schema's tables", names)
	}
	var dump strings.Builder
	for _, name := range names {
		var text *string
		if err := repository.pool.QueryRow(ctx, "SELECT string_agg(row_value::text, E'\\n') FROM "+pgx.Identifier{name}.Sanitize()+" AS row_value").Scan(&text); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if text != nil {
			dump.WriteString(*text)
			dump.WriteByte('\n')
		}
	}
	text := strings.ToLower(dump.String())
	if !strings.Contains(text, "quarterly") {
		t.Fatal("the scan holds no readable subject; it would be vacuous")
	}
	for _, canary := range []string{"canarybodyrebuilt", "canarybodyorphan", "canarybodycommitted"} {
		if index := strings.Index(text, canary); index >= 0 {
			t.Fatalf("the database holds the body canary %q in plaintext: %q", canary, text[max(0, index-200):min(len(text), index+60)])
		}
		if strings.Contains(text, hex.EncodeToString([]byte(canary))) {
			t.Fatalf("the database holds the body canary %q in a bytea", canary)
		}
	}
	if scope := messageScope(t, repository, "orphan"); scope != searchScopeHeaders {
		t.Fatalf("orphan search_scope after = %d, want 1", scope)
	}
	// Attachment names are readable metadata, but never in the search
	// document of a headers-only row.
	var documents string
	if err := repository.pool.QueryRow(ctx, "SELECT string_agg(search_document::text, ' ') FROM node_messages").Scan(&documents); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(documents, "llama") || strings.Contains(documents, "canary") {
		t.Fatalf("headers-only search documents hold body or attachment terms: %s", documents)
	}
}

// removeMembership commits a page that removes id's membership.
func (box *scopeMailbox) removeMembership(t *testing.T, repository *Repository, id string) {
	t.Helper()
	delta := mail.ProviderDelta{
		LogicalMailbox: box.logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		ExpectedRevision: box.revision, Revision: box.revision + 1,
		ExpectedCursor: cursorFor(box.revision), Cursor: cursorFor(box.revision + 1),
		MembershipRemovals: []mail.MembershipRemoval{{LogicalMailbox: box.logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "raw-" + id}},
	}
	if _, err := repository.CommitProjectionDelta(context.Background(), liveAccount, delta); err != nil {
		t.Fatalf("remove membership: %v", err)
	}
	box.revision++
}

// addMembership commits a page that gives id a membership again, without
// the message.
func (box *scopeMailbox) addMembership(t *testing.T, repository *Repository, id string) {
	t.Helper()
	delta := mail.ProviderDelta{
		LogicalMailbox: box.logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		ExpectedRevision: box.revision, Revision: box.revision + 1,
		ExpectedCursor: cursorFor(box.revision), Cursor: cursorFor(box.revision + 1),
		Memberships: []mail.Membership{{LogicalMailbox: box.logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "raw2-" + id, MessageID: mail.MessageID(id)}},
	}
	if _, err := repository.CommitProjectionDelta(context.Background(), liveAccount, delta); err != nil {
		t.Fatalf("add membership: %v", err)
	}
	box.revision++
}

// I2: a commit that leaves a message with no membership rewrites it
// headers-only; a later membership in a body-indexed mail account queues
// that account's rebuild, which restores the body terms.
func TestLiveOrphanedMessageIsHeadersOnlyUntilFoundAgain(t *testing.T) {
	repository, _ := liveRepository(t)
	box := newScopeMailbox(t, repository, 0x41)
	box.commit(t, repository, scopeMessage("wanderer", "zebra"), scopeMessage("stayer", "zebra"))
	if _, err := repository.ReconcileSearchScopes(context.Background(), liveAccount); err != nil {
		t.Fatal(err)
	}
	box.removeMembership(t, repository, "wanderer")
	if scope := messageScope(t, repository, "wanderer"); scope != searchScopeHeaders {
		t.Fatalf("orphan search_scope = %d, want 1", scope)
	}
	var document string
	if err := repository.pool.QueryRow(context.Background(), "SELECT search_document::text FROM node_messages WHERE id='wanderer'").Scan(&document); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(document, "zebra") || !strings.Contains(document, "quarterly") {
		t.Fatalf("orphan document = %s, want headers only", document)
	}
	box.addMembership(t, repository, "wanderer")
	settings, err := repository.SearchSettings(context.Background(), liveAccount, true)
	if err != nil || !settings.Accounts[0].Rebuilding {
		t.Fatalf("SearchSettings = %+v, %v; want a rebuild queued for the found message", settings, err)
	}
	rebuildAll(t, repository)
	if scope := messageScope(t, repository, "wanderer"); scope != searchScopeFull {
		t.Fatalf("found message search_scope = %d, want 2", scope)
	}
	if got := searchCount(t, repository, box.logical, "zebra"); got != 2 {
		t.Fatalf("body word found %d, want 2", got)
	}
}

// I1: a target-2 row whose sealed body does not open is skipped; the rest
// of the mailbox is rebuilt and the queue row finishes.
func TestLiveRebuildSkipsACorruptEnvelope(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	box := newScopeMailbox(t, repository, 0x41)
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	box.commitMany(t, repository, "env", 3, "zebra")
	sealed := []byte{}
	if err := repository.pool.QueryRow(ctx, "SELECT body_sealed FROM node_message_bodies WHERE message_id='env-0001'").Scan(&sealed); err != nil || len(sealed) < 50 {
		t.Fatalf("sealed body = %d bytes, %v", len(sealed), err)
	}
	sealed[len(sealed)-1] ^= 0xff
	if _, err := repository.pool.Exec(ctx, "UPDATE node_message_bodies SET body_sealed=$1 WHERE message_id='env-0001'", sealed); err != nil {
		t.Fatal(err)
	}
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: true})
	rebuildAll(t, repository)
	requireNotRebuilding(t, repository)
	if counts := scopeCounts(t, repository, box.logical); counts[searchScopeFull] != 2 || counts[searchScopeHeaders] != 1 {
		t.Fatalf("scopes = %v, want 2 full and the corrupt one headers-only", counts)
	}
	if scope := messageScope(t, repository, "env-0001"); scope != searchScopeHeaders {
		t.Fatalf("corrupt message search_scope = %d, want 1", scope)
	}
	// M1: the mailbox isn't fully indexed, so its marker stays unknown and
	// search never reports its bodies as searched.
	var markers int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_search_applied WHERE logical_mailbox=$1", box.logical.Bytes()).Scan(&markers); err != nil || markers != 0 {
		t.Fatalf("applied markers after a rebuild that skipped a row = %d, %v; want none", markers, err)
	}
	if settings, err := repository.SearchSettings(ctx, liveAccount, true); err != nil || !settings.Accounts[0].Effective || settings.Accounts[0].BodiesIndexed {
		t.Fatalf("SearchSettings = %+v, %v; want on and BodiesIndexed false", settings, err)
	}
}

// M1/M2: BodiesIndexed follows the applied marker only: false before the
// first reconcile after a default flip, true once the rebuild finishes.
func TestLiveBodiesIndexedFollowsTheAppliedMarker(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	box := newScopeMailbox(t, repository, 0x41)
	repository.SetSearchBodyIndexDefault(false)
	box.commitMany(t, repository, "flip", 3, "zebra")
	if _, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	indexed := func() (effective, indexed bool) {
		t.Helper()
		_, settings, err := repository.SearchPageAndSettings(ctx, liveAccount, true, nil, "zebra", nil, 10)
		if err != nil || len(settings.Accounts) != 1 {
			t.Fatalf("SearchPageAndSettings = %+v, %v", settings, err)
		}
		return settings.Accounts[0].Effective, settings.Accounts[0].BodiesIndexed
	}
	if effective, got := indexed(); effective || got {
		t.Fatalf("off: effective %t, indexed %t", effective, got)
	}
	repository.SetSearchBodyIndexDefault(true)
	if effective, got := indexed(); !effective || got {
		t.Fatalf("default flipped before the reconcile: effective %t, indexed %t; want on and not indexed", effective, got)
	}
	if queued, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil || queued != 1 {
		t.Fatalf("ReconcileSearchScopes = %d, %v", queued, err)
	}
	if _, got := indexed(); got {
		t.Fatal("indexed while the rebuild is queued")
	}
	rebuildAll(t, repository)
	if effective, got := indexed(); !effective || !got {
		t.Fatalf("after the rebuild: effective %t, indexed %t; want both", effective, got)
	}
}

// M3: a repository nobody configured fails closed: no bodies are kept.
func TestLiveRepositoryDefaultsToNoBodyIndex(t *testing.T) {
	if (&Repository{}).searchBodyIndexDefault() {
		t.Fatal("zero-value default is on; want off")
	}
}

// I1: a headers-only rebuild never decodes anything it cannot do without:
// a row whose address columns do not decode is indexed by its sender,
// recipients and subject.
func TestLiveHeadersRebuildIndexesARowWhoseAddressesDoNotDecode(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	box := newScopeMailbox(t, repository, 0x41)
	message := scopeMessage("odd", "zebra")
	message.Sender = "Ada Sender"
	box.commit(t, repository, message)
	if _, err := repository.pool.Exec(ctx, "ALTER TABLE node_messages DROP CONSTRAINT node_messages_from_addresses"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, `UPDATE node_messages SET from_addresses='[{"mailbox":"ada@example.test","unknown":1}]' WHERE id='odd'`); err != nil {
		t.Fatal(err)
	}
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	rebuildAll(t, repository)
	requireNotRebuilding(t, repository)
	if scope := messageScope(t, repository, "odd"); scope != searchScopeHeaders {
		t.Fatalf("search_scope = %d, want 1", scope)
	}
	if got := searchCount(t, repository, box.logical, "zebra"); got != 0 {
		t.Fatalf("body word found %d, want 0", got)
	}
	for _, header := range []string{"Quarterly", "Ada"} {
		if got := searchCount(t, repository, box.logical, header); got != 1 {
			t.Fatalf("header %q found %d, want 1", header, got)
		}
	}
}

// I1: with the key down, a mail account turned off is rebuilt even though
// one turned on (and sorted first) cannot be.
func TestLiveTurnOffRebuildRunsDuringAKeyOutage(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	on, off := newScopeMailbox(t, repository, 0x41), newScopeMailbox(t, repository, 0x42)
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: true, Overrides: map[identity.LogicalMailboxID]SearchOverride{on.logical: SearchOverrideOff}})
	on.commitMany(t, repository, "on", 3, "zebra")
	off.commitMany(t, repository, "off", 3, "zebra")
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false, Overrides: map[identity.LogicalMailboxID]SearchOverride{on.logical: SearchOverrideOn}})
	repository.SetContentSealer(nil)
	var failure error
	for range 5 {
		if _, _, failure = repository.RebuildSearchBatch(ctx, liveAccount, 500); failure != nil {
			break
		}
	}
	if !errors.Is(failure, tenantkeys.ErrUnavailable) {
		t.Fatalf("RebuildSearchBatch with only the turned-on rebuild left = %v, want tenantkeys.ErrUnavailable", failure)
	}
	if counts := scopeCounts(t, repository, off.logical); counts[searchScopeHeaders] != 3 || len(counts) != 1 {
		t.Fatalf("turned-off scopes = %v, want 3 headers-only", counts)
	}
	settings, err := repository.SearchSettings(ctx, liveAccount, true)
	if err != nil || !settings.Accounts[0].Rebuilding || settings.Accounts[1].Rebuilding {
		t.Fatalf("SearchSettings = %+v, %v; want only the turned-on account rebuilding", settings, err)
	}
	withLiveSealer(repository)
	rebuildAll(t, repository)
	if counts := scopeCounts(t, repository, on.logical); counts[searchScopeFull] != 3 {
		t.Fatalf("turned-on scopes = %v, want 3 full", counts)
	}
}

// I1: a mail account whose batch fails does not stall another's.
func TestLiveRebuildMovesPastAFailingMailbox(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	first, second := newScopeMailbox(t, repository, 0x41), newScopeMailbox(t, repository, 0x42)
	first.commitMany(t, repository, "first", 3, "zebra")
	second.commitMany(t, repository, "second", 3, "zebra")
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	broken := errors.New("broken batch")
	repository.searchRebuildHook = func(_ context.Context, logical identity.LogicalMailboxID) error {
		if logical == first.logical {
			return broken
		}
		return nil
	}
	var failure error
	for range 5 {
		if _, _, failure = repository.RebuildSearchBatch(ctx, liveAccount, 2); failure != nil {
			break
		}
	}
	if !errors.Is(failure, broken) {
		t.Fatalf("RebuildSearchBatch with only the failing rebuild left = %v", failure)
	}
	if counts := scopeCounts(t, repository, second.logical); counts[searchScopeHeaders] != 3 || len(counts) != 1 {
		t.Fatalf("second mailbox scopes = %v, want 3 headers-only", counts)
	}
	repository.searchRebuildHook = nil
	rebuildAll(t, repository)
	requireNotRebuilding(t, repository)
}

// I3: reconcile reads a mail account's rows only while its applied scope is
// unknown; afterwards a restart costs no scan, a settings change none, and a
// commit under the same setting keeps the applied scope.
func TestLiveReconcileReadsRowsOnlyWhileTheAppliedScopeIsUnknown(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	m1, m2 := newScopeMailbox(t, repository, 0x41), newScopeMailbox(t, repository, 0x42)
	m1.commitMany(t, repository, "m1", 3, "zebra")
	m2.commitMany(t, repository, "m2", 3, "zebra")
	var scans []identity.LogicalMailboxID
	repository.searchReconcileScanHook = func(logical identity.LogicalMailboxID) { scans = append(scans, logical) }
	reconcile := func(wantQueued, wantScans int) {
		t.Helper()
		scans = nil
		queued, err := repository.ReconcileSearchScopes(ctx, liveAccount)
		if err != nil || queued != wantQueued || len(scans) != wantScans {
			t.Fatalf("ReconcileSearchScopes = %d queued, %d scans, %v; want %d, %d", queued, len(scans), err, wantQueued, wantScans)
		}
	}
	reconcile(0, 2) // the first: unknown, read once
	reconcile(0, 0) // a restart
	m1.commit(t, repository, scopeMessage("m1-new", "zebra"))
	reconcile(0, 0) // a commit under the same setting
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	reconcile(2, 0) // a settings change: known to differ
	rebuildAll(t, repository)
	reconcile(0, 0) // the finished rebuild recorded the applied scope
	var applied int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_search_applied WHERE scope=3").Scan(&applied); err != nil || applied != 2 {
		t.Fatalf("applied scopes = %d, %v; want 2 headers-only", applied, err)
	}
	// A cell default flip under a stored choice changes nothing either.
	repository.SetSearchBodyIndexDefault(true)
	reconcile(0, 0)
	// Losing the applied scope (a rebuild batch in flight) costs one read.
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_search_applied WHERE logical_mailbox=$1", m2.logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	reconcile(0, 1)
}

func TestLiveRebuildSearchBatchRefusesBadInput(t *testing.T) {
	repository, _ := liveRepository(t)
	if _, _, err := repository.RebuildSearchBatch(context.Background(), identity.AccountID{}, 500); err == nil {
		t.Fatal("RebuildSearchBatch(zero account) = nil error")
	}
	if _, _, err := repository.RebuildSearchBatch(context.Background(), liveAccount, 0); err == nil {
		t.Fatal("RebuildSearchBatch(limit 0) = nil error")
	}
	if _, _, err := repository.RebuildSearchBatch(context.Background(), liveAccount, 1); errors.Is(err, mail.ErrConflict) {
		t.Fatalf("RebuildSearchBatch(empty queue) = %v", err)
	}
}

// refuseSearchWrites makes PostgreSQL refuse every non-empty search document
// written for message id with SQLSTATE code (a test-schema trigger).
func refuseSearchWrites(t *testing.T, repository *Repository, id, code string) {
	t.Helper()
	ctx := context.Background()
	for _, statement := range []string{
		"DROP TRIGGER IF EXISTS refuse_search ON node_messages",
		`CREATE OR REPLACE FUNCTION refuse_search() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'refused' USING ERRCODE = '` + code + `'; END $$`,
		`CREATE TRIGGER refuse_search BEFORE UPDATE OF search_document ON node_messages FOR EACH ROW WHEN (NEW.id = '` + id + `' AND NEW.search_document <> ''::tsvector) EXECUTE FUNCTION refuse_search()`,
	} {
		if _, err := repository.pool.Exec(ctx, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

// N5: target 2 skips a row only for a data error; an operational error
// (here disk full) fails the batch, which rewrites nothing and keeps its
// queue row for a later retry.
func TestLiveTurnOnRebuildFailsOnAnOperationalError(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	box := newScopeMailbox(t, repository, 0x41)
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	box.commitMany(t, repository, "op", 3, "zebra")
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: true})
	refuseSearchWrites(t, repository, "op-0001", "53100")
	if _, remaining, err := repository.RebuildSearchBatch(ctx, liveAccount, 500); err == nil || !remaining {
		t.Fatalf("RebuildSearchBatch under disk full = %t, %v; want an error with the rebuild still queued", remaining, err)
	}
	if counts := scopeCounts(t, repository, box.logical); counts[searchScopeHeaders] != 3 {
		t.Fatalf("scopes after a failed batch = %v, want all 3 untouched", counts)
	}
	settings, err := repository.SearchSettings(ctx, liveAccount, true)
	if err != nil || !settings.Accounts[0].Rebuilding {
		t.Fatalf("SearchSettings = %+v, %v; want still rebuilding", settings, err)
	}
	// A data error is the row's own: it is skipped and the rest rebuilt.
	refuseSearchWrites(t, repository, "op-0001", "22021")
	rebuildAll(t, repository)
	requireNotRebuilding(t, repository)
	if counts := scopeCounts(t, repository, box.logical); counts[searchScopeFull] != 2 || counts[searchScopeHeaders] != 1 {
		t.Fatalf("scopes = %v, want 2 full and the refused one headers-only", counts)
	}
}

// N1: a headers-only row PostgreSQL refuses gets an empty document, by
// running the batch again with it set aside, never by a savepoint.
func TestLiveTurnOffRebuildEmptiesARefusedRow(t *testing.T) {
	repository, _ := liveRepository(t)
	box := newScopeMailbox(t, repository, 0x41)
	box.commitMany(t, repository, "ref", 3, "zebra")
	refuseSearchWrites(t, repository, "ref-0001", "54000")
	putSearchSettings(t, repository, SearchSettingsUpdate{Default: false})
	rebuildAll(t, repository)
	requireNotRebuilding(t, repository)
	if counts := scopeCounts(t, repository, box.logical); counts[searchScopeHeaders] != 3 {
		t.Fatalf("scopes = %v, want 3 headers-only", counts)
	}
	var document string
	if err := repository.pool.QueryRow(context.Background(), "SELECT search_document::text FROM node_messages WHERE id='ref-0001'").Scan(&document); err != nil || document != "" {
		t.Fatalf("refused row document = %q, %v; want empty", document, err)
	}
	if got := searchCount(t, repository, box.logical, "zebra"); got != 0 {
		t.Fatalf("body word found %d, want 0", got)
	}
}

// N1: neither the rebuild nor the orphaning commit takes a subtransaction
// (a savepoint); a transaction past 64 of them overflows the backend's
// subtransaction cache and slows every snapshot in the cluster.
func TestSearchRebuildTakesNoSavepoint(t *testing.T) {
	source, err := os.ReadFile("search_settings.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{".Begin(", "SAVEPOINT", "BeginTx("} {
		if strings.Contains(string(source), forbidden) {
			t.Fatalf("search_settings.go contains %q", forbidden)
		}
	}
}

// N3: the reconcile's first read of a mail account (applied scope unknown)
// also sees the account's orphans, as a headers-only batch does.
func TestLiveReconcileSeesAFullDocumentOrphan(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	box := newScopeMailbox(t, repository, 0x41)
	box.commit(t, repository, scopeMessage("lost", "zebra"))
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_memberships WHERE account_id=$1 AND message_id='lost'", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	repository.SetSearchBodyIndexDefault(false)
	box.commitMany(t, repository, "member", 3, "zebra")
	if counts := scopeCounts(t, repository, box.logical); counts[searchScopeHeaders] != 3 || len(counts) != 1 {
		t.Fatalf("member scopes = %v, want 3 headers-only", counts)
	}
	if queued, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil || queued != 1 {
		t.Fatalf("ReconcileSearchScopes with a full-document orphan = %d, %v; want 1", queued, err)
	}
	rebuildAll(t, repository)
	if scope := messageScope(t, repository, "lost"); scope != searchScopeHeaders {
		t.Fatalf("orphan search_scope = %d, want 1", scope)
	}
}

// N4: a commit under a scope other than the applied one deletes the
// applied scope, so the next reconcile reads the mail account again and
// queues it.
func TestLiveCommitUnderAnotherScopeForgetsTheAppliedScope(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	box := newScopeMailbox(t, repository, 0x41)
	box.commitMany(t, repository, "old", 3, "zebra")
	if _, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	applied := func() int {
		var count int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_search_applied WHERE logical_mailbox=$1", box.logical.Bytes()).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	if applied() != 1 {
		t.Fatal("the first reconcile recorded no applied scope")
	}
	box.commit(t, repository, scopeMessage("same", "zebra"))
	if applied() != 1 {
		t.Fatal("a commit under the applied scope deleted it")
	}
	repository.SetSearchBodyIndexDefault(false)
	box.commit(t, repository, scopeMessage("other", "zebra"))
	if applied() != 0 {
		t.Fatal("a commit under another scope kept the applied scope")
	}
	var scans int
	repository.searchReconcileScanHook = func(identity.LogicalMailboxID) { scans++ }
	if queued, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil || queued != 1 || scans != 1 {
		t.Fatalf("ReconcileSearchScopes = %d queued, %d scans, %v; want 1, 1", queued, scans, err)
	}
}

// The weighted index's upgrade (0127): rows written before it hold a flat document on a legacy scope (1 or 2). The
// reconcile at start finds them and queues their mail account's rebuild; the rebuild rewrites them weighted, after
// which a field finds the sender only in the sender's class and the applied marker records the new full scope.
func TestLiveLegacyFlatDocumentsAreRewrittenWeighted(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	box := newScopeMailbox(t, repository, 0x52)
	box.commitMany(t, repository, "legacy", 3, "zebra")
	// What 0126's binary left: flat documents, scope 2, an applied marker the migration dropped.
	if _, err := repository.pool.Exec(ctx, "UPDATE node_messages SET search_document=to_tsvector('simple','Quarterly ada@example.test zebra'),search_scope=2 WHERE account_id=$1", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_search_applied WHERE account_id=$1", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if queued, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil || queued != 1 {
		t.Fatalf("reconcile = %d, %v; want the mail account queued", queued, err)
	}
	if rewritten, remaining, err := repository.RebuildSearchBatch(ctx, liveAccount, 100); err != nil || rewritten != 3 || remaining {
		t.Fatalf("rebuild = %d, %t, %v; want the three rows rewritten", rewritten, remaining, err)
	}
	var legacy int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_messages WHERE account_id=$1 AND search_scope<>$2", liveAccount.String(), searchScopeFull).Scan(&legacy); err != nil || legacy != 0 {
		t.Fatalf("rows not on the weighted full scope = %d, %v", legacy, err)
	}
	if got := searchCount(t, repository, box.logical, "from:ada"); got != 3 {
		t.Fatalf("from:ada finds %d, want 3 (the sender's class)", got)
	}
	if got := searchCount(t, repository, box.logical, "subject:ada"); got != 0 {
		t.Fatalf("subject:ada finds %d, want none", got)
	}
	if got := searchCount(t, repository, box.logical, "zebra"); got != 3 {
		t.Fatalf("zebra finds %d, want 3 (the body)", got)
	}
	if queued, err := repository.ReconcileSearchScopes(ctx, liveAccount); err != nil || queued != 0 {
		t.Fatalf("second reconcile = %d, %v; want nothing left to queue", queued, err)
	}
	settings, err := repository.SearchSettings(ctx, liveAccount, true)
	if err != nil || len(settings.Accounts) != 1 || !settings.Accounts[0].BodiesIndexed {
		t.Fatalf("settings = %+v, %v; want the bodies indexed", settings, err)
	}
}
