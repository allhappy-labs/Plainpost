// Package safego keeps a panic in one of the Sync Node's background workers
// from ending the process (OPS-2). In Go, a panic that no deferred recover
// stops ends the whole process, whatever goroutine it happens on, so one
// crafted email or odd server reply that hits a nil dereference or an index
// out of range in a sync page, an action or a rule would take every tenant of
// the process down, and the restart would fetch the same item again.
//
// Each worker recovers at its per-item boundary (one sync page, one action
// claim, one rule decision, one folder creation, one event): the panic becomes
// a *PanicError that the worker records as a retryable failure of that item,
// counted toward the item's attempts or its mailbox's failure count, so a
// poison item ends up parked or failed instead of looping. A worker's loop
// recovers too (Pass, Restart), backs off and keeps running.
//
// Every recovered panic logs one fixed-class line (the worker and the panic
// site, never a tenant, an account or the panic's text) and counts toward
// plainpost_node_worker_panics_total{worker}.
//
// This is the Node's own helper; the core's goroutines have theirs
// (core/internal/safego).
package safego

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"
)

// The workers, the values of the metric's worker label. A label is a fixed
// name, never a tenant or an account.
const (
	// Sync is a sync page or provider wait (sync.Runtime's workers).
	Sync = "sync"
	// SyncWorker is a sync worker's loop outside its pages and waits.
	SyncWorker = "sync_worker"
	// InboxLane is INBOX's own IDLE connection.
	InboxLane = "inbox_lane"
	// Publication is the committed-projection publisher (push notifications).
	Publication = "publication"
	// Recovery is the durable mutation recovery pass.
	Recovery = "recovery"
	// Runtime is the sync runtime's Run.
	Runtime = "runtime"
	// Actions is ingest.ActionWorker (rules, snooze and follow-up moves).
	Actions = "actions"
	// BulkActions is ingest.BulkActionWorker (bulk mail moves).
	BulkActions = "bulk_actions"
	// Rules is rules.Worker.
	Rules = "rules"
	// SnoozeFolders is snooze.FolderWorker.
	SnoozeFolders = "snooze_folders"
	// ArchiveFolder is archivefolder.Ensurer.
	ArchiveFolder = "archive_folder"
	// EventDrain is the notification event drain.
	EventDrain = "event_drain"
	// Lifecycle is lifecyclework.Worker.
	Lifecycle = "lifecycle"
	// ContentBackfill is single mode's content sealing backfill.
	ContentBackfill = "content_backfill"
	// ConversationKeyBackfill fills node_messages.conversation_key for rows stored without one.
	ConversationKeyBackfill = "conversation_key_backfill"
	// Leaser is the multi-mode tenant leaser.
	Leaser = "leaser"
	// Dispatcher is the multi-mode due-work dispatcher.
	Dispatcher = "dispatcher"
	// Registry is the multi-mode tenant registry.
	Registry = "registry"
	// Follow is the multi-mode directory and secret-notice followers.
	Follow = "follow"
	// TenantErase is the multi-mode tenant erase saga.
	TenantErase = "tenant_erase"
	// JunkRoles is the one-shot IMAP Junk role setup.
	JunkRoles = "junk_roles"
	// Mutations is a client mutation's detached run (clientapi's mutation runs).
	Mutations = "mutations"
)

// workers is every label the metric always shows, at zero before a panic.
var workers = []string{
	Actions, ArchiveFolder, BulkActions, ContentBackfill, ConversationKeyBackfill, Dispatcher, EventDrain, Follow, InboxLane, JunkRoles,
	Leaser, Lifecycle, Mutations, Publication, Recovery, Registry, Rules, Runtime, SnoozeFolders, Sync, SyncWorker, TenantErase,
}

// PanicError is a recovered panic, as the failure of the item it happened on.
// Its text carries the worker, a runtime error's message (an index out of
// range, a nil dereference) or only the panic value's type, and the site.
type PanicError struct {
	Worker string
	// Class is runtime_error for a runtime.Error, else error or value.
	Class string
	// Site is the function and file:line that panicked, "" when not found.
	Site   string
	detail string
}

