package main

import "github.com/allhappy-labs/plainpost/services/internal/node/clientapi"

// Every interface internal/node/clientapi asserts on its HTTP service
// (dependencies.Service.(X)). A missing forwarder on *nodeClientAPI answers 503 on
// the real Node although the stable service implements it, so each one is pinned
// here at compile time, and the routes are exercised in node_client_api_routes_test.go.
var (
	_ clientapi.HTTPService               = (*nodeClientAPI)(nil)
	_ clientapi.MailModeService           = (*nodeClientAPI)(nil)
	_ clientapi.MailScopedReadService     = (*nodeClientAPI)(nil)
	_ clientapi.MailUnreadCountsService   = (*nodeClientAPI)(nil)
	_ clientapi.MailboxPageService        = (*nodeClientAPI)(nil)
	_ clientapi.ViewPageService           = (*nodeClientAPI)(nil)
	_ clientapi.CapabilitiesService       = (*nodeClientAPI)(nil)
	_ clientapi.ProviderSyncService       = (*nodeClientAPI)(nil)
	_ clientapi.NotificationPolicyService = (*nodeClientAPI)(nil)
	_ clientapi.DraftStateReader          = (*nodeClientAPI)(nil)
	_ clientapi.CalendarService           = (*nodeClientAPI)(nil)
	_ clientapi.ScheduledJobReader        = (*nodeClientAPI)(nil)
	_ clientapi.BulkMailJobReader         = (*nodeClientAPI)(nil)
	_ clientapi.UserRecordService         = (*nodeClientAPI)(nil)
	_ clientapi.HeldDraftReader           = (*nodeClientAPI)(nil)
	_ clientapi.SearchSettingsService     = (*nodeClientAPI)(nil)
	_ clientapi.DataExportService         = (*nodeClientAPI)(nil)
	_ clientapi.SearchV2Service           = (*nodeClientAPI)(nil)
)
