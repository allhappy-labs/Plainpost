//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func testApproval(id, owner string, created float64) ActionApprovalRecord {
	return ActionApprovalRecord{ApprovalID: id, Fingerprint: "fp-" + id, ActionID: "mail.archive",
		Action: `{"kind":"mail.archive","messageIDs":["` + id + `"]}`, Actor: `{"origin":"agent","surface":"mcp"}`, Owner: owner,
		Context: `{"attended":false,"tainted":true}`, Card: `{"targetCount":1}`, AccountIDs: []string{"acct"},
		CreatedAt: created, ExpiresAt: created + 100}
}

// The approval queue (schema 26): held once per key, bounded per owner and in all, answered once, expired past its
// lifetime, answered and expired rows pruned after the retention; each write logs approvalChanged.
func TestActionApprovalsHoldAnswerAndExpire(t *testing.T) {
	db := journalStore(t)
	ctx := context.Background()
	hold := func(r ActionApprovalRecord, now float64) (ActionApprovalRecord, int64, error) {
		return db.HoldActionApproval(ctx, ApprovalHold{Record: r, MaxPerOwner: 2, MaxWaiting: 3, Now: now})
	}
	first, seq, err := hold(testApproval("a1", "g1", 10), 10)
	if err != nil || first.State != ApprovalWaiting || seq == 0 {
		t.Fatalf("hold = %+v, %d, %v", first, seq, err)
	}
	if again, seq, err := hold(testApproval("a1", "g1", 11), 11); err != nil || seq != 0 || again.CreatedAt != 10 {
		t.Fatalf("a retry = %+v, %d, %v", again, seq, err)
	}
	other := testApproval("a1", "g1", 11)
	other.Fingerprint = "another"
	if _, _, err := hold(other, 11); !errors.Is(err, ErrApprovalKeyReused) {
		t.Fatalf("another action under the key = %v", err)
	}
	if _, _, err := hold(testApproval("a2", "g1", 12), 12); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hold(testApproval("a3", "g1", 13), 13); !errors.Is(err, ErrApprovalQueueFull) {
		t.Fatalf("a third for the owner = %v", err)
	}
	if _, _, err := hold(testApproval("a3", "", 13), 13); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hold(testApproval("a4", "g2", 14), 14); !errors.Is(err, ErrApprovalQueueFull) {
		t.Fatalf("a fourth in all = %v", err)
	}

	denied, seq, err := db.AnswerActionApproval(ctx, ApprovalAnswer{ApprovalID: "a2", State: ApprovalDenied,
		AnsweredBy: `{"origin":"human","surface":"ui"}`, Now: 20})
	if err != nil || denied.State != ApprovalDenied || denied.AnsweredAt == nil || *denied.AnsweredAt != 20 || seq == 0 {
		t.Fatalf("deny = %+v, %d, %v", denied, seq, err)
	}
	if again, _, err := db.AnswerActionApproval(ctx, ApprovalAnswer{ApprovalID: "a2", State: ApprovalApproved, Now: 21}); !errors.Is(err, ErrApprovalNotWaiting) ||
		again.State != ApprovalDenied {
		t.Fatalf("a second answer = %+v, %v", again, err)
	}
	if _, _, err := db.AnswerActionApproval(ctx, ApprovalAnswer{ApprovalID: "nope", State: ApprovalDenied, Now: 21}); !errors.Is(err, ErrApprovalNotFound) {
		t.Fatalf("unknown = %v", err)
	}
	approved, _, err := db.AnswerActionApproval(ctx, ApprovalAnswer{ApprovalID: "a3", State: ApprovalApproved,
		AnsweredBy: `{"origin":"human","surface":"ui"}`, Selection: []string{"m1"}, Now: 22})
	if err != nil || approved.State != ApprovalApproved || len(approved.Selection) != 1 {
		t.Fatalf("approve = %+v, %v", approved, err)
	}
	if _, err := db.RecordActionApprovalResult(ctx, "a3", `{"kind":"ActionResult"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordActionApprovalResult(ctx, "a1", `{}`); !errors.Is(err, ErrApprovalNotWaiting) {
		t.Fatalf("a result on a waiting one = %v", err)
	}

	// a1 expires at 110: listed expired at the clock before any write, then answered expired.
	listed, err := db.ActionApprovals(ctx, nil, []string{ApprovalExpired}, 10, 111)
	if err != nil || len(listed) != 1 || listed[0].ApprovalID != "a1" || listed[0].State != ApprovalWaiting {
		t.Fatalf("expired at the clock = %+v, %v", listed, err)
	}
	late, _, err := db.AnswerActionApproval(ctx, ApprovalAnswer{ApprovalID: "a1", State: ApprovalApproved, Now: 111})
	if !errors.Is(err, ErrApprovalNotWaiting) || late.State != ApprovalExpired {
		t.Fatalf("late = %+v, %v", late, err)
	}
	all, err := db.ActionApprovals(ctx, nil, nil, 10, 111)
	if err != nil || len(all) != 3 || all[0].ApprovalID != "a3" || all[0].Result == nil {
		t.Fatalf("all = %+v, %v", all, err)
	}
	one, err := db.ActionApprovals(ctx, []string{"a2"}, nil, 10, 111)
	if err != nil || len(one) != 1 || one[0].ApprovalID != "a2" {
		t.Fatalf("by ID = %+v, %v", one, err)
	}
	// Past the retention, the next hold drops the answered and expired ones.
	if _, _, err := hold(testApproval("a5", "g1", ApprovalRetention+200), ApprovalRetention+200); err != nil {
		t.Fatal(err)
	}
	if left, _ := db.ActionApprovals(ctx, nil, nil, 10, ApprovalRetention+200); len(left) != 1 || left[0].ApprovalID != "a5" {
		t.Fatalf("after the retention = %+v", left)
	}
	changes, err := db.ChangesSince(ctx, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	logged := 0
	for _, change := range changes {
		if change.Kind == ChangeApprovalChanged {
			logged++
		}
	}
	// a1, a2, a3 held; a2 denied; a3 approved and its result; a1 expired; a5 held.
	if logged != 8 {
		t.Fatalf("approvalChanged entries = %d", logged)
	}
}

// A card's folder path splits on the delimiter just before the mailbox's own name, never on a guessed one.
func TestSplitMailboxPath(t *testing.T) {
	for _, c := range []struct {
		path, name string
		want       []string
	}{
		{"Projects/v1.2 notes", "v1.2 notes", []string{"Projects", "v1.2 notes"}},
		{"INBOX.Receipts.2026", "2026", []string{"INBOX", "Receipts", "2026"}},
		{"[Gmail]/All Mail", "All Mail", []string{"[Gmail]", "All Mail"}},
		{"v1.2 notes", "v1.2 notes", []string{"v1.2 notes"}},
		{"Odd", "Other", []string{"Odd"}},
	} {
		if got := splitMailboxPath(c.path, c.name); !slices.Equal(got, c.want) {
			t.Errorf("splitMailboxPath(%q, %q) = %q, want %q", c.path, c.name, got, c.want)
		}
	}
}
