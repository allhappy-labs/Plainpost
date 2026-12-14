package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// TenantErasePhase is the last phase a tenant's erase reached
// (node_tenant_erasures.phase, 0080), in order: requested, workers_stopped,
// provider_drained, key_destroyed, purged.
type TenantErasePhase string

const (
	TenantEraseRequested       TenantErasePhase = "requested"
	TenantEraseWorkersStopped  TenantErasePhase = "workers_stopped"
	TenantEraseProviderDrained TenantErasePhase = "provider_drained"
	TenantEraseKeyDestroyed    TenantErasePhase = "key_destroyed"
	TenantErasePurged          TenantErasePhase = "purged"
)

var tenantErasePhases = []TenantErasePhase{TenantEraseRequested, TenantEraseWorkersStopped, TenantEraseProviderDrained, TenantEraseKeyDestroyed, TenantErasePurged}

// Valid reports whether p is one of the five phases.
func (p TenantErasePhase) Valid() bool {
	for _, phase := range tenantErasePhases {
		if p == phase {
			return true
		}
	}
	return false
}

// Next is the phase after p; false after purged.
func (p TenantErasePhase) Next() (TenantErasePhase, bool) {
	for index, phase := range tenantErasePhases {
		if p == phase && index+1 < len(tenantErasePhases) {
			return tenantErasePhases[index+1], true
		}
	}
	return "", false
}

// KeyDestroyed reports whether the tenant's key is gone: key_destroyed or
// purged.
func (p TenantErasePhase) KeyDestroyed() bool {
	return p == TenantEraseKeyDestroyed || p == TenantErasePurged
}

const (
	// TenantEraseProviderWindow is how long the erase waits for the provider
	// steps (snoozes, pending sends, Calendar revocation) before it destroys
	// the key regardless (decided 2026-10-27).
	TenantEraseProviderWindow = 24 * time.Hour
	// TenantErasePurgeWindow is the purge deadline after the key is gone.
	TenantErasePurgeWindow = 24 * time.Hour
)

// EraseReport counts what the provider steps of an erase did. It is stored
// as counts only.
type EraseReport struct {
	SnoozesReturned int `json:"snoozesReturned"`
	SnoozesFailed   int `json:"snoozesFailed"`
	SendsSaved      int `json:"sendsSaved"`
	SendsFailed     int `json:"sendsFailed"`
	CalendarRevoked int `json:"calendarRevoked"`
	CalendarFailed  int `json:"calendarFailed"`
}

func (r EraseReport) valid() bool {
	return r.SnoozesReturned >= 0 && r.SnoozesFailed >= 0 && r.SendsSaved >= 0 && r.SendsFailed >= 0 && r.CalendarRevoked >= 0 && r.CalendarFailed >= 0
}

// TenantErasure is one tenant's erase receipt. It outlives the tenant as its
// tombstone.
type TenantErasure struct {
	Tenant                tenant.ID
	Phase                 TenantErasePhase
	RequestedAt           time.Time
	ProviderDeadline      time.Time
	PurgeDeadline         *time.Time
	KeyDestroyConfirmedAt *time.Time
	KeyDestroyedAt        *time.Time
	PurgedAt              *time.Time
	Report                EraseReport
	// Fence is the claim this copy was read under (ClaimTenantErase).
	Fence int64
}

// ErrEraseClaimLost reports an erase advance whose claim moved on: another
// holder claimed it (a higher fence), it expired, or its phase changed.
var ErrEraseClaimLost = errors.New("tenant erase claim lost")

const tenantErasedMessage = "plainpost: tenant erased"

const eraseNotDrainedMessage = "plainpost: erase not drained"

// ErrEraseNotDrained refuses a key-destroyed confirmation before the erase
// reached provider_drained: until then it still needs the key.
var ErrEraseNotDrained = errors.New("tenant erase has not drained the provider yet")

// ErrTenantErased refuses to create a tenant under the ID of an erased one.
var ErrTenantErased = errors.New("tenant ID was erased")

