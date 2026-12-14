package ffi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// core-calendar.sqlite for the calendar engines (phase 7 plan, decision 6; P7-n1 is the first engine to read it).
// One handle per core, shared by every engine (the file has one writer, calendarsqlite's writer lock): the writer
// core opens the writer on first use, under the mail file's epoch; a reader core opens it read-only, refcounted as
// the mail reads are (readHandle), and retires it when the mail reads move to a new file (Reopen). This file also
// registers the store's CalendarLifecycle: ResetStore closes the writer and, when one was open, reopens it under the
// new epoch with the durable tables carried over (OpenWriterReset); reset at open does the same for an existing file
// before any calendar loop starts.
//
// The device engine (P7-e1, calendar_direct.go) follows the file: Reset first quiesces it (decision 6: its worker
// stops claiming and the steps in flight get at most 15 s to reach a durable state; past that calendar_busy, unless
// force, which leaves them to the carry-over as uncertain) and detaches it before the close; finish attaches the new
// file, whose WasReset keeps the worker paused until every connection resynced (P7-s1's F1). The Mail port and
// SecretsRetired are the engine's (calendarOptions).

// calendarFile is one core's core-calendar.sqlite.
type calendarFile struct {
	mu sync.Mutex
	// resetting: between a ResetStore's Reset and its finish, nothing opens the file.
	resetting bool
	closed    bool
	writer    *calendarsqlite.DB
	reader    *calendarReadHandle
}

// calendarReadHandle counts the reads on a reader core's handle (readHandle's rule for the calendar file).
type calendarReadHandle struct {
	db      *calendarsqlite.DB
	users   int
	retired bool
}

func (h *calendarReadHandle) retire() {
	h.retired = true
	if h.users == 0 {
		_ = h.db.Close()
	}
}

var coreCalendarFiles sync.Map // *core → *calendarFile

func (c *core) calendarFile() *calendarFile {
	value, _ := coreCalendarFiles.LoadOrStore(c, &calendarFile{})
	return value.(*calendarFile)
}

// errCalendarResetting answers a calendar read or write during ResetStore's swap.
var errCalendarResetting = unavailableProblem("the calendar store is being reset")

// calendarOptions are the calendar store's options for the mail file of epoch.
func (c *core) calendarOptions(epoch string) calendarsqlite.Options {
	return calendarsqlite.Options{Epoch: epoch, NodeScope: c.calendarNodeScope,
		NodeIntentHeir: func(ctx context.Context, account string) (string, error) {
			return c.nodeCalendarHeirResult(ctx, account, true)
		},
		NodeIntentsMoved: func(account string, operations []string) {
			c.emitCalendarChanged(account, api.CalendarChangedScopeReceipts, operations)
			c.nodeCalendarLoop().nudge.Notify()
		}, Now: c.nodeLaneOptions().Clock.Now, Mail: directCalendarMailPort{c}, SecretsRetired: c.directSecretsRetired}
}

// mailEpoch is the mail file's epoch, read through the read-only connections (no swap lock: a call already holds it).
func (c *core) mailEpoch(ctx context.Context) (string, error) {
	db, release, err := c.readStore(ctx)
	if err != nil {
		return "", err
	}
	defer release()
	return db.Epoch(), nil
}

// calendarStore is the calendar file for one operation and the release the caller calls once done: the writer
// (opened on first use) on a writer core, a refcounted read-only handle on a reader.
func (c *core) calendarStore(ctx context.Context) (*calendarsqlite.DB, func(), error) {
	if c.closing() {
		// Close took the file away (calendarStoreLifecycle.Close): a pass still running must not make a new one, whose
		// writer nobody would close.
		return nil, nil, errClosedCore
	}
	f := c.calendarFile()
	if c.config.Role == api.CoreRoleWriter {
		f.mu.Lock()
		if f.writer != nil {
			db := f.writer
			f.mu.Unlock()
			return db, func() {}, nil
		}
		f.mu.Unlock()
		epoch, err := c.mailEpoch(ctx)
		if err != nil {
			return nil, nil, err
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case f.closed || c.closing(): // closing: the file may be one made after Close took the core's away
			return nil, nil, errClosedCore
		case f.resetting:
			return nil, nil, errCalendarResetting
		case f.writer != nil:
			return f.writer, func() {}, nil
		}
		db, err := calendarsqlite.Open(ctx, c.config.DataDir, store.Writer, c.calendarOptions(epoch))
		if err != nil {
			return nil, nil, err
		}
		// Bind legacy unscoped rows before a source can be removed.
		mail, done, bindErr := c.readStore(ctx)
		if bindErr == nil {
			var accounts []sqlite.NodeAccountStatus
			accounts, bindErr = mail.NodeAccountStatuses(ctx)
			done()
			if bindErr == nil {
				for _, a := range accounts {
					if bindErr = db.BindNodeIntentScope(ctx, a.AccountID, a.NodeID); bindErr != nil {
						break
					}
				}
			}
		}
		if bindErr != nil {
			_ = db.Close()
			return nil, nil, bindErr
		}
		f.writer = db
		return db, func() {}, nil
	}
	f.mu.Lock()
	if h := f.reader; h != nil {
		h.users++
		f.mu.Unlock()
		return h.db, f.readRelease(h), nil
	}
	f.mu.Unlock()
	epoch, err := c.mailEpoch(ctx)
	if err != nil {
		return nil, nil, err
	}
	db, err := calendarsqlite.Open(ctx, c.config.DataDir, store.Reader, c.calendarOptions(epoch))
	if err != nil {
		var mismatch *store.SchemaMismatchError
		var epochErr *calendarsqlite.EpochMismatchError
		if errors.As(err, &mismatch) || errors.As(err, &epochErr) {
			// The writer hasn't made (or followed) the file yet: nothing is cached.
			return nil, nil, unavailableProblem("the calendar store isn't there yet: " + err.Error())
		}
		return nil, nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed || c.closing() {
		_ = db.Close()
		return nil, nil, errClosedCore
	}
	if f.reader != nil { // another read opened it meanwhile
		_ = db.Close()
	} else {
		f.reader = &calendarReadHandle{db: db}
	}
	h := f.reader
	h.users++
	return h.db, f.readRelease(h), nil
}

func (f *calendarFile) readRelease(h *calendarReadHandle) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			h.users--
			if h.retired && h.users == 0 {
				_ = h.db.Close()
			}
		})
	}
}

