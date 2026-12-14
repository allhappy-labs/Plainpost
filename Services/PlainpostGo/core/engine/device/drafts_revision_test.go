package device

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail/compose"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Draft revisions in Direct mode (Protocol/draft-sync-v1, conversation-state design §3.5): each server copy carries
// X-Plainpost-Draft-Revision, and a resave checks the copies in Drafts against the draft's base first.

func revisionOf(t *testing.T, m providertest.Message) string {
	t.Helper()
	for _, line := range bytes.Split(m.Raw, []byte("\r\n")) {
		if value, ok := bytes.CutPrefix(line, []byte(compose.DraftRevisionHeader+": ")); ok {
			return string(value)
		}
		if len(line) == 0 {
			break
		}
	}
	return ""
}

// otherWritersCopy is a copy of draftID another device left in Drafts at revision (none when revision is "").
func otherWritersCopy(f *fixture, draftID, revision, body string) uint32 {
	var extra []string
	if revision != "" {
		extra = append(extra, compose.DraftRevisionHeader+": "+revision)
	}
	return f.server.DeliverMessage("Drafts", providertest.Message{Raw: rawMessage("<"+draftID+"@plainpost.local>", testEmail, "Hello there", body, extra...),
		Flags: []string{`\Draft`, `\Seen`}})
}

func requireRevisions(t *testing.T, f *fixture, draftID string, revision, base int64) {
	t.Helper()
	state, found, err := f.store.DraftRevisionOf(context.Background(), draftID)
	if err != nil || !found || state.Revision != revision || state.BaseRevision != base {
		t.Fatalf("revisions %+v found %v err %v, want revision %d base %d", state, found, err, revision, base)
	}
}

func serverConflict(t *testing.T, err error, current int64) {
	t.Helper()
	var conflict *sqlite.DraftRevisionConflict
	if !errors.As(err, &conflict) || conflict.Where != sqlite.DraftConflictServer || conflict.Current != current || !errors.Is(err, sqlite.ErrDraftConflict) {
		t.Fatalf("err %v, want a server conflict at %d", err, current)
	}
}

// The first copy carries the draft's revision and becomes its base; a resave checks it and goes up above it.
func TestDraftCopyCarriesRevisionAndResaveChecksIt(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	draft := testDraft("drf_rev")
	saved, err := f.store.SaveDraftChecked(ctx, draft, sqlite.DraftSaveCheck{})
	if err != nil || saved.Revision != 1 {
		t.Fatalf("saved %+v err %v", saved, err)
	}
	first, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	if err != nil {
		t.Fatal(err)
	}
	copies := serverDraftCopies(f, draft.ID)
	if first.Revision != 1 || len(copies) != 1 || revisionOf(t, copies[0]) != "1" || first.ConflictCopies != 0 {
		t.Fatalf("result %+v copies %d revision %q", first, len(copies), revisionOf(t, copies[0]))
	}
	requireRevisions(t, f, draft.ID, 1, 1)
	if recorded, _, _ := f.store.ServerDraftOf(ctx, draft.ID); recorded.UID != first.UID {
		t.Fatalf("recorded %+v", recorded)
	}
	if n := f.count(`SELECT revision FROM core_server_drafts WHERE draft_id = 'drf_rev'`); n != 1 {
		t.Fatalf("recorded copy revision %d", n)
	}

	// Two edits, one resave: the copy carries revision 3.
	for _, body := range []string{"One.", "Two."} {
		draft.BodyPlain = body
		if _, err := f.store.SaveDraftChecked(ctx, draft, sqlite.DraftSaveCheck{}); err != nil {
			t.Fatal(err)
		}
	}
	second, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	if err != nil || second.Revision != 3 {
		t.Fatalf("second %+v err %v", second, err)
	}
	f.engine.RunJournal()
	copies = serverDraftCopies(f, draft.ID)
	if len(copies) != 1 || revisionOf(t, copies[0]) != "3" || !bytes.Contains(copies[0].Raw, []byte("Two.")) {
		t.Fatalf("after the resave: %d copies", len(copies))
	}
	requireRevisions(t, f, draft.ID, 3, 3)

	// An unchanged resave still goes above the base, so no other writer based on 3 overwrites it unseen.
	third, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	if err != nil || third.Revision != 4 {
		t.Fatalf("third %+v err %v", third, err)
	}
	requireRevisions(t, f, draft.ID, 3, 4)
}

// Another writer's newer copy is a conflict: nothing is appended and nothing erased. Keep mine (RebaseDraft at the
// conflict's revision) replaces that copy, and only that one.
func TestDraftResaveOverANewerCopyConflictsUntilRebased(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	draft := testDraft("drf_two_writers")
	if _, err := f.store.SaveDraftChecked(ctx, draft, sqlite.DraftSaveCheck{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID}); err != nil {
		t.Fatal(err)
	}
	theirs := otherWritersCopy(f, draft.ID, "7", "Their version.")
	draft.BodyPlain = "My version."
	if _, err := f.store.SaveDraftChecked(ctx, draft, sqlite.DraftSaveCheck{}); err != nil {
		t.Fatal(err)
	}
	before := len(serverDraftCopies(f, draft.ID))
	_, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	serverConflict(t, err, 7)
	f.engine.RunJournal()
	if after := len(serverDraftCopies(f, draft.ID)); after != before {
		t.Fatalf("a conflicting save changed the copies: %d -> %d", before, after)
	}
	requireRevisions(t, f, draft.ID, 2, 1)

	if _, err := f.store.RebaseDraft(ctx, draft.ID, 7); err != nil {
		t.Fatal(err)
	}
	kept, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	if err != nil || kept.Revision != 8 || kept.ConflictCopies != 0 {
		t.Fatalf("kept %+v err %v", kept, err)
	}
	f.engine.RunJournal()
	copies := serverDraftCopies(f, draft.ID)
	if len(copies) != 1 || revisionOf(t, copies[0]) != "8" || !bytes.Contains(copies[0].Raw, []byte("My version.")) {
		t.Fatalf("after keep mine: %d copies", len(copies))
	}
	if serverHasUID(f, "Drafts", theirs) {
		t.Fatal("the copy keep mine replaced is still there")
	}
}

