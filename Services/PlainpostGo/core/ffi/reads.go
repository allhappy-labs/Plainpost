package ffi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The store's read calls (phase 4 plan, "InboxProjectionSource in phase 4"; P4-e1): MailboxPage, MailboxCount,
// UnreadCounts, FolderUnreadCounts, ThreadDetail, MessageAccount, ReadThread, MessageAttachments, Mailboxes,
// MailSources and ChangesSince over core/store/sqlite's queries (store.Reads), plus TrimChanges on the writer.
// Each kind registers itself from its domain's file (reads_<domain>.go, P5-r0a): this file is the dispatch.
//
// Reads never touch the network, so they're `call`-able, on a reader or a writer. Both read through read-only
// connections (readStore): a writer's own store has a single connection, so a read there would wait for every
// sync commit. A reader whose file doesn't exist yet opens it on a later read (the Mac app before its service's
// writer ran), and one whose file the writer started over (StoreReset, decision 11) reopens it.

// readDeps are the read-only connections the read calls use.
type readDeps struct {
	db   *readHandle
	file os.FileInfo // the file db opened, to notice the writer starting it over
	// checked is when the file was last compared with file: at most every fileCheckInterval, so a read costs
	// no stat (a reset is rare, and the host hears StoreReset too).
	checked time.Time
}

// readHandle counts the reads using a read-only store, so a reopen after a reset closes the old one only once the
// last read on it is done (R4 go-core 10: closing it under a running read failed that read with "database is
// closed"). Guarded by syncDeps.mu.
type readHandle struct {
	db      *sqlite.DB
	users   int
	retired bool
}

// retire closes the handle now, or when its last read releases it.
func (h *readHandle) retire() {
	h.retired = true
	if h.users == 0 {
		_ = h.db.Close()
	}
}

// fileCheckInterval is how often a read looks for a file the writer started over.
const fileCheckInterval = 500 * time.Millisecond

// readStore is the store the read calls use, opened (or reopened) as needed, and the release the caller calls once
// its read is done. It answers a *store.SchemaMismatchError while the file doesn't exist or has no current schema.
func (c *core) readStore(ctx context.Context) (*sqlite.DB, func(), error) {
	c.sync.mu.Lock()
	defer c.sync.mu.Unlock()
	path := filepath.Join(c.config.DataDir, store.FileName)
	now := time.Now()
	if c.sync.reads.db != nil && now.Sub(c.sync.reads.checked) < fileCheckInterval {
		return c.acquireRead(c.sync.reads.db)
	}
	current, statErr := os.Stat(path)
	if c.sync.reads.db != nil {
		if statErr == nil && os.SameFile(current, c.sync.reads.file) {
			c.sync.reads.checked = now
			return c.acquireRead(c.sync.reads.db)
		}
		// The file went away or is another one: the writer started it over. Reads still on the old one finish.
		c.sync.reads.db.retire()
		c.sync.reads = readDeps{}
		c.calendarReopen() // P7-a1, decision 6: the reader's calendar handle follows, with the same refcounted close.
	}
	if statErr != nil {
		return nil, nil, &store.SchemaMismatchError{Path: path, Want: sqlite.SchemaVersion}
	}
	db, err := sqlite.Open(ctx, c.config.DataDir, store.Reader)
	if err != nil {
		return nil, nil, err
	}
	c.sync.reads = readDeps{db: &readHandle{db: db}, file: current, checked: now}
	return c.acquireRead(c.sync.reads.db)
}

// acquireRead counts one read on h (syncDeps.mu held).
func (c *core) acquireRead(h *readHandle) (*sqlite.DB, func(), error) {
	h.users++
	var once sync.Once
	return h.db, func() {
		once.Do(func() {
			c.sync.mu.Lock()
			defer c.sync.mu.Unlock()
			h.users--
			if h.retired && h.users == 0 {
				_ = h.db.Close()
			}
		})
	}, nil
}

func (c *core) closeReads() {
	c.sync.mu.Lock()
	defer c.sync.mu.Unlock()
	if c.sync.reads.db != nil {
		c.sync.reads.db.retire()
		c.sync.reads = readDeps{}
	}
	c.calendarReopen() // P7-a1: before the file moves (ResetStore, releaseDirCores), the calendar's reads let go too.
}

