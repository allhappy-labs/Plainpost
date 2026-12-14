package contentseal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// Family is one table of content columns the backfill walks.
type Family string

const (
	FamilyMessageBodies       Family = "message_bodies"
	FamilyDrafts              Family = "drafts"
	FamilyDraftUploadChunks   Family = "draft_upload_chunks"
	FamilyOperations          Family = "operations"
	FamilyUserRecords         Family = "user_records"
	FamilyTenantRecords       Family = "tenant_records"
	FamilyConversationObjects Family = "conversation_objects"
	FamilyNotificationEvents  Family = "notification_events"
)

// Families is every family, in the order the backfill walks them.
var Families = []Family{FamilyMessageBodies, FamilyDrafts, FamilyDraftUploadChunks, FamilyOperations, FamilyUserRecords, FamilyTenantRecords, FamilyConversationObjects, FamilyNotificationEvents}

const (
	// DefaultBackfillLimit is the most rows one batch visits.
	DefaultBackfillLimit = 200
	// DefaultBackfillMaxBytes is the plaintext one batch holds before it
	// stops early. A batch always takes at least one row, so one 35 MiB
	// draft is a batch of its own.
	DefaultBackfillMaxBytes int64 = 32 << 20
	// DefaultBackfillPause is the wait between two batches.
	DefaultBackfillPause = 20 * time.Millisecond
	// BackfillKeyRetryDelay is the wait after the tenant's key was
	// unavailable; the same batch is then tried again.
	BackfillKeyRetryDelay = time.Minute
	// BackfillPassRetryDelay is the wait before another pass when rows are
	// still pending after one: a live writer held them (SKIP LOCKED) and did
	// not rewrite their content, as a state-only update does not.
	BackfillPassRetryDelay = time.Minute
)

// BackfillStore seals one tenant's stored content in batches. The tenant is
// the one the context carries.
type BackfillStore interface {
	// SealContentBatch visits up to limit rows of family after the cursor
	// after (nil: the start) that are unsealed and non-empty or sealed under
	// a key version other than the current one, stopping early once the
	// batch holds maxBytes of plaintext (it always takes one row). It seals
	// them in one transaction and returns the last visited row's cursor and
	// the number of rows sealed. done is true when fewer than limit rows
	// were visited and the byte cap did not stop the batch.
	//
	// A row it cannot open or update is left as it is and reported in a
	// *SkippedRows error returned with valid next, sealed and done: the rest
	// of the batch is committed. Any other error means nothing committed.
	SealContentBatch(ctx context.Context, family Family, after []byte, limit int, maxBytes int64) (next []byte, sealed int, done bool, err error)
	// ContentSealComplete reports whether a pass under version completed.
	ContentSealComplete(ctx context.Context, version uint64) (bool, error)
	// MarkContentSealComplete records that every content row is sealed
	// under version.
	MarkContentSealComplete(ctx context.Context, version uint64) error
	// PendingContentSeal counts the rows a batch would still select under
	// version: unsealed non-empty ones and ones sealed under another version.
	PendingContentSeal(ctx context.Context, version uint64) (int64, error)
}

// SkippedRows reports rows of one family a batch left as they were: their
// envelope did not open (tampered, or sealed under a version the key no
// longer has) or their update was refused. Keys are the rows' cursors.
type SkippedRows struct {
	Family Family
	Keys   [][]byte
}

func (e *SkippedRows) Error() string {
	return fmt.Sprintf("contentseal: %d %s rows could not be sealed", len(e.Keys), e.Family)
}

// SkippedRow is one row a pass skipped: its family and cursor (DecodeCursor
// gives the primary-key columns after tenant_id).
type SkippedRow struct {
	Family Family
	Key    []byte
}

// ErrRowsSkipped is returned by Run when a pass sealed every row it could
// and the only rows still pending are rows it skipped. The tenant is not
// marked complete; Skipped lists the rows.
var ErrRowsSkipped = errors.New("contentseal: content rows could not be sealed")

// Backfill seals one tenant's content written before sealing (0077) and
// reseals content sealed under a previous key version. It walks every family
// by primary key, one batch per transaction, and records completion so a
// later Run returns at once.
//
// A row it cannot seal does not stall the walk: the row is recorded,
// skipped and reported (ErrRowsSkipped, Skipped), and the tenant stays
// unmarked so operations status shows it pending.
type Backfill struct {
	Store    BackfillStore
	Sealer   *Sealer
	Limit    int                                        // 0 → DefaultBackfillLimit
	MaxBytes int64                                      // 0 → DefaultBackfillMaxBytes
	Pause    time.Duration                              // 0 → DefaultBackfillPause
	Sleep    func(context.Context, time.Duration) error // nil → a timer; tests set it

	once sync.Once
	turn chan struct{} // held by a batch in flight or by a Quiesce

	mu      sync.Mutex
	skipped []SkippedRow
}

