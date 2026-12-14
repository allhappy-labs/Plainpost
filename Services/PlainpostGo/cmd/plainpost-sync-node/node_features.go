package main

import (
	"sort"

	"github.com/allhappy-labs/plainpost/services/internal/node/bulkmail"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/eraseauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduledmail"
	"github.com/allhappy-labs/plainpost/services/internal/node/snooze"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// nodeFeatures is the capability list GET /v1/capabilities reports. Each
// platform or feature plan appends its string when its Node side is
// assembled, keeping the list sorted (TestNodeFeaturesAreACanonicalCapabilityList).
// An app shows a Node-only feature only when its string is here (spec D5).
// mode is the process's tenancy: hosted.v1 is listed only in multi mode.
func nodeFeatures(mode tenant.Mode) []string {
	// rules.v1: devices sync rules here, the ingest hook and rules worker run them
	// (existing-mail requests included), and their results reach devices as status.
	// snooze.v1: the folder worker, return handler, wake hook and rescue sweep run here, and
	// the clients' acceptance test passed (snooze Task 11).
	// templates.v1: templates sync through user records (kind template.v1); the apps sync
	// and show them only for a Node that lists this string.
	// mail_deltas_wait.v1: POST /v1/mail/deltas holds an empty page for up to
	// waitMilliseconds until a projection change commits (Changes feed).
	// mail_deltas_calendar.v1: POST /v1/mail/deltas honors calendarFlags, marking
	// each upsert whose message has a calendar part (hasCalendarPart).
	// mail_unread_counts.v1: GET /v1/mail/unread-counts reports every provider
	// mailbox's unread count.
	// mail_unread_conversations.v1: GET /v1/mail/unread-counts/conversations reports
	// the same, each inbox with its unread conversations, the ones the push badge sums.
	// mail_mailbox_pages.v1: POST /v1/mail/mailbox-page pages one provider
	// mailbox's mail, newest first, below a device's edge (scroll past the window).
	// mail_view_pages.v1: POST /v1/mail/view-page pages a provider account's mail
	// that matches a view (flagged, unseen in a folder, of some threads), newest first.
	// draft_uploads.v1: drafts up to 35 MiB arrive as chunked draft uploads that a signed
	// save_draft names by digest, and held drafts that large are read back in chunks.
	// gmail_app_password.v1: POST /v1/mail/providers/gmail/password-import is served on
	// every Node, hosted (Gmail OAuth off) or self-hosted.
	// microsoft_oauth.v1: GET /v1/mail/providers/microsoft/capabilities and POST
	// .../authorize are served on every Node; the first says whether this Node has
	// its own Microsoft client.
	// search_settings.v1: GET and PUT /v1/search/settings read and change
	// whether the server keeps a body search index, with per-account
	// overrides, on every Node.
	// provider_search.v1: POST /v1/search also answers search v2, which
	// searches the text inside messages at the provider of every mail
	// account whose body index is off and says whether bodies were searched,
	// on every Node.
	// data_export.v1: GET /v1/account/data-export is the account's data as one bounded
	// document (records, pending jobs, mail accounts, search settings; no secrets or message
	// text), on every Node.
	// erase_authorization.v1: POST /v1/account/erase-authorization answers a member device
	// with an erase authorization the Node signs, on every Node.
	// user_records_cas.v1: a user-record put or delete may carry expectedRevision
	// (compare-and-set; a stale one answers 409 with the stored record) and scope
	// (member, or tenant: the tenant's own records), and a changes request scope,
	// on every Node.
	// conversation_objects.v1: POST /v1/conversation-objects/changes and /write serve
	// conversation objects (pins, read state, assignments, comments …) per scope, with
	// compare-and-set writes and a revision cursor, on every Node.
	// device_activity.v1: GET /v1/devices/activity says on which UTC day each member
	// device last had a signed request accepted, for the device list's "not seen" hint,
	// on every Node.
	features := append([]string{clientapi.ConversationObjectsCapability, clientapi.DataExportCapability, clientapi.DeviceActivityCapability, clientapi.DraftUploadsCapability, eraseauth.Capability, clientapi.GmailAppPasswordCapability, clientapi.MailDeltasCalendarCapability, clientapi.MailDeltasWaitCapability, clientapi.MailMailboxPagesCapability, clientapi.MailUnreadConversationsCapability, clientapi.MailUnreadCountsCapability, clientapi.MailViewPagesCapability, clientapi.MicrosoftOAuthCapability, clientapi.ProviderSearchCapability, "rules.v1", "scheduler.v1", clientapi.SearchSettingsCapability, "templates.v1", clientapi.UserRecordsCASCapability, "user_records.v1"}, scheduledmail.Capabilities...)
	features = append(features, snooze.Capabilities...)
	// bulk_mail_intents.v1: a bulk_mail job's payload may name up to 5000 Node message IDs (160 KiB), take
	// mark_read and mark_unread, and POST /v1/bulk-mail-jobs/read answers each message's outcome, on every Node.
	features = append(features, bulkmail.Capabilities...)
	// hosted.v1 (multi mode only): GET /v1/status carries "hosted" (the
	// tenant's state and scheduled dates), and schedule_job and
	// update_scheduled_job refuse while the tenant is paused or suspended.
	// erase_schedule.v1 (multi mode only, as hosted.v1): status's "hosted"
	// carries an erase scheduled over the tenant admin API, and any member
	// device cancels it with POST /v1/account/erase-schedule/cancel. A
	// single-mode Node has no admin listener, so it never holds a schedule.
	if mode == tenant.Multi {
		features = append(features, clientapi.EraseScheduleCapability, clientapi.HostedCapability)
	}
	sort.Strings(features)
	return features
}
