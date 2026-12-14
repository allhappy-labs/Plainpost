package store

import (
	"context"
	"fmt"
	"sync/atomic"
)

// A read's reply budget (core-api-v1 reply_too_large): the host's reply bound, carried on the read's context so the
// reads whose rows grow with the mail (message summaries, with their bodies) stop once the rows alone pass it,
// rather than building a reply the core would only refuse. An iPhone's core held a 501 MB MessagesQuery reply's
// rows, and several encoded copies of them, before the bound refused it (issue #7). A context without a budget
// (every read that doesn't answer the host) reads as before.

type replyBudgetKey struct{}

type replyBudget struct {
	limit int64
	spent atomic.Int64
}

// ReplyTooLargeError is a read stopped because the bytes of the rows it read passed its reply budget: the encoded
// reply, never smaller than those bytes, would be over the bound.
type ReplyTooLargeError struct{ Limit int64 }

func (e *ReplyTooLargeError) Error() string {
	return fmt.Sprintf("the rows read are over the %d-byte reply bound", e.Limit)
}

// WithReplyBudget is ctx with a fresh reply budget of limit bytes.
func WithReplyBudget(ctx context.Context, limit int) context.Context {
	return context.WithValue(ctx, replyBudgetKey{}, &replyBudget{limit: int64(limit)})
}

// WithoutReplyBudget is ctx with no reply budget: for a read whose rows the reply carries only as another read's
// (ThreadDetail's opened message and drafts are among its thread's messages), so each row is counted once.
func WithoutReplyBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, replyBudgetKey{}, (*replyBudget)(nil))
}

// ReplyBound is the reply bound ctx's budget holds (WithReplyBudget), and false when it has none: a budgeted
// read's default page budget is a share of it (issue 91).
func ReplyBound(ctx context.Context) (int64, bool) {
	budget, _ := ctx.Value(replyBudgetKey{}).(*replyBudget)
	if budget == nil {
		return 0, false
	}
	return budget.limit, true
}

// SpendReply counts n bytes of rows a read is answering against ctx's reply budget: a *ReplyTooLargeError once they
// pass it, nil while they don't or when ctx has none. n is what the rows' encoding can't be smaller than (their
// strings' bytes), so a read is never stopped for a reply that would fit.
func SpendReply(ctx context.Context, n int) error {
	budget, _ := ctx.Value(replyBudgetKey{}).(*replyBudget)
	if budget == nil {
		return nil
	}
	if budget.spent.Add(int64(n)) > budget.limit {
		return &ReplyTooLargeError{Limit: budget.limit}
	}
	return nil
}
