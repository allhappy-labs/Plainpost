//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// P6-e (phase 6 plan, decision 7): the writes the host decides under a source carry its generation, and the core
// checks it in the write's own transaction; every source write logs a sourceChanged change.

// fenceStore is a writer store with cqAccount Direct at generation 1, one Inbox message, a label and a draft.
func fenceStore(t *testing.T) *DB {
	t.Helper()
	db := journalStore(t)
	inbox := map[string]any{"id": "mbx_" + cqAccount + "_inbox", "name": "INBOX", "path": "INBOX", "specialUse": `\Inbox`}
	if err := applyJournal(t, db, "CacheAccountSetup", map[string]any{"accountID": cqAccount, "inbox": inbox, "directSource": true}, nil); err != nil {
		t.Fatal(err)
	}
	cqMessageIn(t, db, cqMessage, "INBOX", 1, 5, "")
	if _, err := db.ApplyLabelOps(context.Background(), []LabelOp{{Upsert: &LabelRow{ID: "travel", Title: "Travel", NormalizedTitle: "travel"}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.SaveDraft(context.Background(), fenceDraft("kept", "Kept"), nil); err != nil {
		t.Fatal(err)
	}
	return db
}

func fenceDraft(id, subject string) DraftRecord {
	return DraftRecord{ID: id, AccountID: cqAccount, From: "me@example.com", To: []string{"you@example.com"}, Subject: subject,
		BodyPlain: "Body", CreatedBy: "local-user"}
}

// flipToNode moves cqAccount from Direct (generation 1) to its Node (generation 2), as a supervisor or switcher
// does between the host's MailSources read and its write.
func flipToNode(t *testing.T, db *DB) {
	t.Helper()
	if err := applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource(cqAccount, 2, "node"), 1), nil); err != nil {
		t.Fatal(err)
	}
}

func fenceCount(t *testing.T, db *DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func wantSourceChanged(t *testing.T, err error, label string) {
	t.Helper()
	if !errors.Is(err, ErrSourceChanged) {
		t.Fatalf("%s: err = %v, want ErrSourceChanged", label, err)
	}
}

// Each fenced write lands at the generation it was decided under, is refused (writing nothing) once a flip moved
// it, and is refused for an account with no source row. The draft saved before the flip is never touched.
func TestFencedWritesAreCheckedInTheirTransaction(t *testing.T) {
	ctx := context.Background()
	writes := map[string]func(db *DB, fence *SourceFence) error{
		"RecordRuleActions": func(db *DB, fence *SourceFence) error {
			_, _, _, err := db.RecordRuleActions(ctx, RuleActionsRequest{MessageID: cqMessage, AccountID: cqAccount,
				Actions: []string{ruleActionMarkAsRead}, JunkAvailable: true, Fence: fence})
			return err
		},
		"SaveDraft": func(db *DB, fence *SourceFence) error {
			_, _, err := db.SaveDraftFenced(ctx, fenceDraft("new", "New"), nil, fence)
			return err
		},
		"SetMessageLabel": func(db *DB, fence *SourceFence) error {
			_, err := db.SetUserLabelFenced(ctx, cqMessage, "travel", true, fence)
			return err
		},
		"MailLabelWrite": func(db *DB, fence *SourceFence) error {
			_, err := db.ApplyLabelOpsFenced(ctx, []LabelOp{{ReplaceRule: &RuleLabelReplace{RuleID: "rule", MessageID: cqMessage,
				LabelIDs: []string{"travel"}}}}, fence)
			return err
		},
	}
	written := map[string]string{
		"RecordRuleActions": `SELECT COUNT(*) FROM mail_rule_message_actions`,
		"SaveDraft":         `SELECT COUNT(*) FROM drafts WHERE id = 'new'`,
		"SetMessageLabel":   `SELECT COUNT(*) FROM message_label_assignments WHERE source_kind = 'user'`,
		"MailLabelWrite":    `SELECT COUNT(*) FROM message_label_assignments WHERE source_kind = 'rule'`,
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			// Decided at generation 1, flipped before the write: refused, nothing written.
			db := fenceStore(t)
			flipToNode(t, db)
			wantSourceChanged(t, write(db, &SourceFence{AccountID: cqAccount, Generation: 1}), "after the flip")
			if n := fenceCount(t, db, written[name]); n != 0 {
				t.Fatalf("a refused write wrote %d rows", n)
			}
			// No row at all (the account is gone, or never had one): refused.
			wantSourceChanged(t, write(db, &SourceFence{AccountID: "unknown", Generation: 0}), "no source row")
			// At the current generation it lands.
			if err := write(db, &SourceFence{AccountID: cqAccount, Generation: 2}); err != nil {
				t.Fatalf("at the current generation: %v", err)
			}
			if n := fenceCount(t, db, written[name]); n == 0 {
				t.Fatal("the write at the current generation wrote nothing")
			}
			// Without a fence, as before P6-e.
			if err := write(fenceStore(t), nil); err != nil {
				t.Fatalf("unfenced: %v", err)
			}
			if n := fenceCount(t, db, `SELECT COUNT(*) FROM drafts WHERE id = 'kept'`); n != 1 {
				t.Fatal("a fence deleted a draft")
			}
		})
	}
}

