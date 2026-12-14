package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// Erase schedule values (node_tenant_erase_schedules, 0084).
const (
	// EraseScheduleReasonStartOver is the only reason: the owner lost every
	// device and asked to start over.
	EraseScheduleReasonStartOver = "start_over"

	EraseScheduleScheduled = "scheduled"
	EraseScheduleCancelled = "cancelled"
	EraseScheduleConsumed  = "consumed"

	// What plainpost_set_tenant_erase_schedule answers.
	EraseScheduleSetCreated   = "created"
	EraseScheduleSetSame      = "same"
	EraseScheduleSetCancelled = "cancelled"
	EraseScheduleSetExists    = "exists"
	EraseScheduleSetErasing   = "erasing"
	EraseScheduleSetMissing   = "missing"

	// What plainpost_cancel_tenant_erase_schedule answers.
	EraseScheduleCancelCancelled = "cancelled"
	EraseScheduleCancelNone      = "none"
	EraseScheduleCancelConsumed  = "consumed"

	// Who cancels.
	EraseScheduleByDevice   = "device"
	EraseScheduleByOperator = "operator"
)

// TenantEraseSchedule is a tenant's scheduled erase (erase_schedule.v1). A
// cancelled one is kept, so a retried set of its ID is refused rather than
// revived.
type TenantEraseSchedule struct {
	ID                    uuid.UUID
	Reason, State         string
	ErasesAt, RequestedAt time.Time
	CancelledAt           *time.Time
}

// ErrEraseScheduleCancelled refuses a scheduled erase whose schedule is no
// longer in force: cancelled, replaced by another ID, or never set.
var ErrEraseScheduleCancelled = errors.New("tenant erase schedule is not in force")

const eraseScheduleCancelledMessage = "plainpost: erase schedule cancelled"

// SetTenantEraseSchedule sets tenant id's erase schedule and answers what
// plainpost_set_tenant_erase_schedule did (EraseScheduleSet*) with the
// stored schedule after it: created, or the same ID already scheduled (the
// stored erasesAt wins). Every other answer carries no schedule. Callers
// holding a TenantDirectory Forget the tenant afterwards.
func (r *Repository) SetTenantEraseSchedule(ctx context.Context, id tenant.ID, schedule uuid.UUID, reason string, erasesAt, now time.Time) (TenantEraseSchedule, string, error) {
	if id.IsZero() || schedule == uuid.Nil || reason != EraseScheduleReasonStartOver || erasesAt.IsZero() || now.IsZero() {
		return TenantEraseSchedule{}, "", errors.New("set tenant erase schedule: invalid tenant, schedule or time")
	}
	var outcome string
	if err := r.raw.QueryRow(ctx, "SELECT plainpost_set_tenant_erase_schedule($1, $2, $3, $4, $5)", id.String(), schedule.String(), reason, erasesAt.UTC(), now.UTC()).Scan(&outcome); err != nil {
		return TenantEraseSchedule{}, "", tenantDirectoryWriteError("set tenant erase schedule", err)
	}
	switch outcome {
	case EraseScheduleSetCreated, EraseScheduleSetSame:
	case EraseScheduleSetCancelled, EraseScheduleSetExists, EraseScheduleSetErasing, EraseScheduleSetMissing:
		return TenantEraseSchedule{}, outcome, nil
	default:
		return TenantEraseSchedule{}, "", errors.New("set tenant erase schedule: unknown outcome")
	}
	stored, found, err := r.TenantEraseSchedule(ctx, id)
	if err != nil {
		return TenantEraseSchedule{}, "", err
	}
	if !found || stored.ID != schedule {
		// A cancel or a purge between the two statements: the stored
		// schedule can't be read back, so the caller retries.
		return TenantEraseSchedule{}, "", errors.New("set tenant erase schedule: the schedule changed after it was set")
	}
	return stored, outcome, nil
}

// TenantEraseSchedule returns tenant id's erase schedule: the one in force,
// else the latest requested, in any state; false when it has none.
func (r *Repository) TenantEraseSchedule(ctx context.Context, id tenant.ID) (TenantEraseSchedule, bool, error) {
	if id.IsZero() {
		return TenantEraseSchedule{}, false, errors.New("tenant erase schedule: invalid tenant")
	}
	var schedule TenantEraseSchedule
	var scheduleID string
	err := r.raw.QueryRow(ctx, "SELECT schedule_id::text, reason, state, erases_at, requested_at, cancelled_at FROM plainpost_tenant_erase_schedule($1)", id.String()).
		Scan(&scheduleID, &schedule.Reason, &schedule.State, &schedule.ErasesAt, &schedule.RequestedAt, &schedule.CancelledAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return TenantEraseSchedule{}, false, nil
	}
	if err != nil {
		return TenantEraseSchedule{}, false, fmt.Errorf("tenant erase schedule: %w", normalizeNodeError(err))
	}
	if schedule.ID, err = uuid.Parse(scheduleID); err != nil {
		return TenantEraseSchedule{}, false, errors.New("tenant erase schedule: invalid schedule ID")
	}
	switch schedule.State {
	case EraseScheduleScheduled, EraseScheduleCancelled, EraseScheduleConsumed:
	default:
		return TenantEraseSchedule{}, false, errors.New("tenant erase schedule: unknown state")
	}
	schedule.ErasesAt, schedule.RequestedAt = schedule.ErasesAt.UTC(), schedule.RequestedAt.UTC()
	if schedule.CancelledAt != nil {
		cancelled := schedule.CancelledAt.UTC()
		schedule.CancelledAt = &cancelled
	}
	return schedule, true, nil
}

