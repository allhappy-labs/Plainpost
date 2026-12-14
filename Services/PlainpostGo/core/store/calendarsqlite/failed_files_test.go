package calendarsqlite

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// giveUpCarryOver leaves d's durable rows in a kept core-calendar.sqlite.failed-<ts> (a reset whose carry-over fails
// maxCarryOverAttempts times) and answers the reopened writer and the kept file.
func giveUpCarryOver(t *testing.T, d *DB, dir string) (*DB, string) {
	t.Helper()
	stop, _ := failCarryOvers(t, nil, errInjected)
	d = reopenWriter(t, d, dir, true, "epoch-2")
	for range maxCarryOverAttempts - 1 {
		d = reopenWriter(t, d, dir, false, "epoch-2")
	}
	stop()
	kept, _ := d.CarryOverFailed()
	if kept == "" {
		t.Fatal("the carry-over wasn't given up")
	}
	return d, kept
}

// keptAccountRows counts an account's rows in a kept file's tables with an account_id.
func keptAccountRows(t *testing.T, kept string, account identity.AccountID) int {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+kept+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tables, err := accountTables(bg, db)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, table := range tables {
		var c int
		if err := db.QueryRowContext(bg, `SELECT count(*) FROM "`+table+`" WHERE account_id=?`, account.String()).Scan(&c); err != nil {
			t.Fatal(err)
		}
		n += c
	}
	return n
}

