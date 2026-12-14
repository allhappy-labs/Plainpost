package wake

import (
	"context"
	"testing"
	"time"
)

// A loop added between a RunFor window settling and RunFor taking the lock
// back to drop it must not reopen the window: its pass would close the
// window's settled channel a second time.
func TestGroupAddLeavesASettledWindowSettled(t *testing.T) {
	var g Group
	w := &window{opened: time.Now(), deadline: time.Now().Add(time.Hour), pending: map[*member]bool{}, settled: make(chan struct{})}
	close(w.settled)
	g.windows = append(g.windows, w)

	g.Add("late", Loop{}, func(context.Context) time.Duration { return 0 })
	g.passed(g.members[0], time.Now(), 0)
}
