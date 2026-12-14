package provider

import (
	"io"
	"sync"
)

// lazyMIMEBudget accounts decoded attachment bytes for one synchronized
// message. Reservations make concurrent readers deterministic: at most the
// exact overflow byte may cross the reader boundary before a resource error.
type lazyMIMEBudget struct {
	mu       sync.Mutex
	limit    uint64
	used     uint64
	reserved uint64
}

func newLazyMIMEBudget(limit uint64) *lazyMIMEBudget {
	return &lazyMIMEBudget{limit: limit}
}

func (budget *lazyMIMEBudget) reserve(request int) int {
	if budget == nil || request <= 0 {
		return 0
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	maximum := budget.limit
	if maximum != ^uint64(0) {
		maximum++ // permit one exact overflow byte so Read can report the limit.
	}
	if budget.used >= maximum || budget.reserved >= maximum-budget.used {
		return 0
	}
	available := maximum - budget.used - budget.reserved
	if uint64(request) < available {
		available = uint64(request)
	}
	budget.reserved += available
	return int(available)
}

func (budget *lazyMIMEBudget) settle(reserved, read uint64) bool {
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if reserved > budget.reserved || read > reserved {
		return false
	}
	budget.reserved -= reserved
	budget.used += read
	return budget.used <= budget.limit
}

type mimeAggregateLimitError struct{}

func (*mimeAggregateLimitError) Error() string { return "MIME aggregate attachment limit" }

type budgetedMIMEReader struct {
	reader io.ReadCloser
	budget *lazyMIMEBudget
}

func newBudgetedMIMEReader(reader io.ReadCloser, budget *lazyMIMEBudget) io.ReadCloser {
	return &budgetedMIMEReader{reader: reader, budget: budget}
}

func (reader *budgetedMIMEReader) Read(buffer []byte) (int, error) {
	allowed := reader.budget.reserve(len(buffer))
	if allowed == 0 {
		return 0, &mimeAggregateLimitError{}
	}
	n, err := reader.reader.Read(buffer[:allowed])
	if !reader.budget.settle(uint64(allowed), uint64(n)) {
		return n, &mimeAggregateLimitError{}
	}
	return n, err
}

func (reader *budgetedMIMEReader) Close() error {
	return reader.reader.Close()
}
