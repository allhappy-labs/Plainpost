package sqlite

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"
)

// ApplyMirrorPage (phase 6, decision 20): one transaction per mirror page with per-message isolation, and the
// page's fresh Inbox arrivals logged as one mirroredNewMail change.

func mmPage(t *testing.T, db *DB, ops ...map[string]any) []OpOutcome {
	t.Helper()
	raw := make([]json.RawMessage, len(ops))
	for index, op := range ops {
		encoded, err := json.Marshal(op)
		if err != nil {
			t.Fatal(err)
		}
		raw[index] = encoded
	}
	outcomes, err := db.ApplyMirrorPage(context.Background(), raw, MirrorPageOptions{Now: func() time.Time { return mmNow }})
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	return outcomes
}

func TestMirrorPageLeavesOutOnlyTheMessageItsStoreRefuses(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	mmCommitOne(t, db, "n-held", "msg-held", 1)
	before := lastSeq(t, db)
	outcomes := mmPage(t, db,
		mmCommit{message: mmMessage("msg-b"), nodeMessage: "n-b", memberships: []map[string]any{mmMembership("INBOX", 7, 2)}}.op(),
		// Its key is held by msg-held: refused messageIdentityMismatch, alone.
		mmCommit{message: mmMessage("msg-c"), nodeMessage: "n-c", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}}.op(),
		mmCommit{message: mmMessage("msg-d"), nodeMessage: "n-d", memberships: []map[string]any{mmMembership("INBOX", 7, 3)}}.op(),
		map[string]any{"kind": "MarkNodeMirrorLinksListed", "accountID": mmAccount, "nodeMessageIDs": []string{"n-b", "n-c", "n-d"}},
	)
	if outcomes[0].Err != nil || outcomes[2].Err != nil || outcomes[3].Err != nil {
		t.Fatalf("outcomes %+v", outcomes)
	}
	if reason, ok := AsRefusal(outcomes[1].Err); !ok || reason != RefusalMessageIdentityMismatch || outcomes[1].Result != nil {
		t.Fatalf("refused commit: %+v", outcomes[1])
	}
	for _, id := range []string{"msg-b", "msg-d"} {
		if mmScalar[int](t, db, `SELECT COUNT(*) FROM messages WHERE id = ?`, id) != 1 {
			t.Fatalf("%s not committed", id)
		}
	}
	if mmScalar[int](t, db, `SELECT COUNT(*) FROM messages WHERE id = 'msg-c'`) != 0 || mmLinked(t, db, "n-c") != nil {
		t.Fatal("the refused message was written")
	}
	if got := mmMemberships(t, db, "msg-held"); len(got) != 1 {
		t.Fatalf("the held key's message changed: %v", got)
	}
	// One transaction: the page's changes are logged together, after the refusal's rollback.
	changes, err := db.ChangesSince(context.Background(), before, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range changes {
		if slices.Contains(change.IDs, "msg-c") {
			t.Fatalf("change %s names the refused message", change.Kind)
		}
	}
}

func TestMirrorPageStopsWholeOnAScopeChange(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "fallback")
	raw, _ := json.Marshal(mmCommit{message: mmMessage("msg-b"), nodeMessage: "n-b", memberships: []map[string]any{mmMembership("INBOX", 7, 2)}}.op())
	_, err := db.ApplyMirrorPage(context.Background(), []json.RawMessage{raw}, MirrorPageOptions{Now: func() time.Time { return mmNow }})
	if reason, ok := AsRefusal(err); !ok || reason != RefusalMirrorScopeChanged {
		t.Fatalf("err %v, want mirrorScopeChanged for the whole page", err)
	}
}

