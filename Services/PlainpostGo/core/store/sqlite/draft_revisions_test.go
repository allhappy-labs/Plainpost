//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"context"
	"errors"
	"testing"
)

// Draft revisions (draft_revisions.go): a save names the revision it starts from; a base belongs to its route.

func revisionsOf(t *testing.T, db *DB, id string) DraftRevisionState {
	t.Helper()
	state, found, err := db.DraftRevisionOf(context.Background(), id)
	if err != nil || !found {
		t.Fatalf("revisions of %s: found %v err %v", id, found, err)
	}
	return state
}

// The revision is 1 on the first save and moves only when the content does; a save from a stale revision is a
// local conflict naming the stored one, and writes nothing.
func TestDraftSaveRevisionIsACompareAndSet(t *testing.T) {
	ctx := context.Background()
	db := fenceStore(t)
	draft := fenceDraft("drf_cas", "First")
	zero := int64(0)
	saved, err := db.SaveDraftChecked(ctx, draft, DraftSaveCheck{BaseRevision: &zero})
	if err != nil || saved.Revision != 1 {
		t.Fatalf("create: %+v %v", saved, err)
	}
	if again, err := db.SaveDraftChecked(ctx, draft, DraftSaveCheck{}); err != nil || again.Revision != 1 {
		t.Fatalf("unchanged save: %+v %v", again, err)
	}
	one := int64(1)
	draft.Subject = "Second"
	if edited, err := db.SaveDraftChecked(ctx, draft, DraftSaveCheck{BaseRevision: &one}); err != nil || edited.Revision != 2 {
		t.Fatalf("edit: %+v %v", edited, err)
	}
	// A second writer still at 1.
	stale := fenceDraft("drf_cas", "Other writer")
	_, err = db.SaveDraftChecked(ctx, stale, DraftSaveCheck{BaseRevision: &one})
	var conflict *DraftRevisionConflict
	if !errors.As(err, &conflict) || conflict.Where != DraftConflictLocal || conflict.Current != 2 || !errors.Is(err, ErrDraftConflict) {
		t.Fatalf("stale save: %v", err)
	}
	if stored, _, _ := db.LoadDraft(ctx, "drf_cas"); stored.Subject != "Second" {
		t.Fatalf("the stale save wrote %q", stored.Subject)
	}
	// A create (base 0) over a draft another writer made conflicts too.
	if _, err := db.SaveDraftChecked(ctx, fenceDraft("drf_cas", "Create"), DraftSaveCheck{BaseRevision: &zero}); !errors.As(err, &conflict) || conflict.Current != 2 {
		t.Fatalf("create over a stored draft: %v", err)
	}
}

