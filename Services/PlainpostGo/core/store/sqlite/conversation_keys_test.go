//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/policy/convkey"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// messages.conversation_key (schema 23): every writer of a message row keys it from the message's own headers
// (convkey.Key), a writer's key computed from the original headers wins, and ConversationOpen answers the
// conversation's anchor and key set.

func storedKey(t *testing.T, db *DB, id string) string {
	t.Helper()
	var key sql.NullString
	if err := db.db.QueryRow(`SELECT conversation_key FROM messages WHERE id = ?`, id).Scan(&key); err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	return key.String
}

func portableKey(t *testing.T, root string) string {
	t.Helper()
	key, err := convkey.Key(convkey.Message{MessageID: root})
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestTheSyncKeysEachMessageByItsRoot(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	root := threadMessage(1, "<root@x>", "", nil, "ann@example.com")
	reply := threadMessage(2, "<reply@x>", "<root@x>", []string{"<root@x>"}, "bob@example.com")
	// A reply naming only its direct parent keys on the parent's root, not the thread's (a broken chain).
	broken := threadMessage(3, "<broken@x>", "<reply@x>", nil, "cy@example.com")
	commitThreadPage(t, db, root, reply, broken)
	for id, want := range map[string]string{root.ID: portableKey(t, "<root@x>"), reply.ID: portableKey(t, "<root@x>"),
		broken.ID: portableKey(t, "<reply@x>")} {
		if got := storedKey(t, db, id); got != want {
			t.Errorf("%s keyed %q, want %q", id, got, want)
		}
	}

	// The engine's key, computed from the provider's headers before the store's substitutions, wins; a re-sync of the
	// same message keeps it.
	given, err := convkey.Key(convkey.Message{Subject: "Hi", AccountID: threadAccount, ProviderStableID: "imap:INBOX:1:4"})
	if err != nil {
		t.Fatal(err)
	}
	headerless := threadMessage(4, "", "", nil, "unknown@example.invalid")
	headerless.ConversationKey = given
	commitThreadPage(t, db, headerless)
	commitThreadPage(t, db, headerless)
	if got := storedKey(t, db, headerless.ID); got != given {
		t.Errorf("headerless keyed %q, want the engine's %q", got, given)
	}

	// Without one the store keys the stored headers: no root, a Date and a From make the synthetic key.
	sent := 1_700_000_000.75
	synthetic := threadMessage(5, "", "", nil, "dee@example.com")
	synthetic.SentAt = &sent
	commitThreadPage(t, db, synthetic)
	want, err := convkey.Key(convkey.Message{Date: time.Unix(1_700_000_000, 0), From: "dee@example.com", Subject: "Re: Plans"})
	if err != nil {
		t.Fatal(err)
	}
	if got := storedKey(t, db, synthetic.ID); got != want {
		t.Errorf("synthetic keyed %q, want %q", got, want)
	}
}

func TestTheLocalSentCopyIsKeyedByItsRoot(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	parent := "<root@x>"
	draft := DraftRecord{ID: "d1", AccountID: threadAccount, From: "me@example.com", To: []string{"ann@example.com"},
		Subject: "Re: Plans", BodyPlain: "reply", InReplyTo: &parent, References: []string{"<root@x>"}}
	if _, err := db.RecordSent(context.Background(), SentRecord{Draft: draft, Copy: sentCopyOf(draft), MessageID: "msg_sent_d1", SentMailbox: "Sent"},
		time.Unix(1_800_000_000, 0)); err != nil {
		t.Fatal(err)
	}
	if got, want := storedKey(t, db, "msg_sent_d1"), portableKey(t, "<root@x>"); got != want {
		t.Errorf("sent copy keyed %q, want %q", got, want)
	}
}

func TestTheNodeMirrorKeysItsMessages(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	reply := mmMessage("m1")
	reply["rfcMessageID"], reply["inReplyTo"], reply["references"] = "<m1@x>", "<root@x>", []string{"<root@x>"}
	mmApply(t, db, mmCommit{message: reply, nodeMessage: "n1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}}.op())
	if got, want := storedKey(t, db, "m1"), portableKey(t, "<root@x>"); got != want {
		t.Errorf("mirrored reply keyed %q, want %q", got, want)
	}
	// The key the mirror names (computed from the Node's headers, or the Node's own) wins.
	named := portableKey(t, "<other@x>")
	message := mmMessage("m2")
	message["conversationKey"] = named
	mmApply(t, db, mmCommit{message: message, nodeMessage: "n2", memberships: []map[string]any{mmMembership("INBOX", 7, 2)}}.op())
	if got := storedKey(t, db, "m2"); got != named {
		t.Errorf("m2 keyed %q, want the named %q", got, named)
	}
}

func TestConversationOpenAnswersTheAnchorAndKeySet(t *testing.T) {
	db := openStore(t, t.TempDir(), store.Writer)
	ctx := context.Background()
	at := func(m store.IncomingMessage, seconds float64) store.IncomingMessage {
		m.SentAt = &seconds
		return m
	}
	// root ← reply ← broken (In-Reply-To only): one thread, two keys; the anchor is the root's.
	root := at(threadMessage(1, "<root@x>", "", nil, "ann@example.com"), 100)
	reply := at(threadMessage(2, "<reply@x>", "<root@x>", []string{"<root@x>"}, "bob@example.com"), 200)
	broken := at(threadMessage(3, "<broken@x>", "<reply@x>", nil, "cy@example.com"), 300)
	commitThreadPage(t, db, broken, reply, root)

	open, err := db.ConversationOpen(ctx, broken.ID, store.AccountFilter{All: true}, 65536, NoOpenBudget)
	if err != nil {
		t.Fatal(err)
	}
	rootKey, replyKey := portableKey(t, "<root@x>"), portableKey(t, "<reply@x>")
	if open.Anchor != rootKey {
		t.Errorf("anchor %q, want the root's %q", open.Anchor, rootKey)
	}
	want := []string{rootKey, replyKey}
	if !slices.Equal(open.KeySet, want) {
		t.Errorf("key set %v, want %v", open.KeySet, want)
	}
	keys := map[string]string{}
	for _, m := range open.Messages {
		if m.Summary.ConversationKey != nil {
			keys[m.Summary.ID] = *m.Summary.ConversationKey
		}
	}
	if keys[root.ID] != rootKey || keys[reply.ID] != rootKey || keys[broken.ID] != replyKey {
		t.Errorf("summaries' keys %v", keys)
	}

	// A late root that the chain names only by reference: the reply came first and keys on <late@x>; the anchor is the
	// top of the stored chain, the reply itself, whose key is the late root's.
	late := at(threadMessage(4, "<late-reply@x>", "<late@x>", []string{"<late@x>"}, "dee@example.com"), 400)
	commitThreadPage(t, db, late)
	open, err = db.ConversationOpen(ctx, late.ID, store.AccountFilter{All: true}, 65536, NoOpenBudget)
	if err != nil {
		t.Fatal(err)
	}
	if lateKey := portableKey(t, "<late@x>"); open.Anchor != lateKey || !slices.Equal(open.KeySet, []string{lateKey}) {
		t.Errorf("late reply: anchor %q, key set %v, want %q", open.Anchor, open.KeySet, lateKey)
	}

	// A conversation no covered account owns has neither.
	open, err = db.ConversationOpen(ctx, late.ID, store.AccountFilter{IDs: []string{"acc-other"}}, 65536, NoOpenBudget)
	if err != nil {
		t.Fatal(err)
	}
	if open.Anchor != "" || open.KeySet != nil {
		t.Errorf("out of scope: anchor %q, key set %v", open.Anchor, open.KeySet)
	}
}

// A schema 22 file carries into 23 with the new columns at their defaults: a draft at revision 0 with no editor, a
// server copy at revision 0, the user-record outbox without a base revision, both user-record tables in the member
// scope. The v23 seed's own values (a revision, an editor, a scope) are carried by TestCarryOverFromEveryFrozenSchema
// at the next bump.
func TestSchema22CarriesIntoTheConversationStateColumns(t *testing.T) {
	requireSQLite(t)
	ddl, err := os.ReadFile(frozenSchemaPath(22))
	if err != nil {
		t.Fatal(err)
	}
	seed, err := os.ReadFile(frozenSeedPath(22))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	raw := rawOpen(t, filepath.Join(dir, store.FileName))
	mustExec(t, raw, `PRAGMA journal_mode = WAL`)
	mustExec(t, raw, string(ddl))
	mustExec(t, raw, `PRAGMA user_version = 22`)
	mustExec(t, raw, string(seed))
	_ = raw.Close()

	db := openStore(t, dir, store.Writer)
	if kept, err := db.CarryOverFailed(); kept != "" {
		t.Fatalf("carry-over given up: %s: %v", kept, err)
	}
	for query, want := range map[string]int{
		`SELECT count(*) FROM drafts WHERE revision = 0 AND base_revision = 0 AND editor_principal IS NULL AND editor_device IS NULL`: count(t, db.db, `SELECT count(*) FROM drafts`),
		`SELECT count(*) FROM core_server_drafts WHERE revision = 0`:                                                                  count(t, db.db, `SELECT count(*) FROM core_server_drafts`),
		`SELECT count(*) FROM core_user_record_outbox WHERE base_revision IS NULL AND scope = 'member'`:                               count(t, db.db, `SELECT count(*) FROM core_user_record_outbox`),
		`SELECT count(*) FROM core_user_record_remote WHERE scope = 'member'`:                                                         count(t, db.db, `SELECT count(*) FROM core_user_record_remote`),
	} {
		if want == 0 {
			t.Fatalf("the v22 seed has no row for %s", query)
		}
		if got := count(t, db.db, query); got != want {
			t.Errorf("%s: %d of %d rows", query, got, want)
		}
	}
	for _, table := range []string{"core_conversation_state", "core_conversation_objects", "core_conversation_object_sync",
		"core_conversation_object_outbox"} {
		if n := count(t, db.db, `SELECT count(*) FROM "`+table+`"`); n != 0 {
			t.Errorf("%s holds %d rows after a carry from 22", table, n)
		}
	}
}