func TestMirrorPageLogsFreshInboxArrivalsAsMirroredNewMail(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	now := TimeSeconds(mmNow)
	candidate := func(arrival float64) map[string]any {
		return map[string]any{"kind": "candidate", "providerArrivalAt": arrival}
	}
	mmPage(t, db,
		mmCommit{message: mmMessage("msg-fresh"), nodeMessage: "n-1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}, notification: candidate(now - 60)}.op(),
		mmCommit{message: mmMessage("msg-old"), nodeMessage: "n-2", memberships: []map[string]any{mmMembership("INBOX", 7, 2)}, notification: candidate(now - 3600)}.op(),
		mmCommit{message: mmMessage("msg-archive"), nodeMessage: "n-3", memberships: []map[string]any{mmMembership("Archive", 7, 3)}, notification: candidate(now - 60)}.op(),
		mmCommit{message: mmMessage("msg-bootstrap"), nodeMessage: "n-4", memberships: []map[string]any{mmMembership("INBOX", 7, 4)},
			notification: map[string]any{"kind": "establishWatermark"}}.op(),
		mmCommit{message: mmMessage("msg-future"), nodeMessage: "n-5", memberships: []map[string]any{mmMembership("INBOX", 7, 5)}, notification: candidate(now + 60)}.op(),
	)
	if got := mmChangedIDs(t, db, ChangeMirroredNewMail); !slices.Equal(got, []string{"msg-fresh"}) {
		t.Fatalf("mirroredNewMail %v, want [msg-fresh]", got)
	}
	// A message already stored is never new mail again.
	mmPage(t, db, mmCommit{message: mmMessage("msg-fresh"), nodeMessage: "n-1", memberships: []map[string]any{mmMembership("INBOX", 7, 1)},
		notification: candidate(now - 30)}.op())
	changes, err := db.ChangesSince(context.Background(), 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, change := range changes {
		if change.Kind == ChangeMirroredNewMail {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("%d mirroredNewMail changes, want 1", count)
	}
}

func TestMirrorPageSharesOneRethreadStepAcrossItsCommits(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	// A chain linked only by In-Reply-To, newest first, as one page: every message is new in the page, so nothing
	// is a move, and every message ends in the root's thread.
	const n = 120
	var ops []map[string]any
	for i := n - 1; i >= 0; i-- {
		message := mmMessage("chain-" + itoa(int64(i)))
		message["rfcMessageID"] = "<c" + itoa(int64(i)) + "@x>"
		if i > 0 {
			message["inReplyTo"] = "<c" + itoa(int64(i-1)) + "@x>"
		}
		ops = append(ops, mmCommit{message: message, nodeMessage: "n-" + itoa(int64(i)), memberships: []map[string]any{mmMembership("INBOX", 7, int64(i+1))}}.op())
	}
	for _, outcome := range mmPage(t, db, ops...) {
		if outcome.Err != nil {
			t.Fatal(outcome.Err)
		}
	}
	if threads := mmScalar[int](t, db, `SELECT COUNT(DISTINCT thread_id) FROM messages WHERE account_id = ?`, mmAccount); threads != 1 {
		t.Fatalf("%d threads, want 1", threads)
	}
	if moves := len(mmChangedIDs(t, db, "rethreaded")); moves != 0 {
		t.Fatalf("%d rethreaded messages in one page of new messages", moves)
	}
}

func TestMirrorOpCarriesItsKindAndRefusesNonObjects(t *testing.T) {
	raw, err := MirrorOp("ResetNodeMirror", ResetNodeMirrorOp{NodeID: "n"})
	if err != nil || string(raw) != `{"kind":"ResetNodeMirror","nodeID":"n"}` {
		t.Fatalf("%s %v", raw, err)
	}
	raw, err = MirrorOp("RemoveLegacyNodeHandleMailboxes", RemoveLegacyNodeHandleMailboxesOp{})
	if err != nil || string(raw) != `{"kind":"RemoveLegacyNodeHandleMailboxes"}` {
		t.Fatalf("%s %v", raw, err)
	}
	if _, err := MirrorOp("X", []int{1}); err == nil {
		t.Fatal("an array op was encoded")
	}
}

func TestNormalizedRFCMessageIDIsSwifts(t *testing.T) {
	for _, c := range []struct {
		in, want string
		ok       bool
	}{
		{" <Local.Part@Example.COM> ", "Local.Part@example.com", true},
		{"no-at-sign", "no-at-sign", true},
		{"<a@b@C.D>", "a@b@c.d", true},
		{"<>", "", false},
		{" \n", "", false},
	} {
		got, ok := NormalizedRFCMessageID(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("%q: %q %v, want %q %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestVerifyStableMessageKeyRefusesAnotherRFCMessageID(t *testing.T) {
	db := mmOpen(t)
	mmNodeBacked(t, db, mmAccount, mmNode, mmLogical, "node")
	message := mmMessage("msg-a")
	message["rfcMessageID"] = "<a@Example.test>"
	mmApply(t, db, mmCommit{message: message, nodeMessage: "n-a", memberships: []map[string]any{mmMembership("INBOX", 7, 1)}}.op())
	key := StableMessageKey{AccountID: mmAccount, MailboxPath: "INBOX", UIDValidity: 7, UID: 1}
	same, other := "<a@example.TEST>", "<b@example.test>"
	if id, err := db.VerifyStableMessageKey(context.Background(), key, &same); err != nil || id != "msg-a" {
		t.Fatalf("same RFC Message-ID: %q %v", id, err)
	}
	if id, err := db.VerifyStableMessageKey(context.Background(), key, nil); err != nil || id != "msg-a" {
		t.Fatalf("no RFC Message-ID: %q %v", id, err)
	}
	if _, err := db.VerifyStableMessageKey(context.Background(), key, &other); err == nil {
		t.Fatal("another RFC Message-ID was accepted")
	} else if reason, _ := AsRefusal(err); reason != RefusalMessageIdentityMismatch {
		t.Fatalf("err %v", err)
	}
	empty := StableMessageKey{AccountID: mmAccount, MailboxPath: "INBOX", UIDValidity: 7, UID: 2}
	if id, err := db.VerifyStableMessageKey(context.Background(), empty, &other); err != nil || id != "" {
		t.Fatalf("free key: %q %v", id, err)
	}
}