// readSpec is one read kind (P5-r0a). Each domain's file, reads_<domain>.go, registers its kinds from init, so no
// two batches edit a shared switch. A kind's schema bounds (maxLength, minimum, …) go in bounds_<domain>.go
// (registerBounds), which TestStoreRequestBounds walks; Validate is for what the bounds can't say.
type readSpec struct {
	// Kind is the request's kind, as the envelope spells it (api.<Kind>Kind).
	Kind string
	// Has reports that a request is this kind.
	Has func(api.Request) bool
	// Validate refuses a request the store can't answer as asked (invalid_request) before any store is used.
	// Optional.
	Validate func(api.Request) error
	// Answer answers on the read-only connections, on a reader or a writer.
	Answer func(ctx context.Context, db *sqlite.DB, request api.Request) (api.Result, error)
	// AnswerFiles, instead of Answer, answers the same way with the core at hand, for a result that hands the host
	// files in <dataDir>/tmp/ (P5-r1's attachment bytes, coreBytes) or reads the core's action clock (AgentGrants).
	AnswerFiles func(c *core, ctx context.Context, db *sqlite.DB, request api.Request) (api.Result, error)
	// WriterAnswer, instead of Answer, answers on the writer's own store; a reader answers forbidden (TrimChanges).
	WriterAnswer func(ctx context.Context, db *sqlite.DB, request api.Request) (api.Result, error)
	// Direct, instead of either, answers with no store held (P5-S1): a pure request (a parse), or one that takes the
	// store itself a batch at a time (RepairSearch). ctx is the submit's or the core's; submitted says which.
	Direct func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope
	// Uncancelled says whether a call (not a submit) of this request answers on a context Close doesn't cancel
	// (P5-S2c). mattn steps the rows of a query on a cancellable context on a new goroutine each, and a call runs on
	// the host's thread, which is locked to its goroutine while it is in Go: every row became a hand-off between OS
	// threads (about 17 µs each in the apps' process, more under load; a 50-hit search page steps a few hundred
	// times). With no Done channel mattn steps on the calling thread. Close waits for such a call (inflight) rather
	// than interrupting it, so the choice is per request (R5): true only when the request itself bounds the work
	// small, a lookup of a few keys or a page over an indexed order (reads_uncancelled.go's caps). A request that
	// ranks or scans before its LIMIT, or whose work grows with its item counts past the caps, keeps a call Close
	// interrupts. nil: always cancellable. A submit keeps its own cancellation either way (decision 3). Each kind's
	// choice and its reason are pinned by reads_uncancelled_test.go.
	Uncancelled func(api.Request) bool
}

// readSpecs are the registered read kinds, in registration order; readSpecsByKind indexes them. Both are written
// only by init and sealed by the first Open (registriesSealed).
var (
	readSpecs       []*readSpec
	readSpecsByKind = map[string]*readSpec{}
)

// registerRead adds a read kind. It panics on a spec that's incomplete, registers a kind twice (as a read or a
// submit) or arrives after the first Open: all are programming errors that every test run would show.
func registerRead(spec readSpec) {
	mustRegisterBeforeOpen("registerRead")
	switch {
	case spec.Kind == "" || spec.Has == nil:
		panic("registerRead: a read kind needs Kind and Has")
	case countSet(spec.Answer != nil, spec.AnswerFiles != nil, spec.WriterAnswer != nil, spec.Direct != nil) != 1:
		panic("registerRead: " + spec.Kind + " needs exactly one of Answer, AnswerFiles, WriterAnswer and Direct")
	case readSpecsByKind[spec.Kind] != nil:
		panic("registerRead: " + spec.Kind + " is registered twice")
	case submitSpecsByKind[spec.Kind] != nil:
		panic("registerRead: " + spec.Kind + " is already a submit kind")
	}
	readSpecs = append(readSpecs, &spec)
	readSpecsByKind[spec.Kind] = &spec
}

func countSet(flags ...bool) int {
	n := 0
	for _, flag := range flags {
		if flag {
			n++
		}
	}
	return n
}

// readKind names a read request, or "".
func readKind(request api.Request) string {
	for _, spec := range readSpecs {
		if spec.Has(request) {
			return spec.Kind
		}
	}
	return ""
}

// dispatchReads answers a registered read kind. ctx is a submit's, nil for a call (dispatch's convention).
func (c *core) dispatchReads(ctx context.Context, request api.Request, kind string) api.ResponseEnvelope {
	spec := readSpecsByKind[kind]
	if spec == nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "not a read request")
	}
	submitted := ctx != nil
	if ctx == nil {
		ctx = c.ctx
		if spec.Uncancelled != nil && spec.Uncancelled(request) {
			ctx = context.WithoutCancel(ctx)
		}
	}
	if spec.Validate != nil {
		if err := spec.Validate(request); err != nil {
			return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
		}
	}
	if spec.Direct != nil {
		return spec.Direct(c, ctx, request, submitted)
	}
	if spec.WriterAnswer != nil {
		defer c.useStore()()
		if c.config.Role != api.CoreRoleWriter || c.sync.store == nil {
			return errorResponse(api.CoreErrorCodeForbidden, kind+" needs the writer core")
		}
		result, err := spec.WriterAnswer(store.WithReplyBudget(ctx, c.maxReplyBytes()), c.sync.store, request)
		if err != nil {
			return readFailure(ctx, err)
		}
		return okResponse(result)
	}
	return c.answerOnReadStore(ctx, submitted, func(ctx context.Context, db *sqlite.DB) (api.Result, error) {
		if spec.AnswerFiles != nil {
			return spec.AnswerFiles(c, ctx, db, request)
		}
		return spec.Answer(ctx, db, request)
	})
}