// A draft whose copy is gone (sent, discarded or taken over elsewhere) is a conflict at 0, not a silent new copy;
// keep mine with 0 saves it again.
func TestDraftResaveAfterItsCopyIsGoneConflicts(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	draft := testDraft("drf_gone")
	if _, err := f.store.SaveDraftChecked(ctx, draft, sqlite.DraftSaveCheck{}); err != nil {
		t.Fatal(err)
	}
	first, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	if err != nil {
		t.Fatal(err)
	}
	if !f.server.Remove("Drafts", uint32(first.UID)) {
		t.Fatal("no copy to remove")
	}
	_, err = f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	serverConflict(t, err, 0)
	if n := len(serverDraftCopies(f, draft.ID)); n != 0 {
		t.Fatalf("copies = %d", n)
	}
	if _, err := f.store.RebaseDraft(ctx, draft.ID, 0); err != nil {
		t.Fatal(err)
	}
	again, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	if err != nil || again.Revision != 1 {
		t.Fatalf("again %+v err %v", again, err)
	}
	if n := len(serverDraftCopies(f, draft.ID)); n != 1 {
		t.Fatalf("copies = %d", n)
	}
}

// A lost race leaves another copy beside the base's: the save goes on (keep-both), replaces its base's copy, and
// leaves the other where the person sees it, never erased silently.
func TestDraftResaveKeepsALosingCopy(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	draft := testDraft("drf_race")
	if _, err := f.store.SaveDraftChecked(ctx, draft, sqlite.DraftSaveCheck{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID}); err != nil {
		t.Fatal(err)
	}
	loser := otherWritersCopy(f, draft.ID, "", "Lost the race.")
	draft.BodyPlain = "Won."
	if _, err := f.store.SaveDraftChecked(ctx, draft, sqlite.DraftSaveCheck{}); err != nil {
		t.Fatal(err)
	}
	won, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	if err != nil || won.Revision != 2 || won.ConflictCopies != 1 {
		t.Fatalf("won %+v err %v", won, err)
	}
	f.engine.RunJournal()
	if !serverHasUID(f, "Drafts", loser) {
		t.Fatal("the losing copy was erased")
	}
	if n := len(serverDraftCopies(f, draft.ID)); n != 2 {
		t.Fatalf("copies = %d, want the new one and the loser", n)
	}
}

// A draft from before revisions (base 0, its copy without a header) saves unchecked, as before, and from then on
// carries revisions.
func TestDraftFromBeforeRevisionsSavesUnchecked(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	draft := testDraft("drf_legacy")
	if _, _, err := f.store.SaveDraft(ctx, draft, nil); err != nil {
		t.Fatal(err)
	}
	otherWritersCopy(f, draft.ID, "", "From an older Plainpost.")
	if err := f.store.ExecForTest(ctx, `UPDATE drafts SET revision = 0, base_revision = 0 WHERE id = ?`, draft.ID); err != nil {
		t.Fatal(err)
	}
	synced, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	if err != nil || synced.Revision != 1 {
		t.Fatalf("synced %+v err %v", synced, err)
	}
	requireRevisions(t, f, draft.ID, 0, 1)
}

func serverHasUID(f *fixture, mailbox string, uid uint32) bool {
	for _, m := range f.server.Messages(mailbox) {
		if m.UID == uid {
			return true
		}
	}
	return false
}

// A server whose header search misses the draft's copy (its index hasn't caught up) never makes the copy look gone:
// the core reads the copy it recorded by its UID too.
func TestDraftResaveReadsItsRecordedCopyWhenSearchMissesIt(t *testing.T) {
	f := draftFixture(t)
	ctx := context.Background()
	draft := testDraft("drf_lagging")
	if _, err := f.store.SaveDraftChecked(ctx, draft, sqlite.DraftSaveCheck{}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID}); err != nil {
		t.Fatal(err)
	}
	f.server.SetHeaderSearchBlind(true)
	draft.BodyPlain = "Edited."
	if _, err := f.store.SaveDraftChecked(ctx, draft, sqlite.DraftSaveCheck{}); err != nil {
		t.Fatal(err)
	}
	second, err := f.engine.SyncDraftToServer(ctx, DraftSync{DraftID: draft.ID})
	if err != nil || second.Revision != 2 {
		t.Fatalf("second %+v err %v", second, err)
	}
	f.server.SetHeaderSearchBlind(false)
	f.engine.RunJournal()
	if copies := serverDraftCopies(f, draft.ID); len(copies) != 1 || revisionOf(t, copies[0]) != "2" {
		t.Fatalf("copies %d", len(copies))
	}
}
