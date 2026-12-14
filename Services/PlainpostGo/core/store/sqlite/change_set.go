package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"sort"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// ChangeSetSince (client-runtime design §3.2 item 2; slice B1): the change log's entries after seq, at most limit,
// reduced to what they changed by ID, so a view patches those rows instead of reloading. The core reduces, so no
// host reimplements it (AR-11). The rules are Swift's MailChangeSet.record (which the ChangesSince replay keeps):
//
//   - a mail kind (messageChangeKinds) names its messages, and every entry names the threads it recorded; one with
//     no ids (none logged, or overflow) unnames the mailbox scope;
//   - draftSaved and draftDeleted name drafts, labelDeleted labels (no ids: the mailbox scope is unnamed);
//   - accounts and sourceChanged name accounts (no ids or no flip: the accounts scope is unnamed);
//   - intentChanged and operations name operation IDs (no ids: the operations scope is unnamed);
//   - userRecordsChanged and approvalChanged (the approval queue, agent-actions #71) name nothing: a reader follows
//     them by kind; any other kind unnames everything (ScopeAll), as Swift's replay does.
//
// Messages and conversations are then read as the store holds them now, in the same snapshot as the entries: a
// message is removed when it is gone or soft-deleted, a conversation when it holds no live message. A set naming
// more than store.ChangeSetIDsBound of either names neither and unnames the mailbox scope.
func (d *DB) ChangeSetSince(ctx context.Context, seq int64, limit int) (store.ChangeSet, error) {
	limit = boundedLimit(limit)
	set := store.ChangeSet{ThroughSeq: seq}
	err := d.readTx(ctx, func(q outboxQuerier) error {
		entries, err := collect(ctx, q, `SELECT `+changeColumns+` FROM core_changes WHERE seq > ? ORDER BY seq LIMIT ?`,
			[]any{seq, limit + 1}, scanChange)
		if err != nil {
			return err
		}
		if len(entries) > limit {
			set.More = true
			entries = entries[:limit]
		}
		var first sql.NullInt64
		var last int64
		if err := q.QueryRowContext(ctx, `SELECT (SELECT MIN(seq) FROM core_changes),
            COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'core_changes'), 0)`).Scan(&first, &last); err != nil {
			return err
		}
		// Past the log's end (another file's seq), or entries after seq trimmed away.
		set.Reset = seq > last || (seq < last && (!first.Valid || first.Int64 > seq+1))
		if set.Reset && len(entries) == 0 {
			set.ThroughSeq = last
		}
		r := newChangeReduction()
		for _, entry := range entries {
			r.record(entry)
		}
		set.Entries = len(entries)
		if n := len(entries); n > 0 {
			set.ThroughSeq = entries[n-1].Seq
			set.OldestCreated, set.NewestCreated = entries[0].Created, entries[n-1].Created
		}
		if len(r.messages) > store.ChangeSetIDsBound || len(r.threads) > store.ChangeSetIDsBound {
			r.messages, r.threads = map[string]bool{}, map[string]bool{}
			r.unnamed[store.ScopeMailbox] = true
		}
		if set.Messages, err = changedMessages(ctx, q, sortedKeys(r.messages)); err != nil {
			return err
		}
		if set.Conversations, err = changedConversations(ctx, q, sortedKeys(r.threads)); err != nil {
			return err
		}
		set.Unnamed, set.Accounts = sortedKeys(r.unnamed), sortedKeys(r.accounts)
		set.Drafts, set.Labels, set.Intents = sortedKeys(r.drafts), sortedKeys(r.labels), sortedKeys(r.intents)
		set.Kinds = sortedKeys(r.kinds)
		return nil
	})
	if err != nil {
		return store.ChangeSet{}, fmt.Errorf("core store: change set: %w", err)
	}
	return set, nil
}

// changeReduction is the IDs a run of entries names, by list.
type changeReduction struct {
	unnamed, accounts, messages, threads, drafts, labels, intents, kinds map[string]bool
}

func newChangeReduction() *changeReduction {
	return &changeReduction{unnamed: map[string]bool{}, accounts: map[string]bool{}, messages: map[string]bool{},
		threads: map[string]bool{}, drafts: map[string]bool{}, labels: map[string]bool{}, intents: map[string]bool{},
		kinds: map[string]bool{}}
}

// record adds one entry (ChangeSetSince's rules).
func (r *changeReduction) record(c store.Change) {
	r.kinds[c.Kind] = true
	addIDs(r.threads, c.ThreadIDs)
	named := func(scope string, into map[string]bool) {
		if len(c.IDs) == 0 {
			r.unnamed[scope] = true
			return
		}
		addIDs(into, c.IDs)
	}
	switch {
	case c.Kind == ChangeUserRecordsChanged, c.Kind == ChangeApprovalChanged:
	case messageChangeKinds[c.Kind]:
		named(store.ScopeMailbox, r.messages)
		if c.Kind == store.ChangeRethreaded && c.Detail != nil {
			if c.Detail.From != nil && *c.Detail.From != "" {
				r.threads[*c.Detail.From] = true
			}
			if c.Detail.To != "" {
				r.threads[c.Detail.To] = true
			}
		}
	case draftChangeKinds[c.Kind]:
		named(store.ScopeMailbox, r.drafts)
	case c.Kind == ChangeLabelDeleted:
		named(store.ScopeMailbox, r.labels)
	case c.Kind == ChangeSourceChanged:
		if c.Source == nil || c.Source.Account == "" {
			r.unnamed[store.ScopeAccounts] = true
		} else {
			r.accounts[c.Source.Account] = true
		}
	case c.Kind == ChangeAccounts:
		named(store.ScopeAccounts, r.accounts)
	case operationChangeKinds[c.Kind]:
		named(store.ScopeOperations, r.intents)
	default:
		r.unnamed[store.ScopeAll] = true
	}
}