// answerOnReadStore answers with answer on the read-only connections (readStore). A Direct read that needs the store
// for some requests only (NotificationFilterRecord without its definitions, P6-u2) uses it too.
func (c *core) answerOnReadStore(
	ctx context.Context, submitted bool, answer func(context.Context, *sqlite.DB) (api.Result, error),
) api.ResponseEnvelope {
	// Reads use read-only connections on the file: a writer's ResetStore closes them (a reader core's too, when it
	// shares the process: releaseDirCores) before it moves the file aside, so they don't run during the swap. It
	// cancels a submitted read first (decision 3), so a long search never holds it; a read that would start
	// meanwhile waits for the new file instead.
	held, releaseHold, err := c.holdStoreForRead(ctx, submitted)
	if err != nil {
		return readFailure(ctx, err)
	}
	defer releaseHold()
	ctx = held
	once := func() (*sqlite.DB, api.Result, error) {
		db, release, err := c.readStore(ctx)
		if err != nil {
			return nil, api.Result{}, err
		}
		defer release()
		// A fresh reply budget each time (the retry reads every row again): rows that pass the bound end the read
		// with reply_too_large before its reply is built (store.SpendReply, readErrorResponse).
		result, err := answer(store.WithReplyBudget(ctx, c.maxReplyBytes()), db)
		return db, result, err
	}
	db, result, err := once()
	// A writer in another process replaced the file under this read (retryOnReplacedFile): once more on the new one.
	if err != nil && db != nil && ctx.Err() == nil && c.retryOnReplacedFile(db) {
		_, result, err = once()
	}
	if err != nil {
		return readFailure(ctx, err)
	}
	return okResponse(result)
}

// errStoreReset is the cause of a read submit's cancel by ResetStore.
var errStoreReset = errors.New("ResetStore started the store over during the read")

// readFailure maps a read's error. A read whose context ended answers by why: store_unavailable when ResetStore
// cancelled it (the host reads again once StoreReset arrives), closed when the host cancelled it or the core closed
// (SQLite's interrupt doesn't always surface as context.Canceled).
func readFailure(ctx context.Context, err error) api.ResponseEnvelope {
	if ctx.Err() != nil {
		if cause := context.Cause(ctx); errors.Is(cause, errStoreReset) {
			return errorResponse(api.CoreErrorCodeStoreUnavailable, cause.Error())
		}
		return errorResponse(api.CoreErrorCodeClosed, "the read was cancelled or the core closed")
	}
	return readErrorResponse(err)
}

// invalidReadError is a read request the store can't answer as asked (invalid_request).
type invalidReadError string

func (e invalidReadError) Error() string { return string(e) }

func invalidRead(message string) error { return invalidReadError(message) }

// responseError is a read's refusal that says how it answers (P5-S1: search_failed with its searchError).
type responseError interface {
	error
	response() api.ResponseEnvelope
}

func readErrorResponse(err error) api.ResponseEnvelope {
	var mismatch *store.SchemaMismatchError
	var invalid invalidReadError
	var answered responseError
	var tooLarge *store.ReplyTooLargeError
	if stale, ok := staleCursor(err); ok {
		return stale
	}
	switch {
	case errors.As(err, &answered):
		return answered.response()
	case errors.As(err, &tooLarge): // boundedReply names the kind and logs it
		return errorResponse(api.CoreErrorCodeReplyTooLarge, err.Error())
	case errors.As(err, &mismatch):
		return errorResponse(api.CoreErrorCodeStoreUnavailable, err.Error())
	case errors.As(err, &invalid):
		return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
	case errors.Is(err, context.Canceled):
		return errorResponse(api.CoreErrorCodeClosed, "the core closed during the read")
	}
	return errorResponse(api.CoreErrorCodeInternal, err.Error())
}

func accountFilter(filter api.AccountFilter) store.AccountFilter {
	if filter.All {
		return store.AllAccounts()
	}
	return store.OnlyAccounts(filter.Ids...)
}

// checkReadFilter enforces an account filter's bounds (a read kind's Validate).
func checkReadFilter(name string, filter api.AccountFilter) error {
	if len(filter.Ids) > api.AccountFilterIdsMaxItems {
		return fmt.Errorf("%s names over %d accounts", name, api.AccountFilterIdsMaxItems)
	}
	for _, id := range filter.Ids {
		if len(id) > api.AccountFilterIdsItemMaxLength {
			return fmt.Errorf("%s has an account ID over %d bytes", name, api.AccountFilterIdsItemMaxLength)
		}
	}
	return nil
}

// checkReadLength enforces a string's maxLength in code points (a read kind's Validate).
func checkReadLength(name, value string, limit int) error {
	if len([]rune(value)) > limit {
		return fmt.Errorf("%s is over %d characters", name, limit)
	}
	return nil
}
