package postgres

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantdb"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// roundTrips counts what a transaction sends: every statement, and every trip to the server (a batch is one).
type roundTrips struct {
	trips, statements atomic.Int64
	mu                sync.Mutex
	alone             map[string]int
}

// one counts a statement sent on its own, under the start of its text, so a failure can name the offender.
func (c *roundTrips) one(sql string) {
	c.trips.Add(1)
	c.statements.Add(1)
	sql = strings.Join(strings.Fields(sql), " ")
	if len(sql) > 70 {
		sql = sql[:70]
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.alone == nil {
		c.alone = map[string]int{}
	}
	c.alone[sql]++
}

func (c *roundTrips) reset() {
	c.trips.Store(0)
	c.statements.Store(0)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.alone = nil
}

// repeated lists the statements sent alone more than once, most often first.
func (c *roundTrips) repeated() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var lines []string
	for sql, times := range c.alone {
		if times > 1 {
			lines = append(lines, fmt.Sprintf("%5d  %s", times, sql))
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(lines)))
	return strings.Join(lines, "\n")
}

type countingDB struct {
	tenantdb.DB
	count *roundTrips
}

func (d countingDB) BeginTx(ctx context.Context, options pgx.TxOptions) (pgx.Tx, error) {
	tx, err := d.DB.BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	return countingTx{Tx: tx, count: d.count}, nil
}

type countingTx struct {
	pgx.Tx
	count *roundTrips
}

func (t countingTx) Begin(ctx context.Context) (pgx.Tx, error) {
	t.count.one("SAVEPOINT")
	tx, err := t.Tx.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return countingTx{Tx: tx, count: t.count}, nil
}

func (t countingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.count.one(sql)
	return t.Tx.Exec(ctx, sql, args...)
}

func (t countingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	t.count.one(sql)
	return t.Tx.Query(ctx, sql, args...)
}

func (t countingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	t.count.one(sql)
	return t.Tx.QueryRow(ctx, sql, args...)
}

func (t countingTx) SendBatch(ctx context.Context, batch *pgx.Batch) pgx.BatchResults {
	t.count.trips.Add(1)
	t.count.statements.Add(int64(batch.Len()))
	return t.Tx.SendBatch(ctx, batch)
}

// commitPageOf is a provider page of count messages, one membership each; every tenth carries an attachment.
func commitPageOf(logical identity.LogicalMailboxID, count int, expected uint64) mail.ProviderDelta {
	delta := mail.ProviderDelta{
		LogicalMailbox:   logical,
		Provider:         mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		ExpectedRevision: expected,
		Revision:         expected + 1,
		ExpectedCursor:   cursorFor(expected),
		Cursor:           cursorFor(expected + 1),
	}
	for index := range count {
		id := fmt.Sprintf("page-message-%03d", index)
		message := mail.Message{
			ID:         mail.MessageID(id),
			ThreadID:   mail.ThreadID("page-thread-" + id),
			Sender:     "sender@example.test",
			Recipients: []string{"recipient@example.test"},
			Subject:    "subject " + id,
			Body:       "body " + id,
			ReceivedAt: time.Now().UTC(),
		}
		if index%10 == 0 {
			message.Attachments = []mail.Attachment{{PartID: "part-1", Filename: "file-" + id, MIME: "text/plain", Size: 4}}
		}
		delta.Messages = append(delta.Messages, message)
		delta.Memberships = append(delta.Memberships, mail.Membership{
			LogicalMailbox: logical,
			Provider:       delta.Provider,
			RawID:          fmt.Sprintf("%d", index+1),
			MessageID:      message.ID,
		})
	}
	return delta
}

// A page of 200 messages was 2,219 statements, each a trip to PostgreSQL of its own (NA-7). The page is now read
// once and its writes go in batches: the number of trips no longer grows with the page, apart from the messages
// that carry attachments.
func TestLiveAPageCommitsInAFewRoundTrips(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	count := &roundTrips{}
	repository.pool = countingDB{DB: repository.pool, count: count}

	const messages = 200
	// A page of new mail, then the same page again (a reconcile that reads what the Node already has).
	for revision, name := range []string{"new mail", "the same mail again"} {
		count.reset()
		started := time.Now()
		if _, err := repository.CommitProjectionDelta(ctx, liveAccount, commitPageOf(logical, messages, uint64(revision))); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		trips, statements := count.trips.Load(), count.statements.Load()
		t.Logf("%s: %d messages in %d round trips (%d statements), %s", name, messages, trips, statements, time.Since(started).Round(time.Millisecond))
		// 20 of the 200 carry an attachment, and each of those is still a few trips of its own.
		if trips > 100 {
			t.Fatalf("%s: %d round trips for %d messages; the commit asks per message again:\n%s", name, trips, messages, count.repeated())
		}
	}
	var stored, members, attachments, bindings int
	if err := repository.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM node_messages WHERE account_id=$1),
		(SELECT count(*) FROM node_memberships WHERE account_id=$1),
		(SELECT count(*) FROM node_attachments WHERE account_id=$1),
		(SELECT count(*) FROM node_attachment_bindings WHERE account_id=$1)`, liveAccount.String()).Scan(&stored, &members, &attachments, &bindings); err != nil {
		t.Fatal(err)
	}
	if stored != messages || members != messages || attachments != messages/10 || bindings != messages/10 {
		t.Fatalf("stored %d messages, %d memberships, %d attachments, %d bindings; want %d, %d, %d, %d", stored, members, attachments, bindings, messages, messages, messages/10, messages/10)
	}
}
