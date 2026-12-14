package ffi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The sync-state requests (P5-r5): an account's sync preferences and mailbox modes, and accounts' sync state (their
// mailbox states, when their source changed mode, when their Node mirror bootstrap moved). The sources themselves
// are MailSources (reads_changes.go). Both answer rows as stored; Swift applies its defaults and rules.

func init() {
	registerRead(readSpec{
		Kind:        api.SyncPreferencesKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.SyncPreferences != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			preferences, modes, err := db.StoredSyncPreferences(ctx, r.SyncPreferences.AccountID)
			if err != nil {
				return api.Result{}, err
			}
			result := &api.SyncPreferencesResult{Mailboxes: make([]api.MailboxSyncModeRow, len(modes))}
			if preferences != nil {
				result.Preferences = &api.StoredSyncPreferences{
					DownloadCompleteHistory:   preferences.DownloadCompleteHistory,
					RecentMessageLimit:        preferences.RecentMessageLimit,
					RealTimeMonitoringEnabled: preferences.RealTimeMonitoringEnabled,
					KeepDays:                  preferences.KeepDays,
				}
			}
			for i, m := range modes {
				result.Mailboxes[i] = api.MailboxSyncModeRow{MailboxPath: m.MailboxPath, Mode: m.Mode}
			}
			return api.Result{SyncPreferencesResult: result}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.SyncStatusKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.SyncStatus != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			states, err := db.SyncStatus(ctx, r.SyncStatus.AccountIDs)
			if err != nil {
				return api.Result{}, err
			}
			accounts := make([]api.AccountSyncState, len(states))
			for i, s := range states {
				mailboxes := make([]api.MailboxSyncStateRow, len(s.Mailboxes))
				for j, m := range s.Mailboxes {
					mailboxes[j] = api.MailboxSyncStateRow(m)
				}
				accounts[i] = api.AccountSyncState{AccountID: s.AccountID, SourceChangedAt: s.SourceChangedAt,
					MirrorBootstrapUpdatedAt: s.MirrorBootstrapUpdatedAt, MirrorBootstrapComplete: s.MirrorBootstrapComplete,
					MirrorBootstrapEverComplete: s.MirrorBootstrapEverComplete, MirrorWindowFilled: s.MirrorWindowFilled, Mailboxes: mailboxes}
				if s.MirrorListedCount > 0 {
					count := s.MirrorListedCount
					accounts[i].MirrorListedCount = &count
				}
				accounts[i].Health, accounts[i].Activity = syncHealthResult(s.Health)
			}
			return api.Result{SyncStatusResult: &api.SyncStatusResult{Accounts: accounts}}, nil
		},
	})
}

// syncHealthResult is the engine's record as SyncStatus answers it: the health, and the running pass's activity.
func syncHealthResult(record *sqlite.SyncHealthRecord) (*api.SyncHealth, *api.SyncActivity) {
	if record == nil {
		return nil, nil
	}
	var activity *api.SyncActivity
	if a := record.Activity; a != nil {
		activity = &api.SyncActivity{MailboxPath: truncate(a.MailboxPath, api.SyncActivityMailboxPathMaxLength),
			Kind: api.SyncActivityKind(a.Kind), StartedAt: a.StartedAt}
		if a.MailboxName != "" {
			name := truncate(a.MailboxName, api.SyncActivityMailboxNameMaxLength)
			activity.MailboxName = &name
		}
	}
	if record.State == "" {
		return nil, activity
	}
	health := &api.SyncHealth{State: api.SyncHealthState(record.State), UpdatedAt: record.UpdatedAt}
	if record.Since > 0 {
		health.Since = &record.Since
	}
	if record.Failures > 0 {
		failures := int64(record.Failures)
		health.Failures = &failures
	}
	if record.Problem != "" {
		problem := api.SyncHealthProblem(record.Problem)
		health.Problem = &problem
	}
	if record.Reason != "" {
		reason := truncate(record.Reason, api.SyncHealthReasonMaxLength)
		health.Reason = &reason
	}
	if record.Action != "" {
		action := api.SyncHealthAction(record.Action)
		health.Action = &action
	}
	if record.NextRetryAt > 0 {
		health.NextRetryAt = &record.NextRetryAt
	}
	if record.LastSuccessAt > 0 {
		health.LastSuccessAt = &record.LastSuccessAt
	}
	return health, activity
}