func (e *PanicError) Error() string {
	text := "node worker panic (" + e.Worker + "): " + e.detail
	if e.Site != "" {
		text += " at " + e.Site
	}
	return text
}

// IsPanic reports whether err is or wraps a *PanicError.
func IsPanic(err error) bool {
	var panicked *PanicError
	return errors.As(err, &panicked)
}

// Recovered turns value, a panic just recovered by worker's deferred function,
// into a *PanicError: it logs the fixed-class line and counts the panic. Call
// it from that deferred function, so the stack still shows the panic's site.
func Recovered(worker string, value any) *PanicError {
	panicked := &PanicError{Worker: worker, Site: panicSite(debug.Stack())}
	switch v := value.(type) {
	case runtime.Error:
		// The runtime's messages (index out of range [3] with length 3, nil
		// pointer dereference) carry no mail data.
		panicked.Class, panicked.detail = "runtime_error", v.Error()
	case error:
		panicked.Class, panicked.detail = "error", fmt.Sprintf("%T", v)
	default:
		panicked.Class, panicked.detail = "value", fmt.Sprintf("%T", v)
	}
	count(worker)
	slog.Error("node worker panic recovered", "worker", worker, "panic_class", panicked.Class, "site", panicked.Site)
	return panicked
}

// Catch, deferred directly (defer safego.Catch(worker, &err)), recovers a
// panic of the deferring function and stores it in *err as a *PanicError. A
// nil err logs and counts it only.
func Catch(worker string, err *error) {
	if value := recover(); value != nil {
		panicked := Recovered(worker, value)
		if err != nil {
			*err = panicked
		}
	}
}

// Call runs fn and returns its error, or a *PanicError when it panicked.
func Call(worker string, fn func() error) (err error) {
	defer Catch(worker, &err)
	return fn()
}

// Pass backoff after a panicking pass: firstBackoff, doubled after each pass
// in a row that panicked, to maxBackoff.
const (
	firstBackoff = 5 * time.Second
	maxBackoff   = 5 * time.Minute
)

// backoff is the wait after the streak-th panic in a row.
func backoff(streak int, first, limit time.Duration) time.Duration {
	delay := first
	for i := 1; i < streak && delay < limit; i++ {
		delay *= 2
	}
	return min(delay, limit)
}

// Pass wraps a duework.Loop pass: a panic ends that pass (counted and logged),
// and the passes until a backoff after it (5 s, doubling to 5 min while passes
// keep panicking) do nothing but ask for a pass when it ends. A pass that
// returns clears the streak. The items a panicked pass left claimed wait out
// their lease, so their attempts count it.
func Pass(worker string, pass func(context.Context) time.Duration) func(context.Context) time.Duration {
	return pacedPass(worker, pass, time.Now)
}

func pacedPass(worker string, pass func(context.Context) time.Duration, now func() time.Time) func(context.Context) time.Duration {
	var mu sync.Mutex
	var streak int
	var until time.Time
	return func(ctx context.Context) (again time.Duration) {
		mu.Lock()
		if wait := until.Sub(now()); wait > 0 {
			mu.Unlock()
			return wait
		}
		mu.Unlock()
		panicked := true
		defer func() {
			if !panicked {
				return
			}
			value := recover()
			if value == nil {
				return // runtime.Goexit, not a panic
			}
			Recovered(worker, value)
			mu.Lock()
			streak++
			delay := backoff(streak, firstBackoff, maxBackoff)
			until = now().Add(delay)
			mu.Unlock()
			again = delay
		}()
		again = pass(ctx)
		panicked = false
		mu.Lock()
		streak = 0
		mu.Unlock()
		return again
	}
}

// Restart backoff: after a run that panicked, restartFirst, doubled after
// each run in a row that panicked, to restartMax. A run that lasted longer
// than restartMax clears the streak.
const (
	restartFirst = time.Second
	restartMax   = time.Minute
)

// Restart runs fn until it returns without a panic or ctx ends. After a panic
// (counted and logged) it waits a backoff and runs fn again, so a long-lived
// loop keeps running.
func Restart(ctx context.Context, worker string, fn func(context.Context)) {
	restart(ctx, worker, fn, restartFirst, restartMax)
}

