package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type seedMessage struct {
	ID, Thread, RFC, Subject, Sender string
	Received                         time.Time
}

// seedThread stores messages as members of the provider mailbox providerMailbox, which holds
// role (none for a plain folder), and marks that mailbox synced (an observed UIDVALIDITY).
// It writes the projection rows directly, like seedMailboxCopy.
func seedThread(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, providerMailbox string, role provider.SpecialUse, messages []seedMessage) {
	t.Helper()
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, providerMailbox, 1); err != nil {
		t.Fatal(err)
	}
	if role != provider.SpecialUseNone {
		if err := repository.EnsureProviderMailboxRole(ctx, liveAccount, logical, providerMailbox, 1, role); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repository.pool.Exec(ctx, `UPDATE node_provider_mailboxes SET observed_uid_validity=1 WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id=$3 AND active`, liveAccount.String(), logical.Bytes(), providerMailbox); err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		for _, statement := range []struct {
			query string
			args  []any
		}{
			{`INSERT INTO node_threads(account_id,id) VALUES($1,$2) ON CONFLICT DO NOTHING`, []any{liveAccount.String(), message.Thread}},
			{`INSERT INTO node_messages(account_id,id,thread_id,sender,subject,received_at,search_document,rfc_message_id) VALUES($1,$2,$3,$4,$5,$6,to_tsvector('simple',''),$7)`,
				[]any{liveAccount.String(), message.ID, message.Thread, message.Sender, message.Subject, message.Received, message.RFC}},
			{`INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id) VALUES($1,$2,$3,1,$4,$4)`, []any{liveAccount.String(), logical.Bytes(), providerMailbox, message.ID}},
		} {
			if _, err := repository.pool.Exec(ctx, statement.query, statement.args...); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestLiveSnoozeLifecycle(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedThread(t, repository, logical, "INBOX", provider.SpecialUseInbox, []seedMessage{
		{ID: "m1", Thread: "T", RFC: "<m1@x>", Subject: "Plans", Sender: "Ada", Received: time.Unix(100, 0)},
		{ID: "m2", Thread: "T", RFC: "<m2@x>", Subject: "Re: Plans", Sender: "Ada", Received: time.Unix(200, 0)},
	})
	seedThread(t, repository, logical, "Archive", provider.SpecialUseArchive, []seedMessage{
		{ID: "m0", Thread: "T", RFC: "<m0@x>", Subject: "Plans", Sender: "Ada", Received: time.Unix(50, 0)},
	})

	inbox, err := repository.InboxThreadMembers(ctx, liveAccount, logical, "m2")
	if err != nil || inbox.ThreadID != "T" || len(inbox.Refs) != 2 || inbox.Refs[0].MessageID != "m1" || inbox.Refs[1].RFCMessageID != "<m2@x>" || inbox.Subject != "Re: Plans" {
		t.Fatalf("InboxThreadMembers = %#v, %v", inbox, err)
	}
	if _, err := repository.InboxThreadMembers(ctx, liveAccount, logical, "m0"); err != nil {
		t.Fatalf("snoozing from an archived message of an Inbox thread works: %v", err)
	}

	insertTestJob(t, repository, logical, "sjob-1", "snooze_return", "scheduled", `{"message_id":"m2"}`, time.Now().Add(time.Hour))
	snooze := Snooze{AccountID: liveAccount, JobID: "sjob-1", LogicalMailbox: logical, ThreadID: "T", FolderPath: "",
		WakeAt: time.Unix(10_000, 0), Refs: inbox.Refs, Subject: inbox.Subject, Sender: inbox.Sender, State: SnoozeAwaitingFolder}
	err = repository.Transact(ctx, func(tx pgx.Tx) error { return repository.InsertSnooze(ctx, tx, snooze) })
	if err != nil {
		t.Fatal(err)
	}
	if awaiting, err := repository.AwaitingFolderSnoozes(ctx, 10); err != nil || len(awaiting) != 1 || awaiting[0].JobID != "sjob-1" {
		t.Fatalf("AwaitingFolderSnoozes = %#v, %v", awaiting, err)
	}

	if path, found, synced, err := repository.SnoozeFolder(ctx, liveAccount, logical); err != nil || found || synced || path != "" {
		t.Fatalf("SnoozeFolder before save = %q %t %t %v", path, found, synced, err)
	}
	if stored, err := repository.SaveSnoozeFolder(ctx, liveAccount, logical, "Plainpost/Snoozed"); err != nil || stored != "Plainpost/Snoozed" {
		t.Fatalf("SaveSnoozeFolder = %q, %v", stored, err)
	}
	if stored, err := repository.SaveSnoozeFolder(ctx, liveAccount, logical, "INBOX.Plainpost.Snoozed"); err != nil || stored != "Plainpost/Snoozed" {
		t.Fatalf("a second save = %q, %v; want the first save to win", stored, err)
	}
	if path, found, synced, err := repository.SnoozeFolder(ctx, liveAccount, logical); err != nil || !found || synced || path != "Plainpost/Snoozed" {
		t.Fatalf("SnoozeFolder before sync = %q %t %t %v", path, found, synced, err)
	}
	seedThread(t, repository, logical, "Plainpost/Snoozed", provider.SpecialUseNone, []seedMessage{
		{ID: "m2-moved", Thread: "T2", RFC: "<m2@x>", Subject: "Re: Plans", Sender: "Ada", Received: time.Unix(200, 0)},
	})
	if path, found, synced, err := repository.SnoozeFolder(ctx, liveAccount, logical); err != nil || !found || path != "Plainpost/Snoozed" || !synced {
		t.Fatalf("SnoozeFolder = %q %t %t %v", path, found, synced, err)
	}

	err = repository.Transact(ctx, func(tx pgx.Tx) error {
		if err := repository.SetSnoozeFolder(ctx, tx, liveAccount, "sjob-1", "Plainpost/Snoozed"); err != nil {
			return err
		}
		if moved, err := repository.SetSnoozeState(ctx, tx, liveAccount, "sjob-1", SnoozeActive, SnoozeAwaitingFolder); err != nil || !moved {
			t.Fatalf("activate = %t, %v", moved, err)
		}
		if again, err := repository.SetSnoozeState(ctx, tx, liveAccount, "sjob-1", SnoozeActive, SnoozeAwaitingFolder); err != nil || again {
			t.Fatalf("a state change from a state the snooze has left = %t, %v", again, err)
		}
		if byThread, err := repository.WakeableSnoozes(ctx, tx, liveAccount, "T", nil); err != nil || len(byThread) != 1 {
			t.Fatalf("by thread = %#v, %v", byThread, err)
		}
		if byReference, err := repository.WakeableSnoozes(ctx, tx, liveAccount, "other", []string{"<m1@x>"}); err != nil || len(byReference) != 1 {
			t.Fatalf("by reference = %#v, %v", byReference, err)
		}
		if none, err := repository.WakeableSnoozes(ctx, tx, liveAccount, "", []string{"<other@x>"}); err != nil || len(none) != 0 {
			t.Fatalf("unrelated = %#v, %v", none, err)
		}
		if err := repository.SetSnoozeWake(ctx, tx, liveAccount, "sjob-1", time.Unix(20_000, 0), SnoozeModeStandard); err != nil {
			return err
		}
		return repository.MarkEarlyWake(ctx, tx, liveAccount, "sjob-1")
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := repository.SnoozeByJob(ctx, liveAccount, "sjob-1")
	if err != nil || got.State != SnoozeActive || !got.EarlyWake || len(got.Refs) != 2 || !got.WakeAt.Equal(time.Unix(20_000, 0)) || got.FolderPath != "Plainpost/Snoozed" || got.LogicalMailbox != logical || got.AccountID != liveAccount {
		t.Fatalf("SnoozeByJob = %#v, %v", got, err)
	}
	if _, err := repository.SnoozeByJob(ctx, liveAccount, "missing"); err == nil {
		t.Fatal("SnoozeByJob found a snooze that doesn't exist")
	}
	present, err := repository.RefsStillInFolder(ctx, liveAccount, logical, "Plainpost/Snoozed", got.Refs)
	if err != nil || len(present) != 1 || present[0].MessageID != "m2-moved" {
		t.Fatalf("RefsStillInFolder = %#v, %v", present, err)
	}
	err = repository.Transact(ctx, func(tx pgx.Tx) error {
		id, err := ingest.ActionQueue{}.Enqueue(ctx, tx, ingest.Action{AccountID: liveAccount.String(), MailboxID: identity.EncodeLogicalMailboxID(logical),
			MessageID: "m1", Kind: ingest.ActionMove, DestinationPath: "Plainpost/Snoozed", Source: "snooze", SourceRef: "sjob-1:in"})
		if err != nil || id == "" {
			return err
		}
		if cancelled, err := repository.CancelPendingIngestActionsInTx(ctx, tx, liveAccount, "snooze", "sjob-1:in"); err != nil || cancelled != 1 {
			t.Fatalf("cancelled = %d, %v", cancelled, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if states, err := repository.IngestActionStatus(ctx, liveAccount, "snooze", "sjob-1:in"); err != nil || len(states) != 1 || states[0].State != "failed" {
		t.Fatalf("after cancel = %#v, %v", states, err)
	}
	if back, err := repository.RefsInInbox(ctx, liveAccount, logical, got.Refs); err != nil || len(back) != 2 || back[1].MessageID != "m2" {
		t.Fatalf("RefsInInbox = %#v, %v (m1 and m2 are still in INBOX in this fixture)", back, err)
	}
	err = repository.Transact(ctx, func(tx pgx.Tx) error {
		if moved, err := repository.SetSnoozeState(ctx, tx, liveAccount, "sjob-1", SnoozeReturning, SnoozeActive); err != nil || !moved {
			t.Fatalf("returning = %t, %v", moved, err)
		}
		if wakeable, err := repository.WakeableSnoozes(ctx, tx, liveAccount, "T", nil); err != nil || len(wakeable) != 0 {
			t.Fatalf("a returning snooze is not woken again = %#v, %v", wakeable, err)
		}
		if returning, err := repository.ReturnedBySnooze(ctx, tx, liveAccount, []string{"<m2@x>"}); err != nil || !returning["<m2@x>"] {
			t.Fatalf("while returning = %v, %v", returning, err)
		}
		if moved, err := repository.SetSnoozeState(ctx, tx, liveAccount, "sjob-1", SnoozeReturned, SnoozeReturning); err != nil || !moved {
			t.Fatalf("returned = %t, %v", moved, err)
		}
		returned, err := repository.ReturnedBySnooze(ctx, tx, liveAccount, []string{"<m2@x>", "<other@x>"})
		if err != nil || !returned["<m2@x>"] || returned["<other@x>"] {
			t.Fatalf("ReturnedBySnooze = %v, %v", returned, err)
		}
		if none, err := repository.ReturnedBySnooze(ctx, tx, liveAccount, nil); err != nil || len(none) != 0 {
			t.Fatalf("ReturnedBySnooze(nil) = %v, %v", none, err)
		}
		if _, err := repository.SetSnoozeState(ctx, tx, liveAccount, "sjob-1", SnoozeFailed, SnoozeReturned); err != nil {
			return err
		}
		// The rescue moves a failed snooze's mail back: the rules leave that alone too.
		if rescued, err := repository.ReturnedBySnooze(ctx, tx, liveAccount, []string{"<m2@x>"}); err != nil || !rescued["<m2@x>"] {
			t.Fatalf("after a rescue = %v, %v", rescued, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if failed, err := repository.RecentlyFinishedSnoozes(ctx, time.Now().Add(-time.Hour), 10); err != nil || len(failed) != 1 || failed[0].JobID != "sjob-1" {
		t.Fatalf("RecentlyFinishedSnoozes = %#v, %v", failed, err)
	}
	if failed, err := repository.RecentlyFinishedSnoozes(ctx, time.Now().Add(time.Hour), 10); err != nil || len(failed) != 0 {
		t.Fatalf("RecentlyFinishedSnoozes after the window = %#v, %v", failed, err)
	}
}

// The rescue sweep sees every snooze that ended, however it ended, and never the live ones;
// a live snooze's messages are reported so the sweep leaves them in the folder.
func TestLiveTheRescueSweepSeesEveryEndedSnoozeAndKnowsWhatLiveOnesHold(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedThread(t, repository, logical, "INBOX", provider.SpecialUseInbox, []seedMessage{
		{ID: "m1", Thread: "T", RFC: "<m1@x>", Subject: "Plans", Sender: "Ada", Received: time.Unix(100, 0)},
	})
	states := map[string]string{"s-returned": SnoozeReturned, "s-cancelled": SnoozeCancelled, "s-failed": SnoozeFailed,
		"s-active": SnoozeActive, "s-returning": SnoozeReturning, "s-awaiting": SnoozeAwaitingFolder}
	for job, state := range states {
		insertTestJob(t, repository, logical, job, "snooze_return", "scheduled", `{"message_id":"m1"}`, time.Now().Add(time.Hour))
		refs := []SnoozeRef{{MessageID: "id-" + job, RFCMessageID: "<" + job + "@x>"}}
		if err := repository.Transact(ctx, func(tx pgx.Tx) error {
			// One live snooze per conversation: each its own thread.
			return repository.InsertSnooze(ctx, tx, Snooze{AccountID: liveAccount, JobID: job, LogicalMailbox: logical, ThreadID: "T-" + job,
				WakeAt: time.Now().Add(time.Hour), Refs: refs, State: state})
		}); err != nil {
			t.Fatal(err)
		}
	}
	finished, err := repository.RecentlyFinishedSnoozes(ctx, time.Now().Add(-time.Hour), 10)
	if err != nil || len(finished) != 3 {
		t.Fatalf("RecentlyFinishedSnoozes = %#v, %v", finished, err)
	}
	for _, snooze := range finished {
		if snooze.State != SnoozeReturned && snooze.State != SnoozeCancelled && snooze.State != SnoozeFailed {
			t.Fatalf("a live snooze was swept: %#v", snooze)
		}
	}
	held, err := repository.LiveSnoozeRefKeys(ctx, liveAccount, logical, "s-active")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"<s-returning@x>": true, "id-s-returning": true, "<s-awaiting@x>": true, "id-s-awaiting": true}
	if len(held) != len(want) {
		t.Fatalf("LiveSnoozeRefKeys = %v, want %v (the excepted snooze and ended ones hold nothing)", held, want)
	}
	for key := range want {
		if !held[key] {
			t.Fatalf("LiveSnoozeRefKeys = %v, missing %s", held, key)
		}
	}
	if err := repository.Transact(ctx, func(tx pgx.Tx) error {
		returned, err := repository.ReturnedBySnooze(ctx, tx, liveAccount, []string{"<s-returned@x>", "<s-cancelled@x>", "<s-failed@x>", "<s-returning@x>", "<s-active@x>"})
		if err != nil || len(returned) != 4 || returned["<s-active@x>"] {
			t.Fatalf("ReturnedBySnooze = %v, %v", returned, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A message that isn't in any Inbox conversation can't be snoozed; neither can an unknown one.
func TestLiveInboxThreadMembersNeedsAnInboxMessage(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedThread(t, repository, logical, "INBOX", provider.SpecialUseInbox, nil)
	seedThread(t, repository, logical, "Archive", provider.SpecialUseArchive, []seedMessage{
		{ID: "a1", Thread: "A", RFC: "<a1@x>", Subject: "Old", Sender: "Ada", Received: time.Unix(10, 0)},
	})
	if _, err := repository.InboxThreadMembers(ctx, liveAccount, logical, "a1"); err == nil {
		t.Fatal("an archived-only conversation was offered for snooze")
	}
	if _, err := repository.InboxThreadMembers(ctx, liveAccount, logical, "missing"); err == nil {
		t.Fatal("an unknown message was offered for snooze")
	}
}

// The account's snooze rows and folder go with the projection purge.
func TestLiveSnoozesArePurgedWithTheProjection(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedThread(t, repository, logical, "INBOX", provider.SpecialUseInbox, []seedMessage{
		{ID: "m1", Thread: "T", RFC: "<m1@x>", Subject: "Plans", Sender: "Ada", Received: time.Unix(100, 0)},
	})
	insertTestJob(t, repository, logical, "sjob-p", "snooze_return", "scheduled", `{"message_id":"m1"}`, time.Now().Add(time.Hour))
	if err := repository.Transact(ctx, func(tx pgx.Tx) error {
		return repository.InsertSnooze(ctx, tx, Snooze{AccountID: liveAccount, JobID: "sjob-p", LogicalMailbox: logical, ThreadID: "T",
			WakeAt: time.Now().Add(time.Hour), Refs: []SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}, State: SnoozeActive})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.SaveSnoozeFolder(ctx, liveAccount, logical, "Plainpost/Snoozed"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.PurgeAccount(ctx, liveAccount); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"node_snoozes", "node_snooze_folders"} {
		var count int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM "+table+" WHERE account_id=$1", liveAccount.String()).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s after purge = %d, %v", table, count, err)
		}
	}
}

// The recorded folder moves only from the path the caller saw.
func TestLiveReplaceSnoozeFolderIsACompareAndSwap(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedThread(t, repository, logical, "INBOX", provider.SpecialUseInbox, nil)
	if _, err := repository.ReplaceSnoozeFolder(ctx, liveAccount, logical, "Plainpost/Snoozed", "Other"); err == nil {
		t.Fatal("replaced a folder that was never recorded")
	}
	if _, err := repository.SaveSnoozeFolder(ctx, liveAccount, logical, "Plainpost/Snoozed"); err != nil {
		t.Fatal(err)
	}
	if stored, err := repository.ReplaceSnoozeFolder(ctx, liveAccount, logical, "Stale", "Other"); err != nil || stored != "Plainpost/Snoozed" {
		t.Fatalf("replace from a stale path = %q, %v", stored, err)
	}
	if stored, err := repository.ReplaceSnoozeFolder(ctx, liveAccount, logical, "Plainpost/Snoozed", "INBOX/Plainpost/Snoozed"); err != nil || stored != "INBOX/Plainpost/Snoozed" {
		t.Fatalf("replace = %q, %v", stored, err)
	}
}

// Subject and sender are display copies: a long one is cut at a character boundary, never
// a failed snooze. More refs than a row holds is refused, never silently capped.
func TestLiveInsertSnoozeBoundsItsDisplayCopiesAndRefusesTooManyMessages(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedThread(t, repository, logical, "INBOX", provider.SpecialUseInbox, nil)
	insertTestJob(t, repository, logical, "sjob-long", "snooze_return", "scheduled", `{"message_id":"m1"}`, time.Now().Add(time.Hour))
	subject := strings.Repeat("é", 1024) // 2 KB
	sender := strings.Repeat("Ä", 450)
	err := repository.Transact(ctx, func(tx pgx.Tx) error {
		return repository.InsertSnooze(ctx, tx, Snooze{AccountID: liveAccount, JobID: "sjob-long", LogicalMailbox: logical, ThreadID: "T",
			WakeAt: time.Now().Add(time.Hour), Refs: []SnoozeRef{{MessageID: "m1", RFCMessageID: "<m1@x>"}}, Subject: subject, Sender: sender, State: SnoozeActive})
	})
	if err != nil {
		t.Fatalf("InsertSnooze with a 2 KB subject = %v", err)
	}
	got, err := repository.SnoozeByJob(ctx, liveAccount, "sjob-long")
	if err != nil || len(got.Subject) > 998 || !utf8.ValidString(got.Subject) || got.Subject != subject[:998] || utf8.RuneCountInString(got.Sender) != 400 {
		t.Fatalf("stored subject %d bytes (valid %t), sender %d chars, %v", len(got.Subject), utf8.ValidString(got.Subject), utf8.RuneCountInString(got.Sender), err)
	}
	refs := make([]SnoozeRef, MaxSnoozeRefs+1)
	for index := range refs {
		refs[index] = SnoozeRef{MessageID: fmt.Sprintf("m%d", index), RFCMessageID: fmt.Sprintf("<m%d@x>", index)}
	}
	insertTestJob(t, repository, logical, "sjob-many", "snooze_return", "scheduled", `{"message_id":"m1"}`, time.Now().Add(time.Hour))
	err = repository.Transact(ctx, func(tx pgx.Tx) error {
		return repository.InsertSnooze(ctx, tx, Snooze{AccountID: liveAccount, JobID: "sjob-many", LogicalMailbox: logical, ThreadID: "T",
			WakeAt: time.Now().Add(time.Hour), Refs: refs, State: SnoozeActive})
	})
	if !errors.Is(err, ErrSnoozeTooLong) {
		t.Fatalf("InsertSnooze with %d refs = %v; want ErrSnoozeTooLong", len(refs), err)
	}
}

func TestLiveInboxThreadMembersRefusesAConversationTooLongToSnooze(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedThread(t, repository, logical, "INBOX", provider.SpecialUseInbox, nil)
	for _, statement := range []string{
		`INSERT INTO node_threads(account_id,id) VALUES($1,'long')`,
		`INSERT INTO node_messages(account_id,id,thread_id,received_at,search_document,rfc_message_id)
			SELECT $1,'long-'||n,'long',to_timestamp(n),to_tsvector('simple',''),'<long-'||n||'@x>' FROM generate_series(1,501) n`,
		`INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id)
			SELECT $1,$2,'INBOX',1,'long-'||n,'long-'||n FROM generate_series(1,501) n`,
	} {
		args := []any{liveAccount.String()}
		if strings.Contains(statement, "$2") {
			args = append(args, logical.Bytes())
		}
		if _, err := repository.pool.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repository.InboxThreadMembers(ctx, liveAccount, logical, "long-1"); !errors.Is(err, ErrSnoozeTooLong) {
		t.Fatalf("InboxThreadMembers of 501 messages = %v; want ErrSnoozeTooLong", err)
	}
	if _, err := repository.pool.Exec(ctx, `DELETE FROM node_memberships WHERE account_id=$1 AND message_id='long-501'`, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if inbox, err := repository.InboxThreadMembers(ctx, liveAccount, logical, "long-1"); err != nil || len(inbox.Refs) != MaxSnoozeRefs {
		t.Fatalf("InboxThreadMembers of 500 messages = %d refs, %v", len(inbox.Refs), err)
	}
}

// Updates of a snooze that isn't there (or, for an early wake, isn't active) say so.
func TestLiveSnoozeUpdatesOfAMissingSnoozeAreNotFound(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	err := repository.Transact(ctx, func(tx pgx.Tx) error {
		if err := repository.SetSnoozeFolder(ctx, tx, liveAccount, "missing", "Plainpost/Snoozed"); !errors.Is(err, mail.ErrNotFound) {
			t.Fatalf("SetSnoozeFolder = %v", err)
		}
		if err := repository.SetSnoozeWake(ctx, tx, liveAccount, "missing", time.Now(), SnoozeModeStandard); !errors.Is(err, mail.ErrNotFound) {
			t.Fatalf("SetSnoozeWake = %v", err)
		}
		if err := repository.MarkEarlyWake(ctx, tx, liveAccount, "missing"); !errors.Is(err, mail.ErrNotFound) {
			t.Fatalf("MarkEarlyWake = %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A snooze_returned push stays silent when a block rule covers the message it names, or the
// conversation's newest Inbox message; a message it can't read keeps it silent too.
func TestLiveSnoozeReturnSilencedFollowsTheBlockRules(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	seedThread(t, repository, logical, "INBOX", provider.SpecialUseInbox, []seedMessage{
		{ID: "m1", Thread: "T", RFC: "<m1@x>", Subject: "Plans", Sender: "ada@example.test", Received: time.Unix(100, 0)},
		{ID: "m2", Thread: "T", RFC: "<m2@x>", Subject: "Re: Plans", Sender: "ada@example.test", Received: time.Unix(200, 0)},
		{ID: "b1", Thread: "B", RFC: "<b1@x>", Subject: "Offer", Sender: "sender@example.test", Received: time.Unix(150, 0)},
	})
	silenced := func(thread, message string) bool {
		t.Helper()
		got, err := repository.SnoozeReturnSilenced(ctx, liveAccount, logical, thread, message)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if silenced("T", "m2") || silenced("B", "b1") {
		t.Fatal("silenced with no rules")
	}
	if _, err := repository.pool.Exec(ctx, `INSERT INTO node_user_records(account_id,kind,record_id,revision,payload,deleted,updated_by_device) VALUES($1,'mail_rule.v1','block',1,$2,false,'00000000-0000-0000-0000-0000000000aa')`,
		liveAccount.String(), []byte(liveBlockRule)); err != nil {
		t.Fatal(err)
	}
	if silenced("T", "m2") {
		t.Fatal("a conversation with no blocked sender was silenced")
	}
	if !silenced("B", "b1") || !silenced("", "b1") {
		t.Fatal("the blocked sender's own message was pushed")
	}
	// A blocked sender's message (silenced, not junked) arrived on the conversation while it
	// was snoozed: it is the newest in the Inbox now.
	seedThread(t, repository, logical, "INBOX", provider.SpecialUseInbox, []seedMessage{
		{ID: "m3", Thread: "T", RFC: "<m3@x>", Subject: "Re: Plans", Sender: "sender@example.test", Received: time.Unix(300, 0)},
	})
	if !silenced("T", "m2") {
		t.Fatal("a conversation whose newest Inbox message is from a blocked sender was pushed")
	}
	// The rule reads the From address, not the display sender.
	if _, err := repository.pool.Exec(ctx, `UPDATE node_messages SET sender='Ada', from_addresses='[{"display_name":"Ada","mailbox":"sender@example.test"}]'::jsonb WHERE account_id=$1 AND id='m1'`, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if !silenced("", "m1") {
		t.Fatal("a blocked From address was pushed")
	}
	if !silenced("", "gone") || !silenced("", "") {
		t.Fatal("a message that can't be read was pushed")
	}
}

// The mode and the reason a reply woke it survive the column round trip; a block rule's silence
// is an early wake with no reply behind it.
func TestLiveSnoozeStoresMode(t *testing.T) {
	repository, snoozeLogical := liveRepository(t)
	ctx := context.Background()
	insert := func(jobID, thread, mode string) {
		t.Helper()
		err := repository.Transact(ctx, func(tx pgx.Tx) error {
			return repository.InsertSnooze(ctx, tx, Snooze{AccountID: liveAccount, JobID: jobID, LogicalMailbox: snoozeLogical, ThreadID: thread,
				WakeAt: time.Unix(10_000, 0), Refs: []SnoozeRef{{MessageID: jobID, RFCMessageID: "<" + jobID + "@x>"}}, State: SnoozeActive, Mode: mode})
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	seedThread(t, repository, snoozeLogical, "INBOX", provider.SpecialUseInbox, []seedMessage{
		{ID: "m1", Thread: "T1", RFC: "<m1@x>", Subject: "One", Sender: "Ada", Received: time.Unix(100, 0)},
		{ID: "m2", Thread: "T2", RFC: "<m2@x>", Subject: "Two", Sender: "Ada", Received: time.Unix(100, 0)},
		{ID: "m3", Thread: "T3", RFC: "<m3@x>", Subject: "Three", Sender: "Ada", Received: time.Unix(100, 0)},
	})
	insert("mode-regardless", "T1", SnoozeModeRegardless)
	insert("mode-default", "T2", "")
	insert("mode-noreply", "T3", SnoozeModeIfNoReply)
	if got, err := repository.SnoozeByJob(ctx, liveAccount, "mode-regardless"); err != nil || got.Mode != SnoozeModeRegardless || got.WakeReason != "" {
		t.Fatalf("regardless = %+v, %v", got, err)
	}
	if got, err := repository.SnoozeByJob(ctx, liveAccount, "mode-default"); err != nil || got.Mode != SnoozeModeStandard {
		t.Fatalf("default = %+v, %v", got, err)
	}
	err := repository.Transact(ctx, func(tx pgx.Tx) error {
		if err := repository.MarkReplyWake(ctx, tx, liveAccount, "mode-noreply"); err != nil {
			return err
		}
		if err := repository.MarkEarlyWake(ctx, tx, liveAccount, "mode-default"); err != nil {
			return err
		}
		return repository.SetSnoozeWake(ctx, tx, liveAccount, "mode-regardless", time.Unix(20_000, 0), SnoozeModeIfNoReply)
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := repository.SnoozeByJob(ctx, liveAccount, "mode-noreply"); err != nil || !got.EarlyWake || got.WakeReason != SnoozeWakeReply {
		t.Fatalf("reply wake = %+v, %v", got, err)
	}
	if got, err := repository.SnoozeByJob(ctx, liveAccount, "mode-default"); err != nil || !got.EarlyWake || got.WakeReason != "" {
		t.Fatalf("silenced = %+v, %v", got, err)
	}
	if got, err := repository.SnoozeByJob(ctx, liveAccount, "mode-regardless"); err != nil || got.Mode != SnoozeModeIfNoReply || !got.WakeAt.Equal(time.Unix(20_000, 0)) {
		t.Fatalf("changed = %+v, %v", got, err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_snoozes SET mode='later' WHERE job_id='mode-default'"); err == nil {
		t.Fatal("the column takes an unknown mode")
	}
}
