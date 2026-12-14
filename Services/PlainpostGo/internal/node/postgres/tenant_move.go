package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// movingTenantMessage is the directory's refusal to change the row of a tenant that is being moved to another cell
// (migration 0116): its lifecycle, schedule, limits and erase all wait for the move to end.
const movingTenantMessage = "plainpost: moving tenant"

// ErrTenantMoving refuses a change to a tenant under a move's hold. It is not final: the same change is accepted
// once the move has ended, here or at the destination.
var ErrTenantMoving = errors.New("tenant is moving")

// ErrTenantNotMoving refuses a move's export, or the removal of its source, for a tenant without the move's hold:
// only a held tenant runs nothing and changes nothing, so only then is an archive the whole tenant (NL-3).
var ErrTenantNotMoving = errors.New("tenant is not being moved")

// ErrTenantStillRunning refuses the same for a held tenant that a runtime still holds (a live lease): its node has
// not stopped yet. The holder lets go within one lease term; the caller tries again.
var ErrTenantStillRunning = errors.New("tenant runtime is still running")

// TenantMove is a tenant's move hold as the directory has it.
type TenantMove struct {
	// Since is when the hold was set; nil when the tenant is not being moved.
	Since *time.Time
	// Running: a runtime holds a live lease on the tenant.
	Running bool
}

// Quiesced reports that the tenant is held and nothing runs it.
func (move TenantMove) Quiesced() bool { return move.Since != nil && !move.Running }

// QuiescedError is why a move's export or removal cannot proceed (ErrTenantNotMoving, ErrTenantStillRunning), nil
// when it can.
func (move TenantMove) QuiescedError() error {
	switch {
	case move.Since == nil:
		return ErrTenantNotMoving
	case move.Running:
		return ErrTenantStillRunning
	}
	return nil
}

// BeginTenantMove sets tenant id's move hold (it stays set when it already was). No runtime claims the tenant from
// then on and its holder lets it go; TenantMove says when that has happened. It returns ErrTenantNotFound for an
// unknown tenant, ErrInstallationTenant for the installation tenant, ErrTenantErasing for an erasing one and
// ErrEraseScheduled for one with an erase schedule in force (schedules do not travel with an archive).
// Callers holding a TenantDirectory Forget the tenant afterwards.
func (r *Repository) BeginTenantMove(ctx context.Context, id tenant.ID) error {
	return r.tenantMoveWrite(ctx, "begin tenant move", "SELECT plainpost_begin_tenant_move($1)", id, "moving")
}

// EndTenantMove clears tenant id's move hold (a tenant without one stays as it is): at the destination once the
// tenant is served there, or at the source to call the move off. The tenant is claimed and runs again.
func (r *Repository) EndTenantMove(ctx context.Context, id tenant.ID) error {
	return r.tenantMoveWrite(ctx, "end tenant move", "SELECT plainpost_end_tenant_move($1)", id, "ended")
}

func (r *Repository) tenantMoveWrite(ctx context.Context, operation, query string, id tenant.ID, done string) error {
	if r == nil || r.raw == nil || id.IsZero() {
		return errors.New(operation + ": invalid tenant or repository")
	}
	var answer string
	if err := r.raw.QueryRow(ctx, query, id.String()).Scan(&answer); err != nil {
		return fmt.Errorf("%s: %w", operation, normalizeNodeError(err))
	}
	switch answer {
	case done:
		return nil
	case "not_found":
		return ErrTenantNotFound
	case "installation":
		return ErrInstallationTenant
	case "erasing":
		return ErrTenantErasing
	case "scheduled":
		return ErrEraseScheduled
	}
	return fmt.Errorf("%s: unexpected answer %q", operation, answer)
}

// TenantMove reads tenant id's move hold and whether a runtime still holds the tenant; false for an unknown tenant.
func (r *Repository) TenantMove(ctx context.Context, id tenant.ID) (TenantMove, bool, error) {
	if r == nil || r.raw == nil || id.IsZero() {
		return TenantMove{}, false, errors.New("tenant move: invalid tenant or repository")
	}
	var move TenantMove
	err := r.raw.QueryRow(ctx, "SELECT moving_since, running FROM plainpost_tenant_move($1)", id.String()).Scan(&move.Since, &move.Running)
	if errors.Is(err, pgx.ErrNoRows) {
		return TenantMove{}, false, nil
	}
	if err != nil {
		return TenantMove{}, false, fmt.Errorf("tenant move: %w", normalizeNodeError(err))
	}
	return move, true, nil
}
