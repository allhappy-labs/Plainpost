package httpserver

import (
	"bytes"
	"container/list"
	"io"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"
)

const (
	// bootstrapFailureSources bounds how many failing sources one limiter
	// remembers. Only a source that failed takes an entry.
	bootstrapFailureSources = 4096
)

// preSlotReadTimeout bounds reading an unauthenticated body before the
// request may take a slot. A variable so tests can shorten it.
var preSlotReadTimeout = 3 * time.Second

// limiterSource is the source a per-source limiter keys on: the request's
// ClientAddress normalised to its /32 (IPv4) or /64 (IPv6), since one host
// holds a whole /64; else RemoteAddr's host, bounded, when no address parses.
func limiterSource(request *http.Request) string {
	if addr, ok := ClientAddress(request); ok {
		return sourcePrefix(addr)
	}
	source := request.RemoteAddr
	if host, _, err := net.SplitHostPort(source); err == nil {
		source = host
	}
	if len(source) > 256 {
		source = source[:256]
	}
	return source
}

func sourcePrefix(addr netip.Addr) string {
	addr = addr.Unmap().WithZone("")
	if addr.Is4() {
		return addr.String()
	}
	prefix, err := addr.Prefix(64)
	if err != nil {
		return addr.String()
	}
	return prefix.String()
}

type bootstrapFailureEntry struct {
	source string
	start  time.Time
	count  int
}

// bootstrapFailureLimiter counts each source's own failures in a one-minute
// window and refuses only a source that has spent its own budget: another
// source's activity never refuses it. It remembers at most capacity failing
// sources, least recently failed evicted first, and a source it doesn't
// remember is admitted. The capability has 256 bits, so this is defence in
// depth: failing open for an unknown source costs nothing, while any counter
// that unknown sources shared would let one /48's worth of /64s lock every
// new source out again.
type bootstrapFailureLimiter struct {
	mu sync.Mutex
	// entries and order are made on the first failure: a multi-mode Node
	// builds two limiters per held tenant, and most never see one.
	entries  map[string]*list.Element
	order    *list.List // of *bootstrapFailureEntry, most recently failed first
	capacity int
	active   chan struct{}
	clock    func() time.Time
}

func newBootstrapFailureLimiter() *bootstrapFailureLimiter {
	return &bootstrapFailureLimiter{
		capacity: bootstrapFailureSources,
		active:   make(chan struct{}, bootstrapConcurrentRequests),
		clock:    time.Now,
	}
}

// acquire admits source and takes a slot, unless source has spent its own
// failure budget this window or every slot is taken.
func (limiter *bootstrapFailureLimiter) acquire(source string) bool {
	limiter.mu.Lock()
	allowed := true
	if element, ok := limiter.entries[source]; ok {
		entry := element.Value.(*bootstrapFailureEntry)
		if limiter.clock().Sub(entry.start) >= time.Minute {
			limiter.order.Remove(element)
			delete(limiter.entries, source)
		} else {
			allowed = entry.count < bootstrapFailuresPerWindow
		}
	}
	limiter.mu.Unlock()
	if !allowed {
		return false
	}
	select {
	case limiter.active <- struct{}{}:
		return true
	default:
		return false
	}
}

func (limiter *bootstrapFailureLimiter) release() { <-limiter.active }

// fail charges one failure to source alone.
func (limiter *bootstrapFailureLimiter) fail(source string) {
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	now := limiter.clock()
	if element, ok := limiter.entries[source]; ok {
		entry := element.Value.(*bootstrapFailureEntry)
		if now.Sub(entry.start) >= time.Minute {
			entry.start, entry.count = now, 0
		}
		if entry.count < bootstrapFailuresPerWindow {
			entry.count++
		}
		limiter.order.MoveToFront(element)
		return
	}
	if limiter.entries == nil {
		limiter.entries = map[string]*list.Element{}
		limiter.order = list.New()
	}
	for limiter.order.Len() >= limiter.capacity {
		oldest := limiter.order.Back()
		limiter.order.Remove(oldest)
		delete(limiter.entries, oldest.Value.(*bootstrapFailureEntry).source)
	}
	limiter.entries[source] = limiter.order.PushFront(&bootstrapFailureEntry{source: source, start: now, count: 1})
}

// remembered is how many sources the limiter holds; for tests.
func (limiter *bootstrapFailureLimiter) remembered() int {
	limiter.mu.Lock()
	defer limiter.mu.Unlock()
	return len(limiter.entries)
}

// readBodyBeforeSlot reads request's body, at most limit+1 bytes, under
// preSlotReadTimeout, and puts back what it read (and any read error), so the
// handler behind sees the same body and answers as it would have. A request
// therefore takes an unauthenticated route's slot only once its body is in:
// a client dripping a body holds no slot, and is cut off after the timeout.
// A body declared larger than limit is left alone for the handler to refuse.
func readBodyBeforeSlot(writer http.ResponseWriter, request *http.Request, limit int64) {
	if request.Body == nil || request.Body == http.NoBody || request.ContentLength > limit {
		return
	}
	controller := http.NewResponseController(writer)
	deadlineSet := controller.SetReadDeadline(time.Now().Add(preSlotReadTimeout)) == nil
	raw, err := io.ReadAll(io.LimitReader(request.Body, limit+1))
	if deadlineSet && err == nil && int64(len(raw)) <= limit {
		// The body is in: lift the deadline, so a slow handler's request
		// context isn't cancelled by it. An over-long or failed body keeps
		// it, and the rest is never waited for.
		_ = controller.SetReadDeadline(time.Time{})
	}
	var rest io.Reader = bytes.NewReader(raw)
	if err != nil {
		rest = io.MultiReader(rest, errorReader{err})
	}
	request.Body = struct {
		io.Reader
		io.Closer
	}{rest, request.Body}
}

type errorReader struct{ err error }

func (reader errorReader) Read([]byte) (int, error) { return 0, reader.err }
