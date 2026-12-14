package postgres

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// TenantRuntimeClaim is one tenant runtime lease a holder holds. Fence rises
// each time the lease changes hands, so a (holder, fence) pair names one
// tenure.
type TenantRuntimeClaim struct {
	Tenant tenant.ID
	Fence  int64
}

const (
	maxTenantRuntimeHolder  = 128
	maxTenantRuntimeAddress = 2048
)

// ClaimTenantRuntimes runs one lease round for holder (multi mode):
// it renews holder's live leases for ttl, drops those of erasing tenants, and
// claims at most min(maxNew, cap - held) free or expired tenants, where cap is
// the fair share counting holder among the live holders, as
// TenantRuntimeBalance counts them. It never sheds a lease. It returns every lease holder now holds, ordered by tenant. The
// tenants in exclude are shed: holder neither renews, claims nor returns them,
// so their leases lapse at expiry.
func (r *Repository) ClaimTenantRuntimes(ctx context.Context, holder, address string, ttl time.Duration, maxNew int, exclude []tenant.ID) ([]TenantRuntimeClaim, error) {
	return r.ClaimWantedTenantRuntimes(ctx, holder, address, ttl, maxNew, exclude, nil)
}

// ClaimWantedTenantRuntimes is ClaimTenantRuntimes that first claims the
// tenants in want that are free or expired, even past holder's fair share
// (0085): a device is waiting for them on this process. They count against
// maxNew and against the round's fair-share claims; an erasing or excluded
// tenant, or one another holder holds live, is never taken.
func (r *Repository) ClaimWantedTenantRuntimes(ctx context.Context, holder, address string, ttl time.Duration, maxNew int, exclude, want []tenant.ID) ([]TenantRuntimeClaim, error) {
	return r.claimTenantRuntimes(ctx, holder, address, ttl, maxNew, exclude, want, true)
}

// ClaimOnlyWantedTenantRuntimes is ClaimWantedTenantRuntimes without the
// fair-share claims (0086): holder renews its leases and takes the free tenants
// in want. A process that cannot activate uses it while another can.
func (r *Repository) ClaimOnlyWantedTenantRuntimes(ctx context.Context, holder, address string, ttl time.Duration, maxNew int, exclude, want []tenant.ID) ([]TenantRuntimeClaim, error) {
	return r.claimTenantRuntimes(ctx, holder, address, ttl, maxNew, exclude, want, false)
}

func (r *Repository) claimTenantRuntimes(ctx context.Context, holder, address string, ttl time.Duration, maxNew int, exclude, want []tenant.ID, fairShare bool) ([]TenantRuntimeClaim, error) {
	if err := validTenantRuntimeHolder(holder); err != nil {
		return nil, fmt.Errorf("claim tenant runtimes: %w", err)
	}
	if address == "" || len(address) > maxTenantRuntimeAddress || ttl < time.Microsecond || maxNew < 0 {
		return nil, errors.New("claim tenant runtimes: invalid address, ttl or limit")
	}
	excluded := make([]string, 0, len(exclude))
	for _, id := range exclude {
		excluded = append(excluded, id.String())
	}
	wanted := make([]string, 0, len(want))
	for _, id := range want {
		wanted = append(wanted, id.String())
	}
	rows, err := r.raw.Query(ctx, "SELECT tenant_id::text, fence FROM plainpost_claim_balanced_tenant_runtimes($1, $2, $3 * interval '1 microsecond', $4, $5::uuid[], $6::uuid[], $7)", holder, address, ttl.Microseconds(), maxNew, excluded, wanted, fairShare)
	if err != nil {
		return nil, fmt.Errorf("claim tenant runtimes: %w", normalizeNodeError(err))
	}
	claims, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (TenantRuntimeClaim, error) {
		var id string
		var claim TenantRuntimeClaim
		if err := row.Scan(&id, &claim.Fence); err != nil {
			return claim, err
		}
		parsed, err := tenant.ParseID(id)
		if err != nil {
			return claim, err
		}
		claim.Tenant = parsed
		return claim, nil
	})
	if err != nil {
		return nil, fmt.Errorf("claim tenant runtimes: %w", normalizeNodeError(err))
	}
	return claims, nil
}

// TenantRuntimeHeld reports whether holder still holds claim's lease: same
// fence, unexpired by the database's clock.
func (r *Repository) TenantRuntimeHeld(ctx context.Context, holder string, claim TenantRuntimeClaim) (bool, error) {
	if err := validTenantRuntimeHolder(holder); err != nil || claim.Tenant.IsZero() {
		return false, errors.New("tenant runtime held: invalid holder or tenant")
	}
	var held bool
	if err := r.raw.QueryRow(ctx, "SELECT plainpost_tenant_runtime_held($1, $2, $3)", holder, claim.Tenant.String(), claim.Fence).Scan(&held); err != nil {
		return false, fmt.Errorf("tenant runtime held: %w", normalizeNodeError(err))
	}
	return held, nil
}

// ReleaseTenantRuntime ends holder's tenure claim (tenant and fence) at once,
// so another process may claim the tenant in its next round. Another
// holder's lease, and a later tenure of holder's (a higher fence), are
// untouched.
func (r *Repository) ReleaseTenantRuntime(ctx context.Context, holder string, claim TenantRuntimeClaim) error {
	if err := validTenantRuntimeHolder(holder); err != nil || claim.Tenant.IsZero() {
		return errors.New("release tenant runtime: invalid holder or tenant")
	}
	if _, err := r.raw.Exec(ctx, "SELECT plainpost_release_tenant_runtime($1, $2, $3)", holder, claim.Tenant.String(), claim.Fence); err != nil {
		return fmt.Errorf("release tenant runtime: %w", normalizeNodeError(err))
	}
	return nil
}

