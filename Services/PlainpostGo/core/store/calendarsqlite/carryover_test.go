package calendarsqlite

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// failCarryOvers makes every carry-over of an aside file whose name passes match fail until the returned func runs.
func failCarryOvers(t *testing.T, match func(aside string) bool, cause error) (stop func(), calls *atomic.Int32) {
	t.Helper()
	calls = new(atomic.Int32)
	carryOverFault = func(aside string) error {
		calls.Add(1)
		if match == nil || match(aside) {
			return cause
		}
		return nil
	}
	stop = func() { carryOverFault = nil }
	t.Cleanup(stop)
	return stop, calls
}

var errInjected = errors.New("injected carry-over failure")

// accountRows counts an account's rows in every table with an account_id.
func accountRows(t *testing.T, d *DB, account identity.AccountID) map[string]int {
	t.Helper()
	tables, err := accountTables(bg, d.db)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, table := range tables {
		var n int
		if err := d.db.QueryRowContext(bg, `SELECT count(*) FROM "`+table+`" WHERE account_id=?`, account.String()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			out[table] = n
		}
	}
	return out
}

func seedOtherAccount(t *testing.T, d *DB) {
	t.Helper()
	c := calendar.Connection{ID: "20000000-0000-4000-8000-000000000001", Account: otherAcct, Generation: 1, Kind: "caldav", Delivery: "email", Enabled: true}
	if err := d.PutConnection(bg, c, 0); err != nil {
		t.Fatal(err)
	}
}

