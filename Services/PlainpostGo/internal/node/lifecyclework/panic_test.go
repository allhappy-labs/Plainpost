package lifecyclework

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
)

// A settle that panics never holds back the snoozes' return, and the loop keeps passing.
func TestWorkerPassSurvivesAPanickingSettle(t *testing.T) {
	before := safego.Count(safego.Lifecycle)
	var returned atomic.Int32
	worker := &Worker{
		Settle: func(context.Context) error { panic("settle bug") },
		Active: func(context.Context) (bool, error) { return false, nil },
		Return: func(context.Context) (int, error) { returned.Add(1); return 1, nil },
		Every:  time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := worker.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for returned.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if returned.Load() < 3 {
		t.Fatalf("returns = %d, want the loop to keep passing", returned.Load())
	}
	if safego.Count(safego.Lifecycle)-before < 3 {
		t.Fatalf("panics counted = %d", safego.Count(safego.Lifecycle)-before)
	}
}

// A Return that panics is recovered the same way.
func TestWorkerPassSurvivesAPanickingReturn(t *testing.T) {
	worker := &Worker{
		Active: func(context.Context) (bool, error) { return false, nil },
		Return: func(context.Context) (int, error) { panic("return bug") },
	}
	worker.pass(context.Background())
}