// CancelTenantEraseSchedule cancels tenant id's schedule in force, by
// EraseScheduleByDevice or EraseScheduleByOperator. It answers
// EraseScheduleCancelCancelled with the schedule it cancelled,
// EraseScheduleCancelNone (nothing was scheduled) or
// EraseScheduleCancelConsumed (the erase began, so it can no longer be
// stopped); only a cancel carries a schedule. Callers holding a
// TenantDirectory Forget the tenant afterwards.
func (r *Repository) CancelTenantEraseSchedule(ctx context.Context, id tenant.ID, by string, now time.Time) (TenantEraseSchedule, string, error) {
	if id.IsZero() || (by != EraseScheduleByDevice && by != EraseScheduleByOperator) || now.IsZero() {
		return TenantEraseSchedule{}, "", errors.New("cancel tenant erase schedule: invalid tenant, canceller or time")
	}
	var outcome string
	var scheduleID, reason, state *string
	var erasesAt, requestedAt, cancelledAt *time.Time
	if err := r.raw.QueryRow(ctx, "SELECT outcome, schedule_id::text, reason, state, erases_at, requested_at, cancelled_at FROM plainpost_cancel_tenant_erase_schedule($1, $2, $3)", id.String(), by, now.UTC()).
		Scan(&outcome, &scheduleID, &reason, &state, &erasesAt, &requestedAt, &cancelledAt); err != nil {
		return TenantEraseSchedule{}, "", tenantDirectoryWriteError("cancel tenant erase schedule", err)
	}
	switch outcome {
	case EraseScheduleCancelNone, EraseScheduleCancelConsumed:
		return TenantEraseSchedule{}, outcome, nil
	case EraseScheduleCancelCancelled:
	default:
		return TenantEraseSchedule{}, "", errors.New("cancel tenant erase schedule: unknown outcome")
	}
	if scheduleID == nil || reason == nil || state == nil || erasesAt == nil || requestedAt == nil || cancelledAt == nil {
		return TenantEraseSchedule{}, "", errors.New("cancel tenant erase schedule: partial schedule")
	}
	parsed, err := uuid.Parse(*scheduleID)
	if err != nil {
		return TenantEraseSchedule{}, "", errors.New("cancel tenant erase schedule: invalid schedule ID")
	}
	cancelled := cancelledAt.UTC()
	return TenantEraseSchedule{ID: parsed, Reason: *reason, State: *state, ErasesAt: erasesAt.UTC(), RequestedAt: requestedAt.UTC(), CancelledAt: &cancelled}, outcome, nil
}

// ErrEraseScheduled refuses a tenant export while an erase schedule is in
// force: a moved tenant arrives with none, so the operator cancels it, moves
// the tenant and sets a new schedule (a new ID) on the destination.
var ErrEraseScheduled = errors.New("tenant has an erase schedule in force")

// TenantEraseScheduled reports whether tenant id has an erase schedule in
// force.
func (r *Repository) TenantEraseScheduled(ctx context.Context, id tenant.ID) (bool, error) {
	schedule, found, err := r.TenantEraseSchedule(ctx, id)
	if err != nil {
		return false, err
	}
	return found && schedule.State == EraseScheduleScheduled, nil
}

// RequestScheduledTenantErase requests tenant id's erase on the
// precondition that schedule is in force, deciding it in the erase's own
// transaction: a scheduled schedule becomes consumed and the erase is
// requested as RequestTenantErase does; a schedule already consumed answers
// the existing receipt. A cancelled, replaced or missing schedule is
// ErrEraseScheduleCancelled and nothing is written. An unknown tenant is
// ErrTenantNotFound, the installation tenant ErrInstallationTenant. The due
// time is not checked: the operator owns it. Callers holding a
// TenantDirectory Forget the tenant afterwards.
func (r *Repository) RequestScheduledTenantErase(ctx context.Context, id tenant.ID, schedule uuid.UUID, now time.Time) (TenantErasure, error) {
	if id.IsZero() || schedule == uuid.Nil || now.IsZero() {
		return TenantErasure{}, errors.New("request scheduled tenant erase: invalid tenant, schedule or time")
	}
	erasure, found, err := scanTenantErasure(r.raw.QueryRow(ctx, "SELECT "+tenantErasureColumns+" FROM plainpost_request_scheduled_tenant_erase($1, $2, $3, $4 * interval '1 microsecond')",
		id.String(), schedule.String(), now.UTC(), TenantEraseProviderWindow.Microseconds()))
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "P0001" && pgError.Message == eraseScheduleCancelledMessage {
			return TenantErasure{}, ErrEraseScheduleCancelled
		}
		return TenantErasure{}, tenantDirectoryWriteError("request scheduled tenant erase", err)
	}
	if !found {
		return TenantErasure{}, ErrTenantNotFound
	}
	return erasure, nil
}
