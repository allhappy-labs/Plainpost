// Package session is the core's signed lane to a Sync Node (phase 6 plan, decision 3; P6-t): the
// port of Swift's NodeSessionTransport (Channel: reserve, dispatch, settle, recover, reconcile) and
// NodeSessionBroker (Lane: one lane per Node, priority, generation, admission, the app route
// allow-list, the long-poll yield, the unreachable pause, the custody lease, replay of a proxy
// caller's own request, the scheduled-job window), over the host's custody port
// (nodeclient.Custody) and the HTTPS transport (core/nodeclient/transport). lane-v1 pins it
// (TestVectorLane).
package session

import (
	"bytes"
	"strings"
	"sync"
	"time"
)

// The lane's timing (lane-v1 laneTiming and constants). Every wait runs on the injected clock.
const (
	// LongPollYieldGrace: a long-poll that took the lane keeps it at least this long before a waiting
	// request cancels it (BrokerLane.yieldGrace).
	LongPollYieldGrace = time.Second
	// UrgentFollowUpHold: after an urgent request the lane waits this long for its pass's next one
	// before serving a normal waiter (BrokerLane.urgentFollowUp).
	UrgentFollowUpHold = 50 * time.Millisecond
	// ReconcilePollInterval and ReconcilePollAttempts: a pending mutation is polled every second, up to
	// 120 times (NodeSessionTransport.maximumPendingReconciliationAttempts).
	ReconcilePollInterval = time.Second
	ReconcilePollAttempts = 120
	// UnreachablePauseInitial and UnreachablePauseMaximum: after a Node proved unreachable the lane
	// fails requests at once for 1 s, doubling to 30 s; any answer ends it (BrokerUnreachablePause).
	UnreachablePauseInitial = time.Second
	UnreachablePauseMaximum = 30 * time.Second
	// ScheduledJobWindow and ScheduledJobWindowEntries: a scheduled-job operation's signed bytes are
	// re-sent for a retry within 120 s, at most 32 kept (NodeSessionBroker.swift:115–116).
	ScheduledJobWindow        = 120 * time.Second
	ScheduledJobWindowEntries = 32
	// LeaseRetry: a lane parked on someone else's custody lease asks again this often, besides being
	// woken by Resume.
	LeaseRetry = time.Second
)

type appRoute struct {
	method       string // "" is any method
	path         string
	familyPrefix bool
}

// appRoutes is NodeSessionBroker.appRoutes: what app traffic may ask for. Mail writes, provider
// credential imports and mirror traffic originate in the service only; the calendar is the core's own
// (core/calendar/nodeclient over the lane), so no app request reaches /v1/calendar/ (P7-d).
var appRoutes = []appRoute{
	{"GET", "/v1/status", false},
	{"GET", "/v1/capabilities", false},
	{"GET", "/v1/mail/capabilities", false},
	{"GET", "/v1/mail/accounts", false},
	{"GET", "/v1/mailboxes/assignments", false},
	{"POST", "/v1/search", false},
	{"", "/v1/user-records/", true},
	{"POST", "/v1/scheduled-jobs/read", false},
	{"POST", "/v1/held-drafts/read", false},
	{"POST", "/v1/held-drafts/chunk", false},
	{"POST", "/v1/operations/backup", false},
	{"POST", "/v1/notifications/policy/read", false},
	{"PUT", "/v1/notifications/policy", false},
}

// AppAllows is NodeSessionBroker.appAllows: whether app traffic may send method path. The path (its
// query aside) must be absolute with no percent escape, empty inner segment or dot segment; then a
// route matches exactly, or a family prefix with more after it and no trailing slash.
func AppAllows(method, path string) bool {
	path = route(path)
	if !strings.HasPrefix(path, "/") || strings.Contains(path, "%") {
		return false
	}
	segments := strings.Split(path[1:], "/")
	for index, segment := range segments {
		if segment == "." || segment == ".." || (segment == "" && index < len(segments)-1) {
			return false
		}
	}
	for _, rule := range appRoutes {
		if rule.method != "" && rule.method != method {
			continue
		}
		if rule.familyPrefix {
			if strings.HasPrefix(path, rule.path) && len(path) > len(rule.path) && !strings.HasSuffix(path, "/") {
				return true
			}
			continue
		}
		if path == rule.path {
			return true
		}
	}
	return false
}

// isLongPoll is a held read the lane may take back after the yield grace: the mirror's delta poll
// (a waitMilliseconds body) and the approver's join-offer poll (BrokeredTrustSender.isLongPoll).
func isLongPoll(method, path string, body []byte) bool {
	if method == "GET" && strings.HasPrefix(path, "/v1/trust/join-offers/") && strings.Contains(path, "waitMilliseconds=") {
		return true
	}
	return method == "POST" && path == "/v1/mail/deltas" && bytes.Contains(body, []byte(`"waitMilliseconds"`))
}

// unreachablePause is BrokerUnreachablePause: after a Node proved unreachable, requests fail at once
// until the pause ends (1 s doubling to 30 s while it stays unreachable); its first answer ends it.
type unreachablePause struct {
	mu       sync.Mutex
	until    time.Time
	failures int
}

func (p *unreachablePause) admit(now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.until.IsZero() || !now.Before(p.until)
}

func (p *unreachablePause) failed(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failures++
	pause := UnreachablePauseInitial << min(p.failures-1, 16)
	p.until = now.Add(min(pause, UnreachablePauseMaximum))
}

func (p *unreachablePause) reached() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failures, p.until = 0, time.Time{}
}

// JobWindow is the broker's retry window for scheduled-job operations (its lane side; P6-r2's
// SubmitScheduledJobOperation drives it): the Node replays a result only for byte-identical bytes under
// a key, and the signature carries its issue time, so a retry of an operation whose answer was lost
// re-sends the bytes signed the first time, for ScheduledJobWindow, under the same key, mailbox and
// variant. Any answer but a lost one clears the key. At most ScheduledJobWindowEntries are kept; the
// oldest by signing time goes first.
type JobWindow struct {
	mu      sync.Mutex
	entries map[string]scheduledJob
}

type scheduledJob struct {
	operation []byte
	mailbox   string
	variant   []byte
	signedAt  time.Time
}

// Lookup answers the bytes retained for key when they were signed under mailbox and variant less than
// ScheduledJobWindow before now; anything else drops what was retained.
func (w *JobWindow) Lookup(key, mailbox string, variant []byte, now time.Time) ([]byte, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	entry, ok := w.entries[key]
	if !ok {
		return nil, false
	}
	if now.Sub(entry.signedAt) >= ScheduledJobWindow || entry.mailbox != mailbox || !bytes.Equal(entry.variant, variant) {
		delete(w.entries, key)
		return nil, false
	}
	return append([]byte(nil), entry.operation...), true
}

// Retain keeps operation, signed now for key, mailbox and variant.
func (w *JobWindow) Retain(key, mailbox string, variant, operation []byte, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.entries == nil {
		w.entries = map[string]scheduledJob{}
	}
	w.entries[key] = scheduledJob{operation: append([]byte(nil), operation...), mailbox: mailbox, variant: append([]byte(nil), variant...), signedAt: now}
	if len(w.entries) > ScheduledJobWindowEntries {
		oldest, first := "", true
		for candidate, entry := range w.entries {
			if first || entry.signedAt.Before(w.entries[oldest].signedAt) {
				oldest, first = candidate, false
			}
		}
		delete(w.entries, oldest)
	}
}

// Clear ends key's window: the Node answered.
func (w *JobWindow) Clear(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.entries, key)
}
