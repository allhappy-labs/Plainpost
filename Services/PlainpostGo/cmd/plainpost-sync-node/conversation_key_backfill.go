package main

import (
	"context"
	"log/slog"
	"time"

	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
)

// conversationKeyFiller fills node_messages.conversation_key in batches for the context's tenant
// (nodepostgres.Repository.FillConversationKeys).
type conversationKeyFiller interface {
	FillConversationKeys(ctx context.Context, limit int) (filled int, done bool, err error)
}

const (
	// conversationKeyBackfillLimit is the most rows one batch fills.
	conversationKeyBackfillLimit = 500
	// conversationKeyBackfillPause is the wait between two batches, so a large backfill leaves
	// the database to the sync.
	conversationKeyBackfillPause = 20 * time.Millisecond
	// conversationKeyBackfillRetryDelay is the wait after a failed batch (the database
	// unreachable).
	conversationKeyBackfillRetryDelay = time.Minute
	// maxConversationKeyBackfillPanics is how many batches in a row may panic before the
	// backfill stops until the next start, so a poison row never loops (OPS-2).
	maxConversationKeyBackfillPanics = 3
)

// startConversationKeyBackfill fills the conversation key of every row stored without one
// (issue #23; before migration 0105, or since by a binary that doesn't write it), once per start,
// beside the content backfill and on the same context, which carries the tenant. It returns a
// channel closed once it returned. Rows stored by this binary have their key already, so a pass
// over a filled tenant is one empty batch.
func startConversationKeyBackfill(ctx context.Context, repository *nodepostgres.Repository) <-chan struct{} {
	if repository == nil {
		return finishedContentBackfill
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runConversationKeyBackfill(ctx, repository, sleepContentBackfill)
	}()
	return done
}

// allDone is closed once every one of dones is closed.
func allDone(dones ...<-chan struct{}) <-chan struct{} {
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		for _, done := range dones {
			<-done
		}
	}()
	return joined
}

func runConversationKeyBackfill(ctx context.Context, store conversationKeyFiller, sleep func(context.Context, time.Duration) error) {
	panics, total := 0, 0
	for ctx.Err() == nil {
		var filled int
		var finished bool
		err := safego.Call(safego.ConversationKeyBackfill, func() error {
			var err error
			filled, finished, err = store.FillConversationKeys(ctx, conversationKeyBackfillLimit)
			return err
		})
		if safego.IsPanic(err) {
			panics++
		} else {
			panics = 0
		}
		switch {
		case ctx.Err() != nil:
			return
		case panics >= maxConversationKeyBackfillPanics:
			slog.Warn("conversation key backfill stopped after its batches kept panicking; the next start tries again", "panics", panics)
			return
		case err != nil:
			slog.Warn("conversation key backfill paused; it retries in a minute", "error_class", classifyStartupError(err))
			if sleep(ctx, conversationKeyBackfillRetryDelay) != nil {
				return
			}
			continue
		}
		total += filled
		if finished {
			if total > 0 {
				slog.Info("conversation key backfill complete", "rows", total)
			}
			return
		}
		if sleep(ctx, conversationKeyBackfillPause) != nil {
			return
		}
	}
}