const tenantErasureColumns = "tenant_id::text, phase, requested_at, provider_deadline, purge_deadline, key_destroy_confirmed_at, key_destroyed_at, purged_at, report, fence"

func scanTenantErasure(row pgx.Row) (TenantErasure, bool, error) {
	var erasure TenantErasure
	var id, phase string
	var report []byte
	err := row.Scan(&id, &phase, &erasure.RequestedAt, &erasure.ProviderDeadline, &erasure.PurgeDeadline, &erasure.KeyDestroyConfirmedAt,
		&erasure.KeyDestroyedAt, &erasure.PurgedAt, &report, &erasure.Fence)
	if errors.Is(err, pgx.ErrNoRows) {
		return TenantErasure{}, false, nil
	}
	if err != nil {
		return TenantErasure{}, false, normalizeNodeError(err)
	}
	if erasure.Tenant, err = tenant.ParseID(id); err != nil {
		return TenantErasure{}, false, errors.New("tenant erasure: invalid tenant")
	}
	erasure.Phase = TenantErasePhase(phase)
	if !erasure.Phase.Valid() {
		return TenantErasure{}, false, errors.New("tenant erasure: unknown phase")
	}
	if err := json.Unmarshal(report, &erasure.Report); err != nil || !erasure.Report.valid() {
		return TenantErasure{}, false, errors.New("tenant erasure: invalid report")
	}
	erasure.RequestedAt, erasure.ProviderDeadline = erasure.RequestedAt.UTC(), erasure.ProviderDeadline.UTC()
	for _, value := range []*time.Time{erasure.PurgeDeadline, erasure.KeyDestroyConfirmedAt, erasure.KeyDestroyedAt, erasure.PurgedAt} {
		if value != nil {
			*value = value.UTC()
		}
	}
	return erasure, true, nil
}

// RequestTenantErase requests tenant id's erase: in one transaction the
// receipt is written (phase requested, ProviderDeadline now +
// TenantEraseProviderWindow, no PurgeDeadline until key_destroyed) and the
// tenant becomes erasing. It is idempotent: a tenant that already has a
// receipt gets it back unchanged, a purged one included. An unknown tenant
// is ErrTenantNotFound, the installation tenant ErrInstallationTenant.
// Callers holding a TenantDirectory Forget the tenant afterwards.
func (r *Repository) RequestTenantErase(ctx context.Context, id tenant.ID, now time.Time) (TenantErasure, error) {
	if id.IsZero() || now.IsZero() {
		return TenantErasure{}, errors.New("request tenant erase: invalid tenant or time")
	}
	erasure, found, err := scanTenantErasure(r.raw.QueryRow(ctx, "SELECT "+tenantErasureColumns+" FROM plainpost_request_tenant_erase($1, $2, $3 * interval '1 microsecond')",
		id.String(), now.UTC(), TenantEraseProviderWindow.Microseconds()))
	if err != nil {
		return TenantErasure{}, tenantDirectoryWriteError("request tenant erase", err)
	}
	if !found {
		return TenantErasure{}, ErrTenantNotFound
	}
	return erasure, nil
}

// ConfirmTenantKeyDestroyed records Sync Control's confirmation that the
// external destroyer deleted tenant id's Transit key; the first confirmation
// stands. A tenant without a receipt is ErrTenantNotFound; an erase not yet
// at provider_drained is ErrEraseNotDrained.
func (r *Repository) ConfirmTenantKeyDestroyed(ctx context.Context, id tenant.ID, now time.Time) (TenantErasure, error) {
	if id.IsZero() || now.IsZero() {
		return TenantErasure{}, errors.New("confirm tenant key destroyed: invalid tenant or time")
	}
	erasure, found, err := scanTenantErasure(r.raw.QueryRow(ctx, "SELECT "+tenantErasureColumns+" FROM plainpost_confirm_tenant_key_destroyed($1, $2)", id.String(), now.UTC()))
	if err != nil {
		var pgError *pgconn.PgError
		if errors.As(err, &pgError) && pgError.Code == "P0001" && pgError.Message == eraseNotDrainedMessage {
			return TenantErasure{}, ErrEraseNotDrained
		}
		return TenantErasure{}, fmt.Errorf("confirm tenant key destroyed: %w", err)
	}
	if !found {
		return TenantErasure{}, ErrTenantNotFound
	}
	return erasure, nil
}

