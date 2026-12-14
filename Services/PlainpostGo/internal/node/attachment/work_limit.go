package attachment

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"
)

// defaultAttachmentWorkSlots bounds the attachment opens (each held until its
// reader closes) and hydrations running at once in this process, across every
// tenant. Each holds about one 1 MiB record buffer, so the bound keeps a burst of
// downloads from driving the process's memory (SEC-7).
const defaultAttachmentWorkSlots = 64

// attachmentWorkWait is how long an open or hydration waits for a free slot
// before it is refused with ErrBusy.
const attachmentWorkWait = time.Second

// ErrBusy refuses an attachment open or hydration while the process's
// attachment work limit is reached. It is an ErrUnavailable, so callers answer
// it as a retryable outage; its diagnostic error class is the fixed "busy".
var ErrBusy = fmt.Errorf("attachment work limit reached: %w", ErrUnavailable)

type attachmentWorkLimiter struct {
	slots   chan struct{}
	wait    time.Duration
	refused atomic.Uint64
}

// processAttachmentWork is the process-wide limiter every Repository shares.
var processAttachmentWork = newAttachmentWorkLimiter(defaultAttachmentWorkSlots, attachmentWorkWait)

func newAttachmentWorkLimiter(slots int, wait time.Duration) *attachmentWorkLimiter {
	return &attachmentWorkLimiter{slots: make(chan struct{}, slots), wait: wait}
}

// acquire takes a slot, waiting up to the limiter's wait; the returned release
// gives it back (once).
func (l *attachmentWorkLimiter) acquire(ctx context.Context) (func(), error) {
	select {
	case l.slots <- struct{}{}:
		return l.releaser(), nil
	default:
	}
	timer := time.NewTimer(l.wait)
	defer timer.Stop()
	select {
	case l.slots <- struct{}{}:
		return l.releaser(), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		l.refused.Add(1)
		return nil, ErrBusy
	}
}

func (l *attachmentWorkLimiter) releaser() func() {
	var released atomic.Bool
	return func() {
		if released.CompareAndSwap(false, true) {
			<-l.slots
		}
	}
}

// AttachmentWorkMetrics is the attachment work limit's state in Prometheus text
// format: the slots in use and the refusals since start. Tenant-free.
func AttachmentWorkMetrics() []byte {
	return fmt.Appendf(nil, ""+
		"# HELP plainpost_node_attachment_work_in_flight Attachment opens and hydrations holding a work slot.\n# TYPE plainpost_node_attachment_work_in_flight gauge\nplainpost_node_attachment_work_in_flight %d\n"+
		"# HELP plainpost_node_attachment_work_limit Attachment opens and hydrations allowed at once in this process.\n# TYPE plainpost_node_attachment_work_limit gauge\nplainpost_node_attachment_work_limit %d\n"+
		"# HELP plainpost_node_attachment_work_refusals_total Attachment opens and hydrations refused at the work limit (attachment busy).\n# TYPE plainpost_node_attachment_work_refusals_total counter\nplainpost_node_attachment_work_refusals_total %d\n",
		len(processAttachmentWork.slots), cap(processAttachmentWork.slots), processAttachmentWork.refused.Load())
}
