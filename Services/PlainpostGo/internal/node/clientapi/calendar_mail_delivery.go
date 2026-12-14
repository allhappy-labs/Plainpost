package clientapi

import (
	"context"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/delivery"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// CalendarMailDelivery submits frozen calendar MIME through the currently
// mapped mailbox provider session (delivery.Mail). It never opens credentials
// or SMTP itself.
type CalendarMailDelivery = delivery.Mail

type calendarAssignmentReader interface {
	LoadMailboxAssignments(context.Context, identity.AccountID) ([]postgres.MailboxAssignment, error)
}

// ConfigureCalendarDelivery binds durable work to the live node account and the
// existing mailbox command owners. A removed mapping fails closed as
// remap-required; no browsing capability depends on this mutation binding.
func ConfigureCalendarDelivery(r *CalendarRuntime, a identity.AccountID, authority accounttrust.HeadReader, assignments calendarAssignmentReader, owners func() []*nodesession.Owner, ready func(context.Context) error) {
	if r == nil || r.Responses == nil || r.Worker == nil {
		return
	}
	check := func(ctx context.Context, account identity.AccountID, epoch uint64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if account != a || account.IsZero() || authority == nil || ready == nil {
			return calendar.ErrConflict
		}
		if e := ready(ctx); e != nil {
			return e
		}
		state, e := authority.Load(ctx)
		if e != nil {
			return e
		}
		if state.Checkpoint.Revision == 0 || len(state.CommitWire) == 0 {
			return calendar.ErrSchedulingUnavailable
		}
		if epoch == 0 || state.Checkpoint.Epoch.Uint64() != epoch {
			return calendar.ErrTrustChanged
		}
		return nil
	}
	current := func(box identity.LogicalMailboxID) *nodesession.Owner {
		if owners == nil {
			return nil
		}
		for _, owner := range owners() {
			if owner != nil && owner.LogicalMailbox() == box {
				return owner
			}
		}
		return nil
	}
	mapped := func(ctx context.Context, account identity.AccountID, box identity.LogicalMailboxID, from string) error {
		if assignments == nil || box == (identity.LogicalMailboxID{}) {
			return calendar.ErrRemapRequired
		}
		rows, e := assignments.LoadMailboxAssignments(ctx, account)
		if e != nil {
			return e
		}
		for _, row := range rows {
			if row.LogicalMailboxID != box {
				continue
			}
			// The responding identity must be the linked mailbox identity.
			if !strings.EqualFold(row.ProviderIdentity, from) {
				return calendar.ErrConflict
			}
			if current(box) == nil {
				return calendar.ErrRemapRequired
			}
			return nil
		}
		return calendar.ErrRemapRequired
	}
	r.Responses.Authority = func(ctx context.Context, account identity.AccountID, epoch uint64, c calendar.Connection, mail bool) error {
		if account != c.Account {
			return calendar.ErrConflict
		}
		if e := check(ctx, account, epoch); e != nil {
			return e
		}
		if mail {
			return mapped(ctx, account, c.SendingMailbox, c.AttendeeAddress)
		}
		return nil
	}
	if r.Reconciler != nil {
		r.Reconciler.Authority = func(ctx context.Context, c calendar.Connection) error {
			if authority == nil {
				return calendar.ErrConflict
			}
			state, e := authority.Load(ctx)
			if e != nil {
				return e
			}
			return check(ctx, c.Account, state.Checkpoint.Epoch.Uint64())
		}
	}
	r.Worker.Mail = CalendarMailDelivery{
		RecipientLimit: r.sendingLimits.RecipientsPerMessage,
		Fence: func(ctx context.Context, account identity.AccountID, box identity.LogicalMailboxID, from string) error {
			if e := check(ctx, account, calendar.TrustEpochFromContext(ctx)); e != nil {
				return e
			}
			return mapped(ctx, account, box, from)
		},
		WithSession: func(ctx context.Context, account identity.AccountID, box identity.LogicalMailboxID, fn func(provider.ProviderSession) error) error {
			if account != a {
				return calendar.ErrConflict
			}
			owner := current(box)
			if owner == nil {
				return calendar.ErrRemapRequired
			}
			return owner.WithMutation(ctx, func(s provider.ProviderSession) error {
				// The owner may have been replaced while waiting for its lane.
				if current(box) != owner {
					return &calendar.NotDispatchedError{Err: calendar.ErrRemapRequired}
				}
				return fn(s)
			})
		},
	}
}
