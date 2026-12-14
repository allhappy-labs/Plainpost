package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
)

// Draft revisions (conversation-state design §3.5, #37; the schema 23 columns drafts.revision and base_revision,
// core_server_drafts.revision). Every mode checks a draft save against a revision:
//   - revision is the draft's own content revision on this device: 1 on its first save, one more with each save
//     that changes its content (SaveDraftChecked). A save naming a BaseRevision must find it (a compare-and-set
//     between the writers of one store: the composer, an agent, the CLI).
//   - base_revision is the server's revision this content was last reconciled with: the X-Plainpost-Draft-Revision
//     of the copy the core last appended to the account's Drafts (Direct, and a Node account's fallback), or the Node
//     draft revision the last applied save left (node mode). A server save is checked against it
//     (Protocol/draft-sync-v1 for Direct; the Node's expectedRevision for node mode). 0 is "not known" (a draft from
//     before schema 23, one never saved to a server, one whose account changed route): a Direct save checks nothing,
//     as before revisions; a Node save creates the draft when the Node doesn't have it and is a conflict when it does
//     (draft-sync-v1 node-base-v1), never a save over the Node's current revision.
//   - core_server_drafts.revision is the revision of the recorded copy itself.
// A base belongs to the route it was taken under, so changing an account's source forgets its drafts' bases
// (forgetDraftBases): a Direct copy's revision means nothing to a Node and the reverse.

// Where a draft conflict was found (DraftRevisionConflict.Where).
const (
	DraftConflictLocal  = "local"
	DraftConflictServer = "server"
	DraftConflictNode   = "node"
)

// DraftRevisionConflict is a draft save refused by its revision: the store's draft is at another revision than the
// save's base (local), the newest server copy isn't the base (server; Current 0 when no copy is left: sent,
// discarded or taken over elsewhere), or the Node's draft moved on (node; Current 0 when the Node didn't say).
// Nothing was written. errors.Is(err, ErrDraftConflict) holds.
type DraftRevisionConflict struct {
	Where   string
	Current int64
}

func (e *DraftRevisionConflict) Error() string {
	return fmt.Sprintf("core store: the draft is at revision %d elsewhere (%s)", e.Current, e.Where)
}

// Is makes a revision conflict a draft conflict.
func (e *DraftRevisionConflict) Is(target error) bool { return target == ErrDraftConflict }

// nextDraftRevision is a save's revision: 1 for a new draft, the stored one + 1 when the content changed, the stored
// one when it didn't (and 1 for a stored draft that never had one and changes).
func nextDraftRevision(exists bool, stored int64, storedHash, hash string) int64 {
	switch {
	case !exists:
		return 1
	case storedHash == hash:
		return stored
	case stored >= math.MaxInt64:
		return stored
	}
	return stored + 1
}

// DraftRevisionState is a stored draft's revision columns.
type DraftRevisionState struct {
	Revision     int64
	BaseRevision int64
}

// DraftRevisionOf reads a stored draft's revisions (found false when there is no such draft).
func (d *DB) DraftRevisionOf(ctx context.Context, draftID string) (DraftRevisionState, bool, error) {
	return draftRevisionOf(ctx, d.db, draftID)
}

func draftRevisionOf(ctx context.Context, q sqlTx, draftID string) (DraftRevisionState, bool, error) {
	var state DraftRevisionState
	err := q.QueryRowContext(ctx, `SELECT revision, base_revision FROM drafts WHERE id = ?`, draftID).Scan(&state.Revision, &state.BaseRevision)
	if errors.Is(err, sql.ErrNoRows) {
		return DraftRevisionState{}, false, nil
	}
	return state, err == nil, err
}

// RebaseDraft is "keep my version" after a server or Node conflict: the draft's base becomes current, the revision
// the conflict named, so its next server save replaces that version (and only that one: a newer save elsewhere
// conflicts again). 0 forgets the base (the server copy is gone, or the Node didn't say). ErrDraftNotFound when there
// is no such draft. Writes a draftSaved change.
func (d *DB) RebaseDraft(ctx context.Context, draftID string, current int64) (int64, error) {
	if current < 0 {
		return 0, Refused("Invalid draft revision.")
	}
	var seq int64
	err := d.Update(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE drafts SET base_revision = ? WHERE id = ?`, current, draftID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrDraftNotFound
		}
		seq, err = AppendChange(ctx, tx, ChangeDraftSaved, []string{draftID})
		return err
	})
	return seq, err
}

// RecordNodeDraftBase records the Node draft revision an applied save left the draft at: its base for the next
// save. A base only moves forward (an older save's late answer leaves a newer base alone); a gone draft is no error.
func (d *DB) RecordNodeDraftBase(ctx context.Context, draftID string, revision int64) error {
	if revision <= 0 {
		return nil
	}
	return d.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE drafts SET base_revision = ? WHERE id = ? AND base_revision < ?`, revision, draftID, revision)
		return err
	})
}

// forgetDraftBases forgets the server bases of accountID's drafts: its source changed, so the revisions they name
// belong to the route it left.
func forgetDraftBases(o *OpTx, accountID string) error {
	_, err := o.Exec(`UPDATE drafts SET base_revision = 0 WHERE owner_account_id = ? AND base_revision <> 0`, accountID)
	return err
}