func addIDs(set map[string]bool, ids []string) {
	for _, id := range ids {
		set[id] = true
	}
}

// changedMessages reads ids' rows: removed when gone, soft-deleted or hidden. One statement over the messages' primary key.
func changedMessages(ctx context.Context, q outboxQuerier, ids []string) ([]store.ChangedMessage, error) {
	if len(ids) == 0 {
		return []store.ChangedMessage{}, nil
	}
	// A purging account's message reads as removed (account_purge.go).
	list, err := collect(ctx, q, `SELECT j.value, m.account_id, m.thread_id,
            CASE WHEN `+visible("m")+` THEN m.is_deleted ELSE 1 END
        FROM json_each(?) j LEFT JOIN messages m ON m.id = j.value`, []any{jsonList(ids)},
		func(rows *sql.Rows) (store.ChangedMessage, error) {
			var c store.ChangedMessage
			var account, thread sql.NullString
			var deleted sql.NullBool
			err := rows.Scan(&c.MessageID, &account, &thread, &deleted)
			c.AccountID, c.ThreadID = account.String, thread.String
			c.Removed = !account.Valid || deleted.Bool
			return c, err
		})
	if err != nil {
		return nil, err
	}
	sort.Slice(list, func(i, j int) bool { return list[i].MessageID < list[j].MessageID })
	return list, nil
}

// changedConversations reads ids' threads: removed when no live message is left in one. The account is the
// thread row's, else a remaining message's. Each thread is one primary-key lookup and one walk of messages_thread_id.
func changedConversations(ctx context.Context, q outboxQuerier, ids []string) ([]store.ChangedConversation, error) {
	if len(ids) == 0 {
		return []store.ChangedConversation{}, nil
	}
	list, err := collect(ctx, q, `SELECT j.value,
            COALESCE(t.account_id, (SELECT m.account_id FROM messages m WHERE m.thread_id = j.value LIMIT 1)),
            EXISTS(SELECT 1 FROM messages m WHERE m.thread_id = j.value AND `+liveRow("m")+`)
        FROM json_each(?) j LEFT JOIN threads t ON t.id = j.value`, []any{jsonList(ids)},
		func(rows *sql.Rows) (store.ChangedConversation, error) {
			var c store.ChangedConversation
			var account sql.NullString
			var live bool
			err := rows.Scan(&c.ThreadID, &account, &live)
			c.AccountID, c.Removed = account.String, !live
			return c, err
		})
	if err != nil {
		return nil, err
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ThreadID < list[j].ThreadID })
	return list, nil
}

// SeedMessage is one message DebugSeedChanges upserts: its account, thread ("" none) and soft deletion.
type SeedMessage struct {
	ID, AccountID, ThreadID string
	Deleted                 bool
}

// SeedChange is one change DebugSeedChanges appends: Kind over IDs, committed at Created.
type SeedChange struct {
	Kind    string
	IDs     []string
	Detail  *store.ChangeDetail
	Created float64
}

// SeedChanges (core-api-v1 DebugSeedChanges, debugHooks only; the calls-changes.json vectors) upserts messages
// (their other columns fixed; a thread row for each new thread), then appends changes in order through the writers'
// own append, so each records what a real writer's entry would from the store as it is then. It returns the last
// seq written (0: none). One write transaction.
func (d *DB) SeedChanges(ctx context.Context, messages []SeedMessage, changes []SeedChange) (int64, error) {
	var last int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		for _, m := range messages {
			thread := sql.NullString{String: m.ThreadID, Valid: m.ThreadID != ""}
			if thread.Valid {
				if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO threads (id, account_id, subject_normalized, participant_emails)
                    VALUES (?, ?, 'seeded', '')`, m.ThreadID, m.AccountID); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO messages (id, thread_id, account_id, from_email, subject, preview,
                    smart_category, is_deleted, sent_at) VALUES (?, ?, ?, 'seed@example.invalid', 'Seeded', '', 'personal', ?, 0)
                ON CONFLICT(id) DO UPDATE SET thread_id = excluded.thread_id, account_id = excluded.account_id,
                    is_deleted = excluded.is_deleted`, m.ID, thread, m.AccountID, m.Deleted); err != nil {
				return err
			}
		}
		for _, c := range changes {
			seq, err := appendChange(ctx, tx, c.Kind, c.IDs, c.Detail, c.Created)
			if err != nil {
				return err
			}
			last = seq
		}
		return nil
	})
	return last, err
}