// A save keeps the core's columns (an upsert, not INSERT OR REPLACE): the base a server save recorded outlives the
// next local save.
func TestDraftSaveKeepsItsBase(t *testing.T) {
	ctx := context.Background()
	db := fenceStore(t)
	draft := fenceDraft("drf_base", "Subject")
	if _, err := db.SaveDraftChecked(ctx, draft, DraftSaveCheck{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.RecordServerDraft(ctx, ServerDraftAppend{DraftID: draft.ID, AccountID: cqAccount, MailboxPath: "Drafts",
		UIDValidity: 9, UID: 4, Revision: 1}); err != nil {
		t.Fatal(err)
	}
	draft.BodyPlain = "Edited"
	if _, err := db.SaveDraftChecked(ctx, draft, DraftSaveCheck{}); err != nil {
		t.Fatal(err)
	}
	if got := revisionsOf(t, db, draft.ID); got != (DraftRevisionState{Revision: 2, BaseRevision: 1}) {
		t.Fatalf("revisions %+v", got)
	}
	// Keep mine moves the base to the conflict's revision; a Node's late answer never moves it back.
	if _, err := db.RebaseDraft(ctx, draft.ID, 7); err != nil {
		t.Fatal(err)
	}
	if err := db.RecordNodeDraftBase(ctx, draft.ID, 5); err != nil {
		t.Fatal(err)
	}
	if got := revisionsOf(t, db, draft.ID).BaseRevision; got != 7 {
		t.Fatalf("base %d", got)
	}
	if err := db.RecordNodeDraftBase(ctx, draft.ID, 9); err != nil {
		t.Fatal(err)
	}
	if got := revisionsOf(t, db, draft.ID).BaseRevision; got != 9 {
		t.Fatalf("base %d", got)
	}
	if _, err := db.RebaseDraft(ctx, "drf_none", 1); !errors.Is(err, ErrDraftNotFound) {
		t.Fatalf("rebase of no draft: %v", err)
	}
}

// Changing an account's source forgets its drafts' bases (a Direct copy's revision means nothing to its Node), and
// leaves their own revisions.
func TestSourceChangeForgetsDraftBases(t *testing.T) {
	ctx := context.Background()
	db := fenceStore(t)
	draft := fenceDraft("drf_route", "Subject")
	if _, err := db.SaveDraftChecked(ctx, draft, DraftSaveCheck{}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RebaseDraft(ctx, draft.ID, 4); err != nil {
		t.Fatal(err)
	}
	flipToNode(t, db)
	if got := revisionsOf(t, db, draft.ID); got != (DraftRevisionState{Revision: 1, BaseRevision: 0}) {
		t.Fatalf("after the flip: %+v", got)
	}
}

// A restored draft's first save is checked (#77): the Drafts read names the revision in the payload's row, so a
// composer that restores the draft and names it saves over its own read, and one restored before a save elsewhere
// is a local conflict, not an overwrite. A draft no save gave a revision reads 0, which its first save names too.
func TestDraftReadNamesTheRevisionARestoredSaveExpects(t *testing.T) {
	ctx := context.Background()
	db := fenceStore(t)
	draft := fenceDraft("drf_restore", "First")
	if _, err := db.SaveDraftChecked(ctx, draft, DraftSaveCheck{}); err != nil {
		t.Fatal(err)
	}
	read := func() int64 {
		t.Helper()
		rows, err := db.DraftsByID(ctx, []string{draft.ID}, false)
		if err != nil || len(rows) != 1 || rows[0].Revision == nil {
			t.Fatalf("read: %+v %v", rows, err)
		}
		return *rows[0].Revision
	}
	restored := read()
	if restored != 1 {
		t.Fatalf("restored at %d", restored)
	}
	// Another writer saves after the composer restored it.
	other := fenceDraft("drf_restore", "Elsewhere")
	if _, err := db.SaveDraftChecked(ctx, other, DraftSaveCheck{}); err != nil {
		t.Fatal(err)
	}
	draft.Subject = "Composer"
	var conflict *DraftRevisionConflict
	if _, err := db.SaveDraftChecked(ctx, draft, DraftSaveCheck{BaseRevision: &restored}); !errors.As(err, &conflict) || conflict.Current != 2 {
		t.Fatalf("restored save over a newer one: %v", err)
	}
	// Restored again, the first save goes through.
	restored = read()
	if saved, err := db.SaveDraftChecked(ctx, draft, DraftSaveCheck{BaseRevision: &restored}); err != nil || saved.Revision != 3 {
		t.Fatalf("restored save: %+v %v", saved, err)
	}
	// A draft stored before revisions reads 0, and a save naming 0 finds it.
	if _, err := db.db.ExecContext(ctx, `UPDATE drafts SET revision = 0 WHERE id = ?`, draft.ID); err != nil {
		t.Fatal(err)
	}
	if restored = read(); restored != 0 {
		t.Fatalf("legacy draft read %d", restored)
	}
	draft.Subject = "After revisions"
	if saved, err := db.SaveDraftChecked(ctx, draft, DraftSaveCheck{BaseRevision: &restored}); err != nil || saved.Revision != 1 {
		t.Fatalf("legacy restored save: %+v %v", saved, err)
	}
}
