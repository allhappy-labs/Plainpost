// Package ingest lets Node features act on newly arrived mail inside the
// projection commit (rules, follow-up reply detection, snooze early wake),
// before any new-mail notification is published.
package ingest

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Tx is the projection commit's transaction. A hook receives a savepoint: if
// it returns an error, its writes are rolled back and the commit continues.
type Tx = pgx.Tx

type InboundMessage struct {
	AccountID  string
	MailboxID  string // logical mailbox (identity.EncodeLogicalMailboxID spelling)
	MessageID  string
	ThreadID   string
	From       string   // bare address of the first From
	To         []string // bare addresses
	CC         []string // bare addresses
	Recipients []string // the flattened projection list (includes Bcc on sent copies); rules use To/CC
	Subject    string
	InInbox    bool
	InSent     bool // a member of the mailbox's Sent: the user's own message
	ReceivedAt time.Time
	// The message's own headers, as stored, for matching replies (follow-ups) and threads.
	RFCMessageID string   // the Message-ID header; "" when the message has none
	InReplyTo    []string // In-Reply-To message IDs
	References   []string // References message IDs, in header order
	// AutoSubmitted is machine mail that answers nobody (an out-of-office reply, a bounce:
	// classify.AutoSubmitted); a follow-up or snooze treats it as no reply (CAL-7).
	AutoSubmitted bool
}

type Effects struct {
	SuppressNotification map[string]bool // MessageID → true
}

// Hook acts on newly arrived mail inside the projection commit.
//
// A hook must be idempotent per message: it can run more than once for one
// message (a Gmail message joins several mailboxes, each a new membership, and
// moving mail back to the Inbox is a new membership too). From OnInbound a hook
// queues provider work with ActionQueue.Enqueue in the savepoint it was given;
// it never calls ActionQueue.Run, which would hold the commit open on a
// provider round trip.
type Hook interface {
	Name() string
	// Runs inside the commit transaction for non-baseline upserts.
	OnInbound(ctx context.Context, tx Tx, msgs []InboundMessage) (Effects, error)
}

type Registry struct {
	mu    sync.RWMutex
	hooks []Hook
}

func NewRegistry() *Registry { return &Registry{} }

// Register adds a hook; hooks run in registration order. A duplicate name is a
// startup misconfiguration and panics.
func (r *Registry) Register(h Hook) {
	if h == nil || h.Name() == "" || len(h.Name()) > 64 {
		panic("ingest: invalid hook")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, existing := range r.hooks {
		if existing.Name() == h.Name() {
			panic(fmt.Sprintf("ingest: duplicate hook %q", h.Name()))
		}
	}
	r.hooks = append(r.hooks, h)
}

func (r *Registry) Hooks() []Hook {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return append([]Hook(nil), r.hooks...)
}
