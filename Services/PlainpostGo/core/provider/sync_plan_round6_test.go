package provider

import (
	"reflect"
	"testing"
)

// TestPlanBaselineIsCommitSafeAcrossRetryAndRestart keeps all state needed to
// choose a first-sync page in the request cursor. The planner must not mutate
// a runtime snapshot before Task 5 has atomically committed the page and next
// cursor.
func TestPlanBaselineIsCommitSafeAcrossRetryAndRestart(t *testing.T) {
	current := []uint32{2, 4, 5}
	first := planBaseline(cursorCheckpoint{}, current, 2)
	wantFirst := synchronizationPlan{
		Changes:   []plannedSyncChange{{UID: 2, Kind: ChangeUpsert}, {UID: 4, Kind: ChangeUpsert}},
		Next:      cursorCheckpoint{LastUID: 4, ScanUID: 4},
		HasMore:   true,
		Remaining: 1,
	}
	if !reflect.DeepEqual(first, wantFirst) {
		t.Fatalf("first plan = %#v, want %#v", first, wantFirst)
	}
	if retry := planBaseline(cursorCheckpoint{}, current, 2); !reflect.DeepEqual(retry, first) {
		t.Fatalf("uncommitted retry plan = %#v, want %#v", retry, first)
	}
	second := planBaseline(first.Next, current, 2)
	wantSecond := synchronizationPlan{Changes: []plannedSyncChange{{UID: 5, Kind: ChangeUpsert}}, Next: cursorCheckpoint{LastUID: 5}}
	if !reflect.DeepEqual(second, wantSecond) {
		t.Fatalf("committed next plan = %#v, want %#v", second, wantSecond)
	}
}

// New mail is read newest first, and what a sweep has read stays one run of
// UIDs, so a cursor never has to remember a gap.
func TestPlanNewMailReadsNewestFirst(t *testing.T) {
	caughtUp := cursorCheckpoint{LastUID: 10, ModSeq: 7}
	if plan := planNewMail(caughtUp, nil, 3); len(plan.Take) != 0 || plan.Next != caughtUp || plan.Remaining != 0 {
		t.Fatalf("nothing new = %#v", plan)
	}
	// A legacy cursor's sweep position is not a new-mail run.
	legacy := cursorCheckpoint{LastUID: 10, ScanUID: 4}
	if plan := planNewMail(legacy, []uint32{10}, 3); plan.Next != (cursorCheckpoint{LastUID: 10}) {
		t.Fatalf("legacy cursor = %#v, want its old sweep position dropped", plan.Next)
	}

	first := planNewMail(caughtUp, []uint32{9, 10, 11, 12, 13, 14, 15}, 2)
	if !reflect.DeepEqual(first.Take, []uint32{15, 14}) || first.Remaining != 3 || first.Next != (cursorCheckpoint{LastUID: 10, ScanUID: 14, TopUID: 15, ModSeq: 7}) {
		t.Fatalf("first page = %#v", first)
	}
	// Mail that arrives during the sweep comes first when it fits.
	second := planNewMail(first.Next, []uint32{11, 12, 13, 14, 15, 16}, 2)
	if !reflect.DeepEqual(second.Take, []uint32{16, 13}) || second.Remaining != 2 || second.Next != (cursorCheckpoint{LastUID: 10, ScanUID: 13, TopUID: 16, ModSeq: 7}) {
		t.Fatalf("second page = %#v", second)
	}
	// More arrived than a page holds: the oldest of it, just above the run.
	third := planNewMail(second.Next, []uint32{11, 12, 13, 14, 15, 16, 17, 18, 19}, 2)
	if !reflect.DeepEqual(third.Take, []uint32{18, 17}) || third.Remaining != 3 || third.Next != (cursorCheckpoint{LastUID: 10, ScanUID: 13, TopUID: 18, ModSeq: 7}) {
		t.Fatalf("third page = %#v", third)
	}
	last := planNewMail(third.Next, []uint32{11, 12, 13, 14, 15, 16, 17, 18, 19}, 3)
	if !reflect.DeepEqual(last.Take, []uint32{19, 12, 11}) || last.Remaining != 0 || last.Next != (cursorCheckpoint{LastUID: 19, ModSeq: 7}) {
		t.Fatalf("last page = %#v", last)
	}
	if retry := planNewMail(third.Next, []uint32{11, 12, 13, 14, 15, 16, 17, 18, 19}, 3); !reflect.DeepEqual(retry, last) {
		t.Fatalf("uncommitted retry = %#v, want %#v", retry, last)
	}
}