// keptCalDAV counts an account's CalDAV connections in a kept file.
func keptCalDAV(t *testing.T, kept string, account identity.AccountID) int {
	t.Helper()
	db, err := sql.Open("sqlite3", "file:"+kept+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRowContext(bg, `SELECT count(*) FROM calendar_connections WHERE account_id=? AND provider_kind='caldav'`, account.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// R7: a deleted account's rows don't live on in a kept file, and its CalDAV connections there are retired (their
// passwords are deleted by the engine like main's); another account's rows stay for support.
func TestEraseAccountReachesAKeptFile(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	seedOtherAccount(t, d)
	d, kept := giveUpCarryOver(t, d, dir)
	if keptAccountRows(t, kept, testAccount) == 0 {
		t.Fatal("the kept file holds none of the account's rows")
	}
	caldav := keptCalDAV(t, kept, testAccount)
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	if n := keptAccountRows(t, kept, testAccount); n != 0 {
		t.Fatalf("%d rows of the erased account live on in the kept file", n)
	}
	if n := keptAccountRows(t, kept, otherAcct); n == 0 {
		t.Fatal("another account's rows were erased from the kept file")
	}
	retired, err := d.RetiredSecrets(bg, 10)
	if err != nil || caldav == 0 || len(retired) != caldav || retired[0].DeviceAccount != "device-a" || retired[0].Connection != connID {
		t.Fatalf("retired %+v %v, want the kept file's %d CalDAV connections", retired, err, caldav)
	}
	if n, err := d.FailedFileErasures(bg); err != nil || n != 0 {
		t.Fatalf("pending erasures %d %v", n, err)
	}
}

// A kept file the sweep can't read keeps the erasure recorded (reported, so the host can say so) and the next open
// that can read it finishes it.
func TestEraseAccountInAnUnreadableKeptFileIsRetried(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	d, kept := giveUpCarryOver(t, d, dir)
	caldav := keptCalDAV(t, kept, testAccount)
	if err := os.Chmod(kept, 0); err != nil {
		t.Fatal(err)
	}
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatalf("the erase failed on an unreadable kept file: %v", err)
	}
	if n, _ := d.FailedFileErasures(bg); n != 1 {
		t.Fatalf("pending erasures %d, want the account's", n)
	}
	d = reopenWriter(t, d, dir, false, "epoch-2")
	if n, _ := d.FailedFileErasures(bg); n != 1 {
		t.Fatalf("pending erasures after a reopen %d", n)
	}
	if err := os.Chmod(kept, 0o600); err != nil {
		t.Fatal(err)
	}
	d = reopenWriter(t, d, dir, false, "epoch-2")
	if n, _ := d.FailedFileErasures(bg); n != 0 {
		t.Fatalf("pending erasures once readable %d", n)
	}
	if n := keptAccountRows(t, kept, testAccount); n != 0 {
		t.Fatalf("%d rows left", n)
	}
	if retired, _ := d.RetiredSecrets(bg, 10); len(retired) != caldav {
		t.Fatalf("retired %+v", retired)
	}
}

// waitAside resets d with its carry-over failing once, so its durable rows wait aside (core-calendar.sqlite.reset-<ts>),
// and answers the reopened writer (the injected failure still on until stop) and the waiting file.
func waitAside(t *testing.T, d *DB, dir string) (*DB, string, func()) {
	t.Helper()
	stop, _ := failCarryOvers(t, nil, errInjected)
	d = reopenWriter(t, d, dir, true, "epoch-2")
	asides, err := AsideFiles(d.Path())
	if err != nil || len(asides) != 1 {
		t.Fatalf("waiting files %v %v", asides, err)
	}
	return d, asides[0], stop
}

// R7 review B1: an account erased while its rows wait aside doesn't live on in the file once its carry-over gives up,
// and the CalDAV connections of the waiting file are retired.
func TestEraseAccountWhileWaitingThenGiveUp(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	seedOtherAccount(t, d)
	d, aside, stop := waitAside(t, d, dir)
	caldav := keptCalDAV(t, aside, testAccount)
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	for range maxCarryOverAttempts - 1 {
		d = reopenWriter(t, d, dir, false, "epoch-2")
	}
	stop()
	kept, _ := d.CarryOverFailed()
	if kept == "" {
		t.Fatal("the carry-over wasn't given up")
	}
	n, _ := d.FailedFileErasures(bg)
	retired, _ := d.RetiredSecrets(bg, 10)
	if rows, c := keptAccountRows(t, kept, testAccount), keptCalDAV(t, kept, testAccount); rows != 0 || c != 0 || caldav == 0 || len(retired) != caldav {
		t.Fatalf("kept rows of erased account=%d caldav=%d pendingErasures=%d retired=%d (want 0 0 0 %d)", rows, c, n, len(retired), caldav)
	}
	if keptAccountRows(t, kept, otherAcct) == 0 {
		t.Fatal("another account's rows were erased from the kept file")
	}
}

// R7 review B1: an account erased while its rows wait aside has the waiting file's CalDAV connections retired when the
// carry-over later succeeds (the copy skips the account's rows, so nothing else names those passwords).
func TestEraseAccountWhileWaitingThenCarryOver(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	seedOtherAccount(t, d)
	d, aside, stop := waitAside(t, d, dir)
	caldav := keptCalDAV(t, aside, testAccount)
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	stop()
	d = reopenWriter(t, d, dir, false, "epoch-2")
	if pending, err := d.CarryOverPending(); pending || err != nil {
		t.Fatalf("carry-over pending %v %v", pending, err)
	}
	retired, _ := d.RetiredSecrets(bg, 10)
	if caldav == 0 || len(retired) != caldav || retired[0].DeviceAccount != "device-a" {
		t.Fatalf("retired %+v, want the waiting file's %d CalDAV connections", retired, caldav)
	}
	if rows := accountRows(t, d, testAccount); len(rows) != 0 {
		t.Fatalf("the erased account came back: %v", rows)
	}
	if rows := accountRows(t, d, otherAcct); len(rows) == 0 {
		t.Fatal("another account's rows didn't come over")
	}
	if n, _ := d.FailedFileErasures(bg); n != 0 {
		t.Fatalf("pending erasures %d", n)
	}
}

// R7 review S3: a kept file another process holds locked doesn't stall the calendar writer: the sweep gives up on it
// quickly, keeps the record and finishes once the lock is gone.
func TestEraseAccountWithALockedKeptFileDoesNotStall(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	d, kept := giveUpCarryOver(t, d, dir)
	caldav := keptCalDAV(t, kept, testAccount)
	locker, err := sql.Open("sqlite3", "file:"+kept+"?_busy_timeout=100")
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Close()
	lockConn, err := locker.Conn(bg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockConn.ExecContext(bg, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	if _, err := lockConn.ExecContext(bg, `DELETE FROM calendar_store_meta WHERE key='no-such-key'`); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > BusyTimeout/2 {
		t.Fatalf("EraseAccount took %v behind a locked kept file", elapsed)
	}
	if n, _ := d.FailedFileErasures(bg); n != 1 {
		t.Fatalf("pending erasures %d, want the account's", n)
	}
	_, _ = lockConn.ExecContext(bg, `ROLLBACK`)
	_ = lockConn.Close()
	d = reopenWriter(t, d, dir, false, "epoch-2")
	if n, _ := d.FailedFileErasures(bg); n != 0 {
		t.Fatalf("pending erasures once unlocked %d", n)
	}
	if n := keptAccountRows(t, kept, testAccount); n != 0 {
		t.Fatalf("%d rows left", n)
	}
	if retired, _ := d.RetiredSecrets(bg, 10); len(retired) != caldav {
		t.Fatalf("retired %+v", retired)
	}
}

// blockSweep makes every sweep of a file fail at step until the returned func runs.
func blockSweep(t *testing.T, step string) func() {
	t.Helper()
	sweepFault = func(_, s string) error {
		if s == step {
			return errInjected
		}
		return nil
	}
	stop := func() { sweepFault = nil }
	t.Cleanup(stop)
	return stop
}

// B1: a waiting file the sweep never reached gives up: the erasures recorded for it follow it to its kept name.
func TestEraseAccountWhileWaitingUnsweptThenGiveUp(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	d, aside, stop := waitAside(t, d, dir)
	caldav := keptCalDAV(t, aside, testAccount)
	unblock := blockSweep(t, "read")
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	for range maxCarryOverAttempts - 1 {
		d = reopenWriter(t, d, dir, false, "epoch-2")
	}
	stop()
	kept, _ := d.CarryOverFailed()
	if n, _ := d.FailedFileErasures(bg); kept == "" || n != 1 {
		t.Fatalf("kept %q, pending erasures %d", kept, n)
	}
	unblock()
	d = reopenWriter(t, d, dir, false, "epoch-2")
	if n := keptAccountRows(t, kept, testAccount); n != 0 {
		t.Fatalf("%d rows of the erased account live on in the kept file", n)
	}
	if retired, _ := d.RetiredSecrets(bg, 10); caldav == 0 || len(retired) != caldav {
		t.Fatalf("retired %+v", retired)
	}
	if n, _ := d.FailedFileErasures(bg); n != 0 {
		t.Fatalf("pending erasures %d", n)
	}
}

// B1: a crash between a give-up's rename and the move of its records: the sweep finds the kept file by its name.
func TestFailedFileErasuresFollowARenameTheCrashInterrupted(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	d, aside, stop := waitAside(t, d, dir)
	unblock := blockSweep(t, "read")
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	stop()
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(dir, d.keptNameOf(filepath.Base(aside)))
	if err := os.Rename(aside, kept); err != nil {
		t.Fatal(err)
	}
	unblock()
	d, err := Open(bg, dir, store.Writer, Options{Epoch: "epoch-2"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if n := keptAccountRows(t, kept, testAccount); n != 0 {
		t.Fatalf("%d rows of the erased account live on in the kept file", n)
	}
	if retired, _ := d.RetiredSecrets(bg, 10); len(retired) == 0 {
		t.Fatal("no secret retired")
	}
	if n, _ := d.FailedFileErasures(bg); n != 0 {
		t.Fatalf("pending erasures %d", n)
	}
}

// B1: a waiting file the sweep never reached carries over: the copy retires the skipped CalDAV connections itself.
func TestEraseAccountWhileWaitingUnsweptThenCarryOver(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	d, aside, stop := waitAside(t, d, dir)
	caldav := keptCalDAV(t, aside, testAccount)
	blockSweep(t, "read")
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	stop()
	d = reopenWriter(t, d, dir, false, "epoch-2")
	if pending, err := d.CarryOverPending(); pending || err != nil {
		t.Fatalf("carry-over pending %v %v", pending, err)
	}
	if retired, _ := d.RetiredSecrets(bg, 10); caldav == 0 || len(retired) != caldav {
		t.Fatalf("retired %+v, want %d", retired, caldav)
	}
	if rows := accountRows(t, d, testAccount); len(rows) != 0 {
		t.Fatalf("the erased account came back: %v", rows)
	}
	if n, _ := d.FailedFileErasures(bg); n != 0 {
		t.Fatalf("pending erasures %d", n)
	}
}

// S1: the sweep's steps are separate and safe to repeat: secrets retired before the rows go stay retired (once) when
// the rows' deletion fails, and the next sweep finishes.
func TestFailedFileSweepStepsRepeat(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	d, kept := giveUpCarryOver(t, d, dir)
	caldav := keptCalDAV(t, kept, testAccount)
	unblock := blockSweep(t, "delete")
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	if retired, _ := d.RetiredSecrets(bg, 10); caldav == 0 || len(retired) != caldav {
		t.Fatalf("retired before the rows go %+v, want %d", retired, caldav)
	}
	if n, _ := d.FailedFileErasures(bg); n != 1 || keptCalDAV(t, kept, testAccount) != caldav {
		t.Fatalf("pending %d, kept CalDAV %d", n, keptCalDAV(t, kept, testAccount))
	}
	d = reopenWriter(t, d, dir, false, "epoch-2")
	unblock()
	d = reopenWriter(t, d, dir, false, "epoch-2")
	if n := keptAccountRows(t, kept, testAccount); n != 0 {
		t.Fatalf("%d rows left", n)
	}
	if retired, _ := d.RetiredSecrets(bg, 10); len(retired) != caldav {
		t.Fatalf("retired %+v", retired)
	}
	if n, _ := d.FailedFileErasures(bg); n != 0 {
		t.Fatalf("pending erasures %d", n)
	}
}

// lostRename files the erasure records of a waiting file under its kept name while the file stays waiting: a give-up
// whose rename power loss undid while the records' move (synchronous=NORMAL) survived.
func lostRename(t *testing.T, d *DB, aside string) {
	t.Helper()
	if err := d.moveFailedFileErasures(bg, filepath.Base(aside), d.keptNameOf(filepath.Base(aside))); err != nil {
		t.Fatal(err)
	}
	if _, err := d.db.ExecContext(bg, `DELETE FROM calendar_carry_over_failures`); err != nil {
		t.Fatal(err)
	}
}

// R7 round-2 S1: a lost rename, then a carry-over that succeeds: the copy retires the erased account's CalDAV
// connections recorded under the kept name, rather than dropping the records and orphaning the passwords.
func TestEraseAccountLostRenameThenCarryOver(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	d, aside, stop := waitAside(t, d, dir)
	caldav := keptCalDAV(t, aside, testAccount)
	unblock := blockSweep(t, "read")
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	lostRename(t, d, aside)
	stop()
	unblock()
	d = reopenWriter(t, d, dir, false, "epoch-2")
	if pending, err := d.CarryOverPending(); pending || err != nil {
		t.Fatalf("carry-over pending %v %v", pending, err)
	}
	if retired, _ := d.RetiredSecrets(bg, 10); caldav == 0 || len(retired) != caldav {
		t.Fatalf("orphaned: retired %d of %d", len(retired), caldav)
	}
	if rows := accountRows(t, d, testAccount); len(rows) != 0 {
		t.Fatalf("the erased account came back: %v", rows)
	}
	if n, _ := d.FailedFileErasures(bg); n != 0 {
		t.Fatalf("pending erasures %d", n)
	}
}

// R7 round-2 S1: a lost rename, then a carry-over that fails again: the sweep finds the file under its waiting name
// (its records go back to it) rather than dropping them for a kept file that isn't there.
func TestEraseAccountLostRenameThenSweep(t *testing.T) {
	d, dir := openTestWriter(t, Options{})
	seedJournal(t, d)
	d, aside, stop := waitAside(t, d, dir)
	caldav := keptCalDAV(t, aside, testAccount)
	unblock := blockSweep(t, "read")
	if err := d.EraseAccount(bg, testAccount, "device-a"); err != nil {
		t.Fatal(err)
	}
	lostRename(t, d, aside)
	unblock()
	d = reopenWriter(t, d, dir, false, "epoch-2")
	stop()
	if pending, _ := d.CarryOverPending(); !pending {
		t.Fatal("the file didn't wait")
	}
	if n := keptAccountRows(t, aside, testAccount); n != 0 {
		t.Fatalf("%d rows of the erased account live on in the waiting file", n)
	}
	if retired, _ := d.RetiredSecrets(bg, 10); caldav == 0 || len(retired) != caldav {
		t.Fatalf("orphaned: retired %d of %d", len(retired), caldav)
	}
	if n, _ := d.FailedFileErasures(bg); n != 0 {
		t.Fatalf("pending erasures %d", n)
	}
}