func restart(ctx context.Context, worker string, fn func(context.Context), first, limit time.Duration) {
	streak := 0
	for {
		started := time.Now()
		if !runRecovered(ctx, worker, fn) {
			return
		}
		if time.Since(started) > limit {
			streak = 0
		}
		streak++
		timer := time.NewTimer(backoff(streak, first, limit))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// runRecovered runs fn and reports whether it panicked.
func runRecovered(ctx context.Context, worker string, fn func(context.Context)) (panicked bool) {
	panicked = true
	defer func() {
		if !panicked {
			return
		}
		if value := recover(); value != nil {
			Recovered(worker, value)
		} else {
			panicked = false // runtime.Goexit, not a panic: the loop ends
		}
	}()
	fn(ctx)
	return false
}

// panicSite is the first frame below the panic that is not the runtime's: its
// function and file:line (the last two path elements), as one line.
func panicSite(stack []byte) string {
	lines := strings.Split(string(stack), "\n")
	start := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, "panic(") })
	if start < 0 {
		return ""
	}
	// Each frame is two lines, the function and its file; the panic's own
	// frame is the first.
	for i := start + 2; i+1 < len(lines); i += 2 {
		function, file := strings.TrimSpace(lines[i]), strings.TrimSpace(lines[i+1])
		if strings.HasPrefix(function, "runtime.") || strings.HasPrefix(function, "panic(") {
			continue
		}
		if cut := strings.LastIndex(function, "("); cut > 0 {
			function = function[:cut]
		}
		if cut := strings.LastIndex(file, " +0x"); cut > 0 {
			file = file[:cut]
		}
		if parts := strings.Split(file, "/"); len(parts) > 2 {
			file = strings.Join(parts[len(parts)-2:], "/")
		}
		return function + " " + file
	}
	return ""
}

var (
	countsMu sync.Mutex
	counts   = map[string]uint64{}
)

func count(worker string) {
	countsMu.Lock()
	counts[worker]++
	countsMu.Unlock()
}

// Count is how many panics worker recovered in this process.
func Count(worker string) uint64 {
	countsMu.Lock()
	defer countsMu.Unlock()
	return counts[worker]
}

// Metrics is the panic counter in Prometheus text format, by worker: every
// known worker, then any other label seen, in name order. Each process counts
// its own; sum across them.
func Metrics() []byte {
	countsMu.Lock()
	labels := slices.Clone(workers)
	for worker := range counts {
		if !slices.Contains(labels, worker) {
			labels = append(labels, worker)
		}
	}
	slices.Sort(labels)
	var out strings.Builder
	out.WriteString("# HELP plainpost_node_worker_panics_total Panics recovered in a background worker, by worker; sum across processes.\n")
	out.WriteString("# TYPE plainpost_node_worker_panics_total counter\n")
	for _, worker := range labels {
		fmt.Fprintf(&out, "plainpost_node_worker_panics_total{worker=%q} %d\n", worker, counts[worker])
	}
	countsMu.Unlock()
	return []byte(out.String())
}

// Strikes counts the panics in a row of items that keep no attempts of their
// own (a folder to create, an ended snooze to sweep), in this process: an item
// that reached Limit is out, and its caller stops trying it (parks or refuses
// it) instead of looping. A run that did not panic clears the item. The zero
// value's limit is DefaultStrikes. Safe for concurrent use.
type Strikes[K comparable] struct {
	Limit int
	mu    sync.Mutex
	count map[K]int
}

// DefaultStrikes is Strikes' limit when Limit is zero.
const DefaultStrikes = 3

// Record counts err for key, a panic or not, and reports whether key is out
// now: err is a panic and it is key's Limit-th in a row.
func (s *Strikes[K]) Record(key K, err error) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !IsPanic(err) {
		delete(s.count, key)
		return false
	}
	if s.count == nil {
		s.count = map[K]int{}
	}
	s.count[key]++
	return s.count[key] >= s.limit()
}

// Out reports whether key reached the limit.
func (s *Strikes[K]) Out(key K) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.count[key] >= s.limit()
}

func (s *Strikes[K]) limit() int {
	if s.Limit > 0 {
		return s.Limit
	}
	return DefaultStrikes
}
