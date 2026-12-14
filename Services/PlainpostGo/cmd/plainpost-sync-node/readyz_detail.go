package main

import (
	"context"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesync "github.com/allhappy-labs/plainpost/services/internal/node/sync"
)

// nodeReadyDetail is the admin /readyz body. It carries stage names, closed
// error classes, counts and tags only: never an account, mailbox or host.
type nodeReadyDetail struct {
	Ready           bool                 `json:"ready"`
	FailedStage     string               `json:"failed_stage,omitempty"`
	ErrorClass      string               `json:"error_class,omitempty"`
	Since           string               `json:"since,omitempty"`
	LivenessFailing bool                 `json:"liveness_failing"`
	Runtime         nodeRuntimeDetail    `json:"runtime"`
	Mailboxes       *nodeMailboxDetail   `json:"mailboxes,omitempty"`
	MailboxesError  string               `json:"mailboxes_error,omitempty"`
	Doctor          *startupDoctorReport `json:"doctor,omitempty"`
}

type nodeRuntimeDetail struct {
	Started         bool `json:"started"`
	Running         bool `json:"running"`
	RecoveryBlocked bool `json:"recovery_blocked"`
	Unconfigured    bool `json:"unconfigured"`
}

type nodeMailboxDetail struct {
	Total              int                `json:"total"`
	BaselineIncomplete int                `json:"baseline_incomplete"`
	Blocked            map[string]int     `json:"blocked"`
	Retrying           map[string]int     `json:"retrying"`
	IMAPDownload       nodeDownloadDetail `json:"imap_download_24h"`
}

// nodeDownloadDetail sums the mail accounts' IMAP downloads over the last 24
// hours: the busiest account, all of them, and how many reached the daily
// budget that pauses their first syncs. It names no account.
type nodeDownloadDetail struct {
	MaxAccountMB     uint64 `json:"max_account_mb"`
	TotalMB          uint64 `json:"total_mb"`
	AccountsAtBudget int    `json:"accounts_at_budget"`
}

func downloadDetail(rows []nodepostgres.ProviderDownloadRow, configuredBudget uint64) nodeDownloadDetail {
	var detail nodeDownloadDetail
	var total uint64
	for _, row := range rows {
		total += row.Bytes
		detail.MaxAccountMB = max(detail.MaxAccountMB, row.Bytes>>20)
		if budget := nodesync.DailyDownloadBudget(configuredBudget, provider.ProviderKind(row.Provider)); budget != 0 && row.Bytes >= budget {
			detail.AccountsAtBudget++
		}
	}
	detail.TotalMB = total >> 20
	return detail
}

type mailboxSummarySource func(context.Context) (nodepostgres.MailboxSyncSummary, error)

// observeMailboxes adds the mailbox sync summary to the readiness detail once
// the Node's repository is open.
func (status *nodeStartupStatus) observeMailboxes(source mailboxSummarySource) {
	if status == nil || source == nil {
		return
	}
	status.mu.Lock()
	status.mailboxes = source
	status.mu.Unlock()
}

// observeDownloadBudget records the configured daily IMAP download budget
// (zero keeps each provider's default) the readiness detail compares with.
func (status *nodeStartupStatus) observeDownloadBudget(configured uint64) {
	if status == nil {
		return
	}
	status.mu.Lock()
	status.configuredDownloadBudget = configured
	status.mu.Unlock()
}

func (status *nodeStartupStatus) downloadBudget() uint64 {
	if status == nil {
		return 0
	}
	status.mu.Lock()
	defer status.mu.Unlock()
	return status.configuredDownloadBudget
}

// observeDoctor adds the startup doctor's report to the readiness detail.
func (status *nodeStartupStatus) observeDoctor(report startupDoctorReport) {
	if status == nil {
		return
	}
	status.mu.Lock()
	status.doctor = &report
	status.mu.Unlock()
}

// ReadyDetail is httpserver.Dependencies.ReadyDetail for the admin listener.
// A failing mailbox summary is reported as unavailable, never as an error of
// the probe itself.
func (status *nodeStartupStatus) ReadyDetail(ctx context.Context, ready bool) any {
	snapshot := status.snapshot()
	detail := nodeReadyDetail{
		Ready:           ready,
		LivenessFailing: snapshot.Stalled,
		Runtime: nodeRuntimeDetail{
			Started: snapshot.Runtime.Started, Running: snapshot.Runtime.Running,
			RecoveryBlocked: snapshot.Runtime.RecoveryBlocked, Unconfigured: snapshot.Runtime.Unconfigured,
		},
	}
	if snapshot.Failed {
		detail.FailedStage, detail.ErrorClass = snapshot.Stage, snapshot.Class
		detail.Since = snapshot.Since.UTC().Format(time.RFC3339)
	}
	var source mailboxSummarySource
	if status != nil {
		status.mu.Lock()
		source, detail.Doctor = status.mailboxes, status.doctor
		status.mu.Unlock()
	}
	if source != nil {
		summary, err := source(ctx)
		if err != nil {
			detail.MailboxesError = "unavailable"
		} else {
			detail.Mailboxes = &nodeMailboxDetail{Total: summary.Total, BaselineIncomplete: summary.BaselineIncomplete, Blocked: summary.Blocked, Retrying: summary.Retrying, IMAPDownload: downloadDetail(summary.Downloads, status.downloadBudget())}
		}
	}
	return detail
}