// Run walks every family until the tenant's content is sealed under the
// current key version, then marks it. It returns nil when the content is
// complete (at once when an earlier Run marked it). A key that is
// unavailable is waited out (BackfillKeyRetryDelay) without failing; the
// context ending returns its error; ErrRowsSkipped reports rows it could
// not seal; any other store error is returned.
func (b *Backfill) Run(ctx context.Context) error {
	if b == nil || b.Store == nil || b.Sealer == nil {
		return errors.New("contentseal: backfill is not configured")
	}
	var version uint64
	if err := b.retryUnavailable(ctx, func() (err error) {
		version, err = b.Sealer.CurrentVersion(ctx)
		return err
	}); err != nil {
		return err
	}
	var complete bool
	if err := b.retryUnavailable(ctx, func() (err error) {
		complete, err = b.Store.ContentSealComplete(ctx, version)
		return err
	}); err != nil || complete {
		return err
	}
	for {
		skipped, err := b.pass(ctx)
		if err != nil {
			return err
		}
		b.mu.Lock()
		b.skipped = skipped
		b.mu.Unlock()
		var pending int64
		if err := b.retryUnavailable(ctx, func() (err error) {
			pending, err = b.Store.PendingContentSeal(ctx, version)
			return err
		}); err != nil {
			return err
		}
		if pending == 0 {
			return b.withTurn(ctx, func() error {
				return b.retryUnavailable(ctx, func() error { return b.Store.MarkContentSealComplete(ctx, version) })
			})
		}
		if pending <= int64(len(skipped)) {
			return fmt.Errorf("%w: %d rows", ErrRowsSkipped, len(skipped))
		}
		// Rows a live writer held are still pending: walk again later.
		if err := b.sleep(ctx, BackfillPassRetryDelay); err != nil {
			return err
		}
	}
}

// Skipped is the rows the last pass skipped.
func (b *Backfill) Skipped() []SkippedRow {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]SkippedRow, len(b.skipped))
	for i, row := range b.skipped {
		out[i] = SkippedRow{Family: row.Family, Key: bytes.Clone(row.Key)}
	}
	return out
}

// Quiesce waits for the batch in flight and holds further batches until the
// returned release is called (once; later calls do nothing).
func (b *Backfill) Quiesce(ctx context.Context) (func(), error) {
	if err := b.acquire(ctx); err != nil {
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(b.release) }, nil
}

// pass walks every family once and returns the rows it skipped.
func (b *Backfill) pass(ctx context.Context) ([]SkippedRow, error) {
	limit, maxBytes, pause := b.Limit, b.MaxBytes, b.Pause
	if limit <= 0 {
		limit = DefaultBackfillLimit
	}
	if maxBytes <= 0 {
		maxBytes = DefaultBackfillMaxBytes
	}
	if pause <= 0 {
		pause = DefaultBackfillPause
	}
	var skipped []SkippedRow
	for _, family := range Families {
		var after []byte
		for {
			var next []byte
			var done bool
			err := b.withTurn(ctx, func() (err error) {
				next, _, done, err = b.Store.SealContentBatch(ctx, family, after, limit, maxBytes)
				return err
			})
			var rows *SkippedRows
			if errors.As(err, &rows) {
				for _, key := range rows.Keys {
					skipped = append(skipped, SkippedRow{Family: family, Key: bytes.Clone(key)})
				}
				err = nil
			}
			if errors.Is(err, tenantkeys.ErrUnavailable) {
				if err := b.sleep(ctx, BackfillKeyRetryDelay); err != nil {
					return nil, err
				}
				continue
			}
			if err != nil {
				return nil, err
			}
			if done {
				break
			}
			after = next
			if err := b.sleep(ctx, pause); err != nil {
				return nil, err
			}
		}
	}
	return skipped, nil
}

// retryUnavailable runs f until it returns anything but ErrUnavailable,
// waiting BackfillKeyRetryDelay after each ErrUnavailable.
func (b *Backfill) retryUnavailable(ctx context.Context, f func() error) error {
	for {
		err := f()
		if !errors.Is(err, tenantkeys.ErrUnavailable) {
			return err
		}
		if err := b.sleep(ctx, BackfillKeyRetryDelay); err != nil {
			return err
		}
	}
}

func (b *Backfill) withTurn(ctx context.Context, f func() error) error {
	if err := b.acquire(ctx); err != nil {
		return err
	}
	defer b.release()
	return f()
}

func (b *Backfill) acquire(ctx context.Context) error {
	b.once.Do(func() { b.turn = make(chan struct{}, 1) })
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case b.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *Backfill) release() { <-b.turn }

func (b *Backfill) sleep(ctx context.Context, d time.Duration) error {
	if b.Sleep != nil {
		return b.Sleep(ctx, d)
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// EncodeCursor frames cursor parts as u32be(len) ‖ bytes each.
func EncodeCursor(parts ...[]byte) []byte {
	size := 0
	for _, part := range parts {
		size += 4 + len(part)
	}
	out := make([]byte, 0, size)
	for _, part := range parts {
		out = lp(out, part)
	}
	return out
}

// DecodeCursor splits an EncodeCursor value of exactly n parts. An empty
// cursor is the start and decodes to nil.
func DecodeCursor(cursor []byte, n int) ([][]byte, error) {
	if len(cursor) == 0 {
		return nil, nil
	}
	parts := make([][]byte, 0, n)
	rest := cursor
	for range n {
		if len(rest) < 4 {
			return nil, errors.New("contentseal: malformed backfill cursor")
		}
		size := binary.BigEndian.Uint32(rest)
		rest = rest[4:]
		if uint64(size) > uint64(len(rest)) {
			return nil, errors.New("contentseal: malformed backfill cursor")
		}
		parts = append(parts, rest[:size])
		rest = rest[size:]
	}
	if len(rest) != 0 {
		return nil, errors.New("contentseal: malformed backfill cursor")
	}
	return parts, nil
}
