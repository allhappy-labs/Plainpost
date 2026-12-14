package sqlite

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"runtime"

	"github.com/allhappy-labs/plainpost/services/core/policy/threading"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"

	sqlite3 "github.com/mattn/go-sqlite3"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
)

// driverName is the driver every store connection opens through: mattn's, with the SQL functions the Swift app
// registers on its connections (`SQLiteMailStore.prepareDatabase`) that the store's queries call.
const driverName = "plainpost_core_sqlite3"

// readerDriverName is the read-only connections' driver: the same functions, and the readers' memory map.
const readerDriverName = "plainpost_core_sqlite3_reader"

const (
	// journalSizeLimit is the writer's journal_size_limit (ST-11). The WAL file grows to the largest
	// transaction it ever held and SQLite never shrinks it by itself: after one big sync page or purge it
	// stayed that size on disk for as long as the app ran. With the limit, a checkpoint that resets the WAL
	// truncates it back to this.
	journalSizeLimit = 32 << 20
	// readerMmapSize is the readers' mmap_size on the Mac (ST-7): a list or search that reads many pages
	// takes them from the page cache without a read call and a copy each. Not on the iPhone, where an
	// extension's address space is small and each reader connection would map this much of it.
	readerMmapSize = 256 << 20
	// readerIdleConns is how many idle reader connections the pool keeps (database/sql's default is 2, so
	// a burst of concurrent reads opened and closed connections, each paying its open and its page cache).
	readerIdleConns = 8
)

func init() {
	sql.Register(driverName, &sqlite3.SQLiteDriver{ConnectHook: func(conn *sqlite3.SQLiteConn) error {
		if err := registerFunctions(conn); err != nil {
			return err
		}
		return connExec(conn, fmt.Sprintf("PRAGMA journal_size_limit = %d", journalSizeLimit))
	}})
	sql.Register(readerDriverName, &sqlite3.SQLiteDriver{ConnectHook: func(conn *sqlite3.SQLiteConn) error {
		if err := registerFunctions(conn); err != nil {
			return err
		}
		if !readersMapMemory {
			return nil
		}
		return connExec(conn, fmt.Sprintf("PRAGMA mmap_size = %d", readerMmapSize))
	}})
}

// connExec runs one statement on a connection being opened. The driver's connection is asked for its Exec through
// an interface: the cgo-free stub of the driver (the Node's build, which never opens a store) has no such method,
// and must still compile.
func connExec(conn *sqlite3.SQLiteConn, statement string) error {
	execer, ok := any(conn).(interface {
		Exec(query string, args []driver.Value) (driver.Result, error)
	})
	if !ok {
		return nil
	}
	_, err := execer.Exec(statement, nil)
	return err
}

// readersMapMemory is whether reader connections memory-map the file: the Mac, and the other desktop and
// server platforms the core's tests run on.
var readersMapMemory = runtime.GOOS != "ios" && runtime.GOOS != "android"

func registerFunctions(conn *sqlite3.SQLiteConn) error {
	if err := conn.RegisterFunc("plainpost_normalized_subject", sqlNormalizedSubject, true); err != nil {
		return err
	}
	if err := conn.RegisterFunc("plainpost_subject_matches", sqlSubjectMatches, true); err != nil {
		return err
	}
	// The core's own (R5): MessageOwners matches many legacy subjects in one pass over the messages.
	if err := conn.RegisterFunc("plainpost_subject_match_key", sqlSubjectMatchKey, true); err != nil {
		return err
	}
	// The Muted list's match (P5-r2): the same normalization the Mute rule wrote.
	if err := conn.RegisterFunc("plainpost_normalized_message_id", sqlNormalizedMessageID, true); err != nil {
		return err
	}
	return conn.RegisterFunc("plainpost_mailbox_is_trash_or_junk", sqlMailboxIsTrashOrJunk, true)
}

// sqlNormalizedMessageID is Swift's `plainpost_normalized_message_id` (MailRule.normalizedMessageID): NULL stays NULL.
func sqlNormalizedMessageID(id any) any {
	text, ok := sqlText(id)
	if !ok {
		return nil
	}
	return triage.NormalizedMessageID(text)
}

// sqlMailboxIsTrashOrJunk is Swift's `plainpost_mailbox_is_trash_or_junk(path, specialUse, accountHasMarkedTrash)`
// (MailMailboxFilter.isTrashOrJunk): a NULL path is neither, a NULL special use is none.
func sqlMailboxIsTrashOrJunk(path, specialUse, markedTrash any) bool {
	p, ok := sqlText(path)
	if !ok {
		return false
	}
	use, _ := sqlText(specialUse)
	marked := false
	switch v := markedTrash.(type) {
	case int64:
		marked = v != 0
	case float64:
		marked = v != 0
	case bool:
		marked = v
	}
	return IsTrashOrJunk(p, use, marked)
}

// sqlNormalizedSubject is Swift's `plainpost_normalized_subject`: NULL stays NULL.
func sqlNormalizedSubject(subject any) any {
	text, ok := sqlText(subject)
	if !ok {
		return nil
	}
	return normalizedSubject(text)
}

// sqlSubjectMatches is Swift's `plainpost_subject_matches`: Swift compares Strings by canonical equivalence, so
// both sides compare in NFC.
func sqlSubjectMatches(subject, normalized any) bool {
	s, ok1 := sqlText(subject)
	n, ok2 := sqlText(normalized)
	if !ok1 || !ok2 {
		return false
	}
	return norm.NFC.String(normalizedSubject(s)) == norm.NFC.String(n)
}

// sqlSubjectMatchKey is what plainpost_subject_matches compares a subject by: plainpost_subject_matches(subject, n)
// is plainpost_subject_match_key(subject) = NFC(n). NULL stays NULL.
func sqlSubjectMatchKey(subject any) any {
	s, ok := sqlText(subject)
	if !ok {
		return nil
	}
	return norm.NFC.String(normalizedSubject(s))
}

// sqlText is GRDB's `String.fromDatabaseValue`: text (or a blob of UTF-8), not NULL or a number.
func sqlText(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case []byte:
		return string(v), true
	default:
		return "", false
	}
}

// lowercased is Swift's `lowercased()` (full Unicode case mapping). A Caser keeps state, so each call gets one.
func lowercased(text string) string { return cases.Lower(language.Und).String(text) }

// normalizedSubject is the vector-pinned MailThreading.normalizedSubject (threading-v1, message-identity-v1).
func normalizedSubject(subject string) string { return threading.NormalizedSubject(subject) }