// ClaimTenantErase claims one unfinished erase for holder for ttl: of those
// nobody holds, whose claim expired or that holder holds, the one worked
// least recently, so erases take turns (FOR UPDATE SKIP LOCKED). Each claim
// raises the fence by one. false: there is nothing to claim.
func (r *Repository) ClaimTenantErase(ctx context.Context, holder string, ttl time.Duration) (TenantErasure, bool, error) {
	if err := validTenantRuntimeHolder(holder); err != nil || ttl < time.Microsecond {
		return TenantErasure{}, false, errors.New("claim tenant erase: invalid holder or ttl")
	}
	erasure, found, err := scanTenantErasure(r.raw.QueryRow(ctx, "SELECT "+tenantErasureColumns+" FROM plainpost_claim_tenant_erase($1, $2 * interval '1 microsecond')", holder, ttl.Microseconds()))
	if err != nil {
		return TenantErasure{}, false, fmt.Errorf("claim tenant erase: %w", err)
	}
	return erasure, found, nil
}

// AdvanceTenantErase moves e (read under holder's claim at e.Fence) from
// e.Phase to to, the same phase (recording report only) or the next one,
// storing report. It returns ErrEraseClaimLost when the claim moved on.
// Reaching key_destroyed sets KeyDestroyedAt to now and PurgeDeadline to now
// + TenantErasePurgeWindow; reaching purged sets PurgedAt and ends the
// claim.
//
// now is the saga's clock (the brief's signature takes none; the deadlines
// it sets are compared against that clock).
func (r *Repository) AdvanceTenantErase(ctx context.Context, holder string, e TenantErasure, to TenantErasePhase, report EraseReport, now time.Time) error {
	if err := validTenantRuntimeHolder(holder); err != nil || e.Tenant.IsZero() || !e.Phase.Valid() || !to.Valid() || !report.valid() || now.IsZero() {
		return errors.New("advance tenant erase: invalid erase, phase or report")
	}
	if next, _ := e.Phase.Next(); to != e.Phase && to != next {
		return errors.New("advance tenant erase: phases advance one at a time")
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		return fmt.Errorf("advance tenant erase: %w", err)
	}
	var advanced bool
	if err := r.raw.QueryRow(ctx, "SELECT plainpost_advance_tenant_erase($1, $2, $3, $4, $5, $6::jsonb, $7, $8 * interval '1 microsecond')",
		holder, e.Tenant.String(), e.Fence, string(e.Phase), string(to), string(encoded), now.UTC(), TenantErasePurgeWindow.Microseconds()).Scan(&advanced); err != nil {
		return fmt.Errorf("advance tenant erase: %w", normalizeNodeError(err))
	}
	if !advanced {
		return ErrEraseClaimLost
	}
	return nil
}

// RenewTenantErase extends holder's claim of e (at e.Fence) to ttl from now.
// ErrEraseClaimLost: the claim moved on.
func (r *Repository) RenewTenantErase(ctx context.Context, holder string, e TenantErasure, ttl time.Duration) error {
	if err := validTenantRuntimeHolder(holder); err != nil || e.Tenant.IsZero() || ttl < time.Microsecond {
		return errors.New("renew tenant erase: invalid holder, erase or ttl")
	}
	var renewed bool
	if err := r.raw.QueryRow(ctx, "SELECT plainpost_renew_tenant_erase($1, $2, $3, $4 * interval '1 microsecond')", holder, e.Tenant.String(), e.Fence, ttl.Microseconds()).Scan(&renewed); err != nil {
		return fmt.Errorf("renew tenant erase: %w", normalizeNodeError(err))
	}
	if !renewed {
		return ErrEraseClaimLost
	}
	return nil
}