// calendarStoreLifecycle is CalendarLifecycle over calendarFile.
type calendarStoreLifecycle struct{ c *core }

var _ CalendarLifecycle = calendarStoreLifecycle{}

func (l calendarStoreLifecycle) Reset(ctx context.Context, force bool) (func(epoch string), error) {
	// The device engine first: its bounded wait, before anything changes (calendar_busy changes nothing).
	if err := l.c.quiesceDirect(ctx, force); err != nil {
		return nil, err
	}
	f := l.c.calendarFile()
	f.mu.Lock()
	f.resetting = true
	writer := f.writer
	f.writer = nil
	f.mu.Unlock()
	if writer != nil {
		if err := writer.Close(); err != nil {
			l.c.log(api.LogEventLevelWarning, "ResetStore: closing the calendar store: "+err.Error(), "")
		}
	}
	return func(epoch string) {
		restart := false
		defer func() {
			f.mu.Lock()
			f.resetting = false
			f.mu.Unlock()
			if restart {
				// The mail reset failed: the kept file opens again, and the device engine with it.
				l.c.startDirectCalendar(l.c.directCalendar().outbox.Load())
			}
		}()
		if epoch == "" || l.c.config.Role != api.CoreRoleWriter {
			restart = writer != nil && l.c.config.Role == api.CoreRoleWriter
			return
		}
		if writer == nil {
			// Nothing had the file open: the next use opens it, and a file of the old epoch is recreated then with its
			// durable tables carried over (calendarsqlite.Open). ResetStore doesn't pay for a calendar nobody uses.
			return
		}
		db, err := calendarsqlite.OpenWriterReset(context.WithoutCancel(ctx), l.c.config.DataDir, l.c.calendarOptions(epoch))
		if err != nil {
			l.c.log(api.LogEventLevelWarning, "ResetStore: the calendar store: "+err.Error(), "")
			return
		}
		f.mu.Lock()
		if f.closed {
			f.mu.Unlock()
			_ = db.Close()
			return
		}
		f.writer = db
		f.mu.Unlock()
		l.c.reattachDirect(db)
	}, nil
}

// ResetAtOpen follows Config.resetStore (or a writer open that started the mail file over): a calendar file that
// exists is recreated under the new epoch with its durable tables carried over; none is left to the first use.
func (l calendarStoreLifecycle) ResetAtOpen(ctx context.Context, epoch string) error {
	if l.c.config.Role != api.CoreRoleWriter {
		return nil
	}
	if _, err := os.Stat(filepath.Join(l.c.config.DataDir, store.CalendarFileName)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	l.c.detachDirect()
	f := l.c.calendarFile()
	f.mu.Lock()
	if f.writer != nil {
		_ = f.writer.Close()
		f.writer = nil
	}
	db, err := calendarsqlite.OpenWriterReset(ctx, l.c.config.DataDir, l.c.calendarOptions(epoch))
	if err != nil {
		f.mu.Unlock()
		return err
	}
	f.writer = db
	f.mu.Unlock()
	l.c.reattachDirect(db)
	return nil
}

// Reopen retires a reader's handle (it closes once its last read ends); the next read opens the current file.
func (l calendarStoreLifecycle) Reopen() {
	value, ok := coreCalendarFiles.Load(l.c)
	if !ok {
		return
	}
	f := value.(*calendarFile)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reader != nil {
		f.reader.retire()
		f.reader = nil
	}
}

func (l calendarStoreLifecycle) Close() {
	value, ok := coreCalendarFiles.LoadAndDelete(l.c)
	if !ok {
		return
	}
	f := value.(*calendarFile)
	f.mu.Lock()
	f.closed = true
	writer := f.writer
	if f.reader != nil {
		f.reader.retire()
	}
	f.writer, f.reader = nil, nil
	f.mu.Unlock()
	if writer != nil {
		_ = writer.Close()
	}
}

func init() {
	registerCalendarLifecycle(func(c *core) CalendarLifecycle { return calendarStoreLifecycle{c} })
}
