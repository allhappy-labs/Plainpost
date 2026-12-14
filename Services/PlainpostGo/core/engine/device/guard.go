package device

import (
	"strconv"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
)

// Panic containment (FFI-1, ENG-5). The engine's goroutines (IDLE watches, the journal, the thread backfill) and its
// units of work (one IDLE session, one journal row, one synchronize call, one message's import) run under a guard:
// a panic fails that unit alone, the host hears a CoreFault (Events.Fault), and the loop goes on.

// guard runs fn as one unit of work; a panic in it is reported (fault) and comes back as a *safego.PanicError.
func (e *Engine) guard(site string, fn func() error) error {
	return safego.Guard(site, e.fault, fn)
}

// poisonAfter is how many times in a row one message may panic its import before a sync skips it: below that the
// page fails (its cursor stays, the next pass tries again, as for any page error); at it the message is recorded
// skipped, as a verification mail is, so it never holds its mailbox for good.
const poisonAfter = 3

// poisonCounts are the messages whose import panicked, by account, mailbox, UIDVALIDITY and UID: how many times in a
// row. Kept in memory: a relaunch starts again from zero, which costs poisonAfter failed passes, not a crash.
type poisonCounts struct {
	mu     sync.Mutex
	counts map[string]int
}

func poisonKey(accountID, mailboxPath string, uidValidity, uid uint32) string {
	return accountID + "\x00" + mailboxPath + "\x00" + strconv.FormatUint(uint64(uidValidity), 10) + "\x00" + strconv.FormatUint(uint64(uid), 10)
}

// poisoned counts one more panic of the message's import and reports whether it has now panicked poisonAfter times
// in a row (it is then forgotten: the skip is the cursor's to remember).
func (e *Engine) poisoned(accountID, mailboxPath string, uidValidity, uid uint32) bool {
	p := &e.poison
	key := poisonKey(accountID, mailboxPath, uidValidity, uid)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.counts == nil {
		p.counts = map[string]int{}
	}
	p.counts[key]++
	if p.counts[key] < poisonAfter {
		return false
	}
	delete(p.counts, key)
	return true
}

// clearPoison forgets the message's panics once it imported.
func (e *Engine) clearPoison(accountID, mailboxPath string, uidValidity, uid uint32) {
	p := &e.poison
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.counts) > 0 {
		delete(p.counts, poisonKey(accountID, mailboxPath, uidValidity, uid))
	}
}

// runJournalLoop runs the journal's loop until the engine closes. A panic outside one job (each job has its own guard,
// runOneJob) is reported and the loop starts again after a back-off, so the queue never stops for the session.
func (e *Engine) runJournalLoop() {
	defer e.journalRunning.Done()
	for panics := 1; ; panics++ {
		if e.guard("device: mail journal", func() error { e.journalLoop(); return nil }) == nil {
			return
		}
		timer := time.NewTimer(safego.Backoff(panics))
		select {
		case <-e.lifetime.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