func reopenWriter(t *testing.T, d *DB, dir string, reset bool, epoch string) *DB {
	t.Helper()
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	if reset {
		d, err = OpenWriterReset(bg, dir, Options{Epoch: epoch})
	} else {
		d, err = Open(bg, dir, store.Writer, Options{Epoch: epoch})
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// S1: an account removed while its rows wait in a moved-aside file stays removed after the carry-over succeeds.
func TestRemoveAccountHoldsThroughALaterCarryOver(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	seedOtherAccount(t, d)
	stop, _ := failCarryOvers(t, nil, errInjected)
	d = reopenWriter(t, d, dir, true, "epoch-2")
	if pending, err := d.CarryOverPending(); !pending || !errors.Is(err, errInjected) {
		t.Fatalf("pending = %v %v", pending, err)
	}
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	stop()
	d = reopenWriter(t, d, dir, false, "epoch-2")
	if pending, err := d.CarryOverPending(); pending || err != nil {
		t.Fatalf("pending after = %v %v", pending, err)
	}
	if rows := accountRows(t, d, testAccount); len(rows) != 0 {
		t.Fatalf("the removed account's rows came back: %v", rows)
	}
	if conns, err := d.Connections(bg, otherAcct); err != nil || len(conns) != 1 {
		t.Fatalf("other account = %+v %v", conns, err)
	}
	var erasures int
	_ = d.db.QueryRowContext(bg, `SELECT count(*) FROM `+erasuresTable).Scan(&erasures)
	if erasures != 0 {
		t.Fatalf("erasures kept with no file waiting: %d", erasures)
	}
}

// S1: an erasure recorded in a newer aside file filters an older one, and an older file waits while a newer one fails.
func TestErasuresInANewerAsideFilterAnOlderOne(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	seedOtherAccount(t, d)
	stop, _ := failCarryOvers(t, nil, errInjected)
	d = reopenWriter(t, d, dir, true, "epoch-2") // aside 1 (the journal) waits
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	d = reopenWriter(t, d, dir, true, "epoch-3") // aside 2 (the erasure) waits too
	path := filepath.Join(dir, store.CalendarFileName)
	asides, _ := AsideFiles(path)
	if len(asides) != 2 {
		t.Fatalf("asides = %v", asides)
	}
	// The newer file fails again: the older one isn't copied without its erasures.
	stop()
	newest := asides[1]
	stop, _ = failCarryOvers(t, func(aside string) bool { return aside == newest }, errInjected)
	d = reopenWriter(t, d, dir, false, "epoch-3")
	if rows := accountRows(t, d, testAccount); len(rows) != 0 {
		t.Fatalf("an older file came over before the newer file's erasure: %v", rows)
	}
	if left, _ := AsideFiles(path); len(left) != 2 {
		t.Fatalf("asides after a newer file failed = %v", left)
	}
	stop()
	d = reopenWriter(t, d, dir, false, "epoch-3")
	if left, _ := AsideFiles(path); len(left) != 0 {
		t.Fatalf("asides left = %v", left)
	}
	if rows := accountRows(t, d, testAccount); len(rows) != 0 {
		t.Fatalf("the removed account's rows came back: %v", rows)
	}
	if conns, _ := d.Connections(bg, otherAcct); len(conns) != 1 {
		t.Fatalf("other account lost: %+v", conns)
	}
}

// S1: a device calendar account ID is derived from the mail account ID (device.AccountIdentity), so an account
// removed and added again has its old ID. An erasure recorded while a file waited filters only the files older than
// the one it was recorded in: the account's rows written after it come over, its older rows don't.
func TestAnAccountAddedAgainKeepsItsNewRowsThroughACarryOver(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	stop, _ := failCarryOvers(t, nil, errInjected)
	d = reopenWriter(t, d, dir, true, "epoch-2") // aside 1 (the account's journal) waits
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	again := calendar.Connection{ID: "30000000-0000-4000-8000-000000000001", Account: testAccount, Generation: 1, Kind: "caldav", Delivery: "email", Enabled: true}
	if err := d.PutConnection(bg, again, 0); err != nil {
		t.Fatal(err)
	}
	d = reopenWriter(t, d, dir, true, "epoch-3") // aside 2 (the erasure and the account added again) waits too
	stop()
	d = reopenWriter(t, d, dir, false, "epoch-3")
	if left, _ := AsideFiles(filepath.Join(dir, store.CalendarFileName)); len(left) != 0 {
		t.Fatalf("asides left = %v", left)
	}
	conns, err := d.Connections(bg, testAccount)
	if err != nil {
		t.Fatal(err)
	}
	if len(conns) != 1 || conns[0].ID != again.ID {
		t.Fatalf("connections of the account added again = %+v", conns)
	}
	if rows := accountRows(t, d, testAccount); len(rows) != 1 || rows["calendar_connections"] != 1 {
		t.Fatalf("the account's rows from before its removal came back: %v", rows)
	}
}

// S1: message erasure holds through a later carry-over (a durable table keyed by message, as P7-e1's outbox links).
func TestForgetMessagesHoldsThroughALaterCarryOver(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedConnection(t, d, "email")
	if _, err := d.db.ExecContext(bg, `CREATE TABLE calendar_future_outbox (account_id TEXT NOT NULL, message_id TEXT NOT NULL, note TEXT NOT NULL, PRIMARY KEY(account_id,message_id))`); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{"m1", "m2"} {
		if _, err := d.db.ExecContext(bg, `INSERT INTO calendar_future_outbox VALUES(?,?,'x')`, testAccount.String(), m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.db.ExecContext(bg, `UPDATE calendar_store_meta SET value=? WHERE key='ops_tables'`, opsTableList([]string{"calendar_future_outbox"})); err != nil {
		t.Fatal(err)
	}
	stop, _ := failCarryOvers(t, nil, errInjected)
	d = reopenWriter(t, d, dir, true, "epoch-2")
	if err := d.ForgetMessages(bg, testAccount, []string{"m1"}); err != nil {
		t.Fatal(err)
	}
	stop()
	d = reopenWriter(t, d, dir, false, "epoch-2")
	var got []string
	rows, err := d.db.QueryContext(bg, `SELECT message_id FROM calendar_future_outbox ORDER BY message_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var m string
		_ = rows.Scan(&m)
		got = append(got, m)
	}
	rows.Close()
	if strings.Join(got, ",") != "m2" {
		t.Fatalf("outbox after carry-over = %v, want m2", got)
	}
	if conns, _ := d.Connections(bg, testAccount); len(conns) != 1 {
		t.Fatalf("the account's connection lost: %+v", conns)
	}
}

// Without a waiting file nothing is recorded: a later reset copies what the file still has.
func TestErasuresAreRecordedOnlyWhileAFileWaits(t *testing.T) {
	d, _ := openTestWriter(t, Options{})
	seedConnection(t, d, "email")
	if err := d.EraseAccount(bg, otherAcct, "device-a"); err != nil {
		t.Fatal(err)
	}
	if err := d.ForgetMessages(bg, testAccount, []string{"m1"}); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = d.db.QueryRowContext(bg, `SELECT count(*) FROM `+erasuresTable).Scan(&n)
	if n != 0 {
		t.Fatalf("erasures recorded with no file waiting: %d", n)
	}
}

// S2: an aside file whose copy keeps failing is given up after maxCarryOverAttempts opens, kept, and reported.
func TestUnreadableAsideIsGivenUpAfterBoundedAttempts(t *testing.T) {
	requireSQLite(t)
	dir := t.TempDir()
	path := filepath.Join(dir, store.CalendarFileName)
	if err := os.WriteFile(path, []byte(strings.Repeat("not a database ", 512)), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := Open(bg, dir, store.Writer, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	// A cancelled carry-over doesn't count.
	stop, _ := failCarryOvers(t, nil, context.Canceled)
	d = reopenWriter(t, d, dir, false, testEpoch)
	stop()
	for open := 2; open <= maxCarryOverAttempts; open++ {
		if pending, carryErr := d.CarryOverPending(); !pending || carryErr == nil {
			t.Fatalf("open %d: pending %v err %v", open-1, pending, carryErr)
		}
		if failed, failedErr := d.CarryOverFailed(); failed != "" || failedErr != nil {
			t.Fatalf("open %d: given up early: %q %v", open-1, failed, failedErr)
		}
		d = reopenWriter(t, d, dir, false, testEpoch)
	}
	failed, failedErr := d.CarryOverFailed()
	if failed == "" || failedErr == nil || !strings.Contains(failed, ".failed-") {
		t.Fatalf("after %d attempts: %q %v", maxCarryOverAttempts, failed, failedErr)
	}
	if _, err := os.Stat(failed); err != nil {
		t.Fatalf("kept file: %v", err)
	}
	if pending, _ := d.CarryOverPending(); pending {
		t.Fatal("still pending after giving up")
	}
	// Never tried again, and still reported on later opens.
	_, calls := failCarryOvers(t, nil, nil)
	d = reopenWriter(t, d, dir, false, testEpoch)
	if calls.Load() != 0 {
		t.Fatalf("a given-up file was tried again (%d)", calls.Load())
	}
	if again, againErr := d.CarryOverFailed(); again != failed || againErr == nil {
		t.Fatalf("reopen reports %q %v", again, againErr)
	}
	seedConnection(t, d, "email") // the store works
}

// S3: an open whose context ended before it read the file keeps the file.
func TestCancelledOpenKeepsTheFile(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	cancel()
	if got, err := Open(ctx, dir, store.Writer, Options{Epoch: testEpoch}); err == nil {
		_ = got.Close()
		t.Fatal("a cancelled open succeeded")
	}
	if asides, _ := AsideFiles(filepath.Join(dir, store.CalendarFileName)); len(asides) != 0 {
		t.Fatalf("a cancelled open moved the file aside: %v", asides)
	}
	d, err := Open(bg, dir, store.Writer, Options{Epoch: testEpoch})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if d.WasReset() {
		t.Fatal("reopen after a cancelled open is a reset")
	}
	if _, err := d.Operation(bg, testAccount, "uncertain"); err != nil {
		t.Fatalf("journal lost: %v", err)
	}
}

// A file of durable version 1 gains version 2's tables in place.
func TestDurableVersionOneMigrates(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedConnection(t, d, "email")
	for _, statement := range []string{`DROP TABLE ` + erasuresTable, `DROP TABLE calendar_carry_over_failures`, `UPDATE calendar_store_meta SET value='1' WHERE key='ops_version'`} {
		if _, err := d.db.ExecContext(bg, statement); err != nil {
			t.Fatal(err)
		}
	}
	d = reopenWriter(t, d, dir, false, testEpoch)
	if d.WasReset() {
		t.Fatal("a durable migration reset the file")
	}
	m, _, _ := readMeta(bg, d.db)
	if m.opsVersion != CalendarOpsSchemaVersion {
		t.Fatalf("ops version %d", m.opsVersion)
	}
	if _, err := d.db.ExecContext(bg, `SELECT count(*) FROM `+erasuresTable+`, calendar_carry_over_failures`); err != nil {
		t.Fatal(err)
	}
	if conns, _ := d.Connections(bg, testAccount); len(conns) != 1 {
		t.Fatalf("connections = %+v", conns)
	}
}