// ReleaseTenantErase ends holder's claim of e (at e.Fence) at once.
func (r *Repository) ReleaseTenantErase(ctx context.Context, holder string, e TenantErasure) error {
	if err := validTenantRuntimeHolder(holder); err != nil || e.Tenant.IsZero() {
		return errors.New("release tenant erase: invalid holder or erase")
	}
	if _, err := r.raw.Exec(ctx, "SELECT plainpost_release_tenant_erase($1, $2, $3)", holder, e.Tenant.String(), e.Fence); err != nil {
		return fmt.Errorf("release tenant erase: %w", normalizeNodeError(err))
	}
	return nil
}

// TenantErasure returns tenant id's receipt; false when it has none.
func (r *Repository) TenantErasure(ctx context.Context, id tenant.ID) (TenantErasure, bool, error) {
	if id.IsZero() {
		return TenantErasure{}, false, errors.New("tenant erasure: invalid tenant")
	}
	erasure, found, err := scanTenantErasure(r.raw.QueryRow(ctx, "SELECT "+tenantErasureColumns+" FROM plainpost_tenant_erasure($1)", id.String()))
	if err != nil {
		return TenantErasure{}, false, fmt.Errorf("tenant erasure: %w", err)
	}
	return erasure, found, nil
}

// MaxErasuresListed caps TenantErasuresInPhase: the tenant admin's list.
const MaxErasuresListed = 1000

// TenantErasuresInPhase lists up to limit erase receipts in phase, oldest
// request first. Only Tenant, Phase and RequestedAt are set.
func (r *Repository) TenantErasuresInPhase(ctx context.Context, phase TenantErasePhase, limit int) ([]TenantErasure, error) {
	if !phase.Valid() || limit < 1 || limit > MaxErasuresListed {
		return nil, errors.New("tenant erasures in phase: invalid phase or limit")
	}
	rows, err := r.raw.Query(ctx, "SELECT tenant_id::text, phase, requested_at FROM plainpost_tenant_erasures_in_phase($1, $2)", string(phase), limit)
	if err != nil {
		return nil, fmt.Errorf("tenant erasures in phase: %w", normalizeNodeError(err))
	}
	defer rows.Close()
	erasures := []TenantErasure{}
	for rows.Next() {
		var id, listed string
		var erasure TenantErasure
		if err := rows.Scan(&id, &listed, &erasure.RequestedAt); err != nil {
			return nil, fmt.Errorf("tenant erasures in phase: %w", err)
		}
		parsed, err := tenant.ParseID(id)
		if err != nil {
			return nil, fmt.Errorf("tenant erasures in phase: %w", err)
		}
		erasure.Tenant, erasure.Phase = parsed, TenantErasePhase(listed)
		erasures = append(erasures, erasure)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("tenant erasures in phase: %w", normalizeNodeError(err))
	}
	return erasures, nil
}

// OverdueTenantErasures counts the erases overdue at now: key, those whose
// key is not destroyed keyGrace after their provider deadline; purge, those
// not purged past their purge deadline. Counts only, never a tenant.
func (r *Repository) OverdueTenantErasures(ctx context.Context, now time.Time, keyGrace time.Duration) (key, purge int, err error) {
	var keyCount, purgeCount int64
	if err := r.raw.QueryRow(ctx, "SELECT key_overdue, purge_overdue FROM plainpost_tenant_erasures_overdue($1, $2 * interval '1 microsecond')", now.UTC(), keyGrace.Microseconds()).Scan(&keyCount, &purgeCount); err != nil {
		return 0, 0, fmt.Errorf("overdue tenant erasures: %w", normalizeNodeError(err))
	}
	return int(keyCount), int(purgeCount), nil
}

// isTenantErased reports plainpost_create_tenant's refusal of an erased ID.
func isTenantErased(err error) bool {
	var pgError *pgconn.PgError
	return errors.As(err, &pgError) && pgError.Code == "P0001" && pgError.Message == tenantErasedMessage
}
