package postgres

import (
	"context"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// OperationalCounts are the aggregate states an operator alerts on (OPS-6):
// counts only, never an account, mailbox, job or tenant. Under row-level
// security they cover the context's tenant (single mode: the installation).
type OperationalCounts struct {
	// ScheduledJobs counts jobs by state ("scheduled", "running", "failed") and kind.
	ScheduledJobs map[[2]string]int
	// StuckRunning counts running jobs whose lease ended before stuckBefore.
	StuckRunning int
	// OutboxPending counts notification envelopes not yet completed.
	OutboxPending int
}

// OperationalCounts reads the counts in one read-only pass.
func (repository *Repository) OperationalCounts(ctx context.Context, stuckBefore time.Time) (OperationalCounts, error) {
	if repository == nil || repository.pool == nil || ctx == nil {
		return OperationalCounts{}, mail.ErrConflict
	}
	counts := OperationalCounts{ScheduledJobs: map[[2]string]int{}}
	rows, err := repository.pool.Query(ctx, `SELECT state, kind, count(*) FROM node_scheduled_jobs
		WHERE state IN ('scheduled','running','failed') GROUP BY 1, 2`)
	if err != nil {
		return OperationalCounts{}, normalizeNodeError(err)
	}
	for rows.Next() {
		var state, kind string
		var count int
		if err := rows.Scan(&state, &kind, &count); err != nil {
			rows.Close()
			return OperationalCounts{}, normalizeNodeError(err)
		}
		counts.ScheduledJobs[[2]string{state, kind}] += count
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return OperationalCounts{}, normalizeNodeError(err)
	}
	if err := repository.pool.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM node_scheduled_jobs WHERE state = 'running' AND lease_until < $1),
			(SELECT count(*) FROM node_notification_envelopes WHERE completed_at IS NULL)`, stuckBefore.UTC()).Scan(&counts.StuckRunning, &counts.OutboxPending); err != nil {
		return OperationalCounts{}, normalizeNodeError(err)
	}
	return counts, nil
}

// CellOperationalCounts reads OperationalCounts and the mailbox sync counts
// summed over every tenant of the database, for a multi-mode process's
// /metrics (OPS-6). It calls the SECURITY DEFINER aggregate
// plainpost_cell_operational_counts (0103) on the raw pool, with no tenant
// set: row-level security would confine a runtime-role query to one tenant.
// The answer holds counts only. The mailbox summary carries no tags: Blocked
// and Retrying each hold one total under "all", and Downloads is empty.
func (r *Repository) CellOperationalCounts(ctx context.Context, stuckBefore time.Time) (OperationalCounts, MailboxSyncSummary, error) {
	if r == nil || r.raw == nil || ctx == nil {
		return OperationalCounts{}, MailboxSyncSummary{}, mail.ErrConflict
	}
	rows, err := r.raw.Query(ctx, "SELECT metric, state, kind, count FROM plainpost_cell_operational_counts($1)", stuckBefore.UTC())
	if err != nil {
		return OperationalCounts{}, MailboxSyncSummary{}, normalizeNodeError(err)
	}
	defer rows.Close()
	counts := OperationalCounts{ScheduledJobs: map[[2]string]int{}}
	summary := MailboxSyncSummary{Blocked: map[string]int{}, Retrying: map[string]int{}}
	for rows.Next() {
		var metric, state, kind string
		var count int
		if err := rows.Scan(&metric, &state, &kind, &count); err != nil {
			return OperationalCounts{}, MailboxSyncSummary{}, normalizeNodeError(err)
		}
		switch metric {
		case "scheduled_jobs":
			counts.ScheduledJobs[[2]string{state, kind}] += count
		case "scheduled_jobs_stuck_running":
			counts.StuckRunning += count
		case "notification_outbox_pending":
			counts.OutboxPending += count
		case "sync_mailboxes":
			summary.Total += count
			switch state {
			case "blocked":
				summary.Blocked["all"] += count
			case "retrying":
				summary.Retrying["all"] += count
			}
		case "sync_mailboxes_baseline_incomplete":
			summary.BaselineIncomplete += count
		}
	}
	if err := rows.Err(); err != nil {
		return OperationalCounts{}, MailboxSyncSummary{}, normalizeNodeError(err)
	}
	return counts, summary, nil
}