// Every source write logs one sourceChanged entry after its accounts change, with its flip; a refused one logs
// nothing; reading the log back gives each entry's flip.
func TestEverySourceWriteLogsItsFlip(t *testing.T) {
	db := journalStore(t)
	sourceChanges := func() []store.SourceChange {
		var out []store.SourceChange
		for _, c := range changeKinds(t, db) {
			if c.Kind == ChangeSourceChanged {
				if c.Source == nil || len(c.IDs) != 1 || c.IDs[0] != c.Source.Account || c.Detail != nil {
					t.Fatalf("source change %+v", c)
				}
				out = append(out, *c.Source)
			}
		}
		return out
	}
	str := func(s string) *string { return &s }
	inbox := map[string]any{"id": "mbx_direct_inbox", "name": "INBOX", "path": "INBOX", "specialUse": `\Inbox`}
	if err := applyJournal(t, db, "CacheAccountSetup", map[string]any{"accountID": "direct", "inbox": inbox, "directSource": true}, nil); err != nil {
		t.Fatal(err)
	}
	// A retry of the same setup writes no source and logs no flip.
	if err := applyJournal(t, db, "CacheAccountSetup", map[string]any{"accountID": "direct", "inbox": inbox, "directSource": true}, nil); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		kind string
		args map[string]any
	}{
		{"ReplaceMailSource", replaceArgs(nodeSource("direct", 2, "node"), 1)},
		{"ReplaceMailSource", replaceArgs(nodeSource("direct", 3, "fallback"), 2)},
		{"ReplaceMailSource", replaceArgs(nodeSource("direct", 4, "node"), 3)},
		{"ReleaseNodeBackedAccountToDirect", map[string]any{"source": nodeSource("direct", 4, "node"), "deletionPending": false}},
		{"CreateNodeBackedAccount", map[string]any{"accountID": "nodeonly", "source": func() map[string]any {
			s := nodeSource("nodeonly", 1, "node")
			s["logicalMailboxID"] = testLogical2
			return s
		}(), "accountExists": false}},
	}
	for _, step := range steps {
		if err := applyJournal(t, db, step.kind, step.args, nil); err != nil {
			t.Fatalf("%s: %v", step.kind, err)
		}
	}
	// Refused: a stale generation, and a pending deletion.
	wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", replaceArgs(nodeSource("direct", 6, "node"), 4), nil), RefusalGenerationConflict, "stale")
	deleting := replaceArgs(nodeSource("direct", 6, "node"), 5)
	deleting["deletionPending"] = true
	wantRefusal(t, applyJournal(t, db, "ReplaceMailSource", deleting, nil), RefusalGenerationConflict, "deletion pending")

	want := []store.SourceChange{
		{Account: "direct", To: "direct", Generation: 1},
		{Account: "direct", From: str("direct"), To: "node", Generation: 2, EndDirectWork: true},
		{Account: "direct", From: str("node"), To: "fallback", Generation: 3},
		{Account: "direct", From: str("fallback"), To: "node", Generation: 4, EndDirectWork: true},
		{Account: "direct", From: str("node"), To: "direct", Generation: 5},
		{Account: "nodeonly", To: "node", Generation: 1},
	}
	got := sourceChanges()
	if len(got) != len(want) {
		t.Fatalf("source changes = %+v", got)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Account != w.Account || g.To != w.To || g.Generation != w.Generation || g.EndDirectWork != w.EndDirectWork ||
			(g.From == nil) != (w.From == nil) || (g.From != nil && *g.From != *w.From) {
			t.Fatalf("change %d = %+v (from %v), want %+v (from %v)", i, g, g.From, w, w.From)
		}
	}
	// Each flip also logs the accounts change it always did, before its sourceChanged entry.
	changes := changeKinds(t, db)
	for i, c := range changes {
		if c.Kind == ChangeSourceChanged && (i == 0 || changes[i-1].Kind != ChangeAccounts) {
			t.Fatalf("sourceChanged %d not after its accounts change: %+v", i, changes)
		}
	}
}
