package duework

import (
	"context"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/wake"
)

// Task runs a worker's passes one at a time without a goroutine of its own
// between them (wake.Task).
type Task = wake.Task

// StartTask runs pass at once, then again at the time each pass returns
// (wake.StartTask).
func StartTask(ctx context.Context, pass func(context.Context) time.Time) *Task {
	return wake.StartTask(ctx, pass)
}

// NewTask is StartTask without its first pass (wake.NewTask).
func NewTask(ctx context.Context, pass func(context.Context) time.Time) *Task {
	return wake.NewTask(ctx, pass)
}

// JoinDone is closed once ctx ended and every one of dones is closed
// (wake.JoinDone).
func JoinDone(ctx context.Context, dones ...<-chan struct{}) <-chan struct{} {
	return wake.JoinDone(ctx, dones...)
}
