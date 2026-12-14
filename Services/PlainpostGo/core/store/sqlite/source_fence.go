package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// Source fences (phase 6 plan, decision 7; P6-e). A write that the host decided under one account source (it read
// MailSources and checked the source's kind) carries the generation it saw; the core checks it in the write's own
// transaction, so a source flip that lands between the host's read and the write refuses the write
// (ErrSourceChanged, answered store_refused generationConflict) instead of letting it land on the new source.
// Every source write moves the generation by one (ReplaceMailSource, ReleaseNodeBackedAccountToDirect), or creates
// the row at 1, so the generation alone says whether the source the host checked is still the account's.
//
// Every source write also logs a sourceChanged change (ChangeSourceChanged) with its flip as the detail, in the
// same transaction: the host's replay of the log ends the account's Direct work when the flip left direct sync,
// so the cleanup survives a crash between the flip and the host's own reaction to it.

// ChangeSourceChanged is the change kind every account source write logs (ids: the account).
const ChangeSourceChanged = "sourceChanged"

// SourceFence is the source a write was decided under: AccountID's account_mail_sources row at Generation.
type SourceFence struct {
	AccountID  string
	Generation int64
}

// check refuses (ErrSourceChanged) unless the fence's account has a source row at its generation. A nil fence
// passes: the write carries none.
func (f *SourceFence) check(ctx context.Context, tx sqlTx) error {
	if f == nil {
		return nil
	}
	var generation int64
	err := tx.QueryRowContext(ctx, `SELECT generation FROM account_mail_sources WHERE account_id = ?`, f.AccountID).Scan(&generation)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSourceChanged
	}
	if err != nil {
		return err
	}
	if generation != f.Generation {
		return ErrSourceChanged
	}
	return nil
}

// sourceRoute is a source's route for a SourceChange: direct, node or fallback.
func sourceRoute(kind string, mode *string) string {
	if kind == sourceDirect {
		return sourceDirect
	}
	if mode != nil {
		return *mode
	}
	return modeNode
}

// SourceChanged records one source write; it is appended to core_changes with the op list's other changes.
func (o *OpTx) SourceChanged(change store.SourceChange) {
	o.sourceChanges = append(o.sourceChanges, change)
}

// appendSourceChanges logs each recorded source write as one sourceChanged entry (ids: its account).
func (o *OpTx) appendSourceChanges() error {
	for _, change := range o.sourceChanges {
		if _, err := AppendSourceChange(o.Ctx, o.Tx, change); err != nil {
			return err
		}
	}
	return nil
}

// AppendSourceChange logs one sourceChanged entry in tx, with the flip as its detail and its account as the entry's
// account, and returns its seq.
func AppendSourceChange(ctx context.Context, tx sqlTx, change store.SourceChange) (int64, error) {
	if change.Account == "" || change.To == "" {
		return 0, errors.New("core store: a source change without its account or route")
	}
	ids, err := json.Marshal([]string{change.Account})
	if err != nil {
		return 0, err
	}
	detail, err := json.Marshal(change)
	if err != nil {
		return 0, fmt.Errorf("core store: source change: %w", err)
	}
	created := float64(time.Now().UnixNano()) / 1e9
	// Its account is the one the change touched (client-runtime B1).
	result, err := tx.ExecContext(ctx, `INSERT INTO core_changes (kind, ids, created, detail, account_ids) VALUES (?, ?, ?, ?, ?)`,
		ChangeSourceChanged, string(ids), created, string(detail), string(ids))
	if err != nil {
		return 0, fmt.Errorf("core store: append source change: %w", err)
	}
	return result.LastInsertId()
}

// decodeChangeDetail reads a core_changes.detail by its kind: a sourceChanged entry carries its flip, the others
// (rethreaded) a move.
func decodeChangeDetail(c *store.Change, detail string) error {
	if c.Kind == ChangeSourceChanged {
		c.Source = &store.SourceChange{}
		return json.Unmarshal([]byte(detail), c.Source)
	}
	c.Detail = &store.ChangeDetail{}
	return json.Unmarshal([]byte(detail), c.Detail)
}

// LastChangeSeq is the change log's last seq (0 for none): the seq a MailboxChanged event names after a write that
// doesn't return its own (a journal op list's source write, P6-e).
func (d *DB) LastChangeSeq(ctx context.Context) (int64, error) {
	return maxChangeSeq(ctx, d.db)
}