// maxTenantRuntimeReleaseBatch bounds the tenures one ReleaseTenantRuntimes
// statement ends, so no statement holds thousands of lease row locks at once.
const maxTenantRuntimeReleaseBatch = 1024

// ReleaseTenantRuntimes is ReleaseTenantRuntime for many tenures of holder, in
// one statement per maxTenantRuntimeReleaseBatch tenures instead of one round
// trip each: a shutdown hands thousands of tenants over at once. Each tenure is
// ended exactly as ReleaseTenantRuntime ends it (same function, same holder and
// fence match), in tenant order, the order every claim locks lease rows in, so
// a batch never deadlocks with another process's claim. Another holder's lease,
// and a later tenure of holder's, are untouched. On an error the batches before
// it are released and the rest are not.
func (r *Repository) ReleaseTenantRuntimes(ctx context.Context, holder string, claims []TenantRuntimeClaim) error {
	if err := validTenantRuntimeHolder(holder); err != nil {
		return errors.New("release tenant runtimes: invalid holder")
	}
	sorted := slices.Clone(claims)
	for _, claim := range sorted {
		if claim.Tenant.IsZero() {
			return errors.New("release tenant runtimes: invalid tenant")
		}
	}
	slices.SortFunc(sorted, func(a, b TenantRuntimeClaim) int {
		return bytes.Compare(a.Tenant[:], b.Tenant[:])
	})
	for batch := range slices.Chunk(sorted, maxTenantRuntimeReleaseBatch) {
		tenants := make([]string, len(batch))
		fences := make([]int64, len(batch))
		for index, claim := range batch {
			tenants[index], fences[index] = claim.Tenant.String(), claim.Fence
		}
		// unnest yields the arrays in order (WITH ORDINALITY pins it), so the
		// rows are locked in tenant order.
		if _, err := r.raw.Exec(ctx, "SELECT plainpost_release_tenant_runtime($1, released.tenant_id, released.fence) FROM unnest($2::uuid[], $3::bigint[]) WITH ORDINALITY AS released(tenant_id, fence, position) ORDER BY released.position", holder, tenants, fences); err != nil {
			return fmt.Errorf("release tenant runtimes: %w", normalizeNodeError(err))
		}
	}
	return nil
}

// TenantRuntimeBalance is what a holder needs for its fair share: the
// tenants a claim may take (not erasing), the live holders (checked in or
// holding a live lease, the caller included) and the live leases the caller
// holds.
type TenantRuntimeBalance struct {
	Tenants int64
	Holders int64
	Held    int64
	// ReadyOthers are the live holders other than the caller that can activate
	// what they receive.
	ReadyOthers int64
	// FreeSample is a bounded sample, the lowest IDs, of the tenants a claim may
	// take that have no live holder.
	FreeSample []tenant.ID
}

// MaxTenantRuntimeCheckIn caps a check-in's ttl (0086 refuses more), so a
// wrong value cannot keep a dead process in everyone's fair share for long.
const MaxTenantRuntimeCheckIn = 5 * time.Minute

// TenantRuntimeBalance checks holder in for ttl and returns the cell's balance
// (0086). ready says holder can run what it receives: only then does it count
// in the others' fair share, even while it holds leases, so a process that
// cannot activate is no receiver. A process that holds no lease and is ready
// counts all the same. A zero ttl checks holder out (a process shutting down).
// Expired check-ins are dropped on every call.
func (r *Repository) TenantRuntimeBalance(ctx context.Context, holder string, ttl time.Duration, ready bool) (TenantRuntimeBalance, error) {
	if err := validTenantRuntimeHolder(holder); err != nil || ttl < 0 || ttl > MaxTenantRuntimeCheckIn || (ttl > 0 && ttl < time.Microsecond) {
		return TenantRuntimeBalance{}, errors.New("tenant runtime balance: invalid holder or ttl")
	}
	var balance TenantRuntimeBalance
	var sample []string
	if err := r.raw.QueryRow(ctx, "SELECT tenants, holders, held, ready_others, free_sample::text[] FROM plainpost_tenant_runtime_balance($1, $2 * interval '1 microsecond', $3)", holder, ttl.Microseconds(), ready).Scan(&balance.Tenants, &balance.Holders, &balance.Held, &balance.ReadyOthers, &sample); err != nil {
		return TenantRuntimeBalance{}, fmt.Errorf("tenant runtime balance: %w", normalizeNodeError(err))
	}
	for _, value := range sample {
		id, err := tenant.ParseID(value)
		if err != nil {
			return TenantRuntimeBalance{}, fmt.Errorf("tenant runtime balance: %w", err)
		}
		balance.FreeSample = append(balance.FreeSample, id)
	}
	return balance, nil
}

// TenantRuntimeHolder returns the cell address of id's live lease holder.
// found is false when no process holds the tenant.
func (r *Repository) TenantRuntimeHolder(ctx context.Context, id tenant.ID) (address string, found bool, err error) {
	if id.IsZero() {
		return "", false, errors.New("tenant runtime holder: invalid tenant")
	}
	err = r.raw.QueryRow(ctx, "SELECT address FROM plainpost_tenant_runtime_holder($1)", id.String()).Scan(&address)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("tenant runtime holder: %w", normalizeNodeError(err))
	}
	return address, true, nil
}

func validTenantRuntimeHolder(holder string) error {
	if holder == "" || len(holder) > maxTenantRuntimeHolder {
		return errors.New("invalid holder")
	}
	return nil
}
