package authz

import (
	"net/http"
	"strings"
)

// Family is the problem family a route answers in, so a refusal reads like the
// route's other answers.
type Family uint8

const (
	// FamilyNodeSync answers node-sync problem documents (clientapi).
	FamilyNodeSync Family = iota + 1
	// FamilyCalendar answers the calendar family's problem documents.
	FamilyCalendar
	// FamilyTrust is the authenticated trust routes (accounttrust).
	FamilyTrust
	// FamilyCentralLink is the Central link routes (centrallink).
	FamilyCentralLink
)

// Route is one authenticated client route: a method, a path pattern and the act it
// performs. A pattern segment "{name}" matches one non-empty path segment.
type Route struct {
	Method  string
	Pattern string
	Act     Act
	Family  Family
}

// Routes is the static table of every authenticated client route (design §3.1). A
// route not in it is never decided for: a test fails when a served path has no
// entry here.
var Routes = []Route{
	// Node sync reads and the signed mutation lane.
	{http.MethodPost, "/v1/snapshot", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/deltas", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/search", ActMailRead, FamilyNodeSync},
	{http.MethodGet, "/v1/messages/{message}", ActMailRead, FamilyNodeSync},
	{http.MethodGet, "/v1/attachments/{attachment}", ActMailRead, FamilyNodeSync},
	{http.MethodGet, "/v1/drafts/{draft}", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/mutations", ActMailMutate, FamilyNodeSync},
	{http.MethodPost, "/v1/provider-sync", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/scheduled-jobs/read", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/bulk-mail-jobs/read", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/held-drafts/read", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/held-drafts/chunk", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/draft-uploads/read", ActDraftWrite, FamilyNodeSync},
	{http.MethodPost, "/v1/draft-uploads/chunk", ActDraftWrite, FamilyNodeSync},
	{http.MethodGet, "/v1/capabilities", ActDescribe, FamilyNodeSync},
	{http.MethodGet, "/v1/status", ActDescribe, FamilyNodeSync},

	// The person's records and settings.
	{http.MethodPost, "/v1/user-records/changes", ActMailRead, FamilyNodeSync},
	{http.MethodPut, "/v1/user-records/{kind}/{record}", ActSettingsChange, FamilyNodeSync},
	{http.MethodDelete, "/v1/user-records/{kind}/{record}", ActSettingsChange, FamilyNodeSync},
	{http.MethodGet, "/v1/search/settings", ActMailRead, FamilyNodeSync},

	// Conversation objects (conversation-objects-v1): reading is reading mail,
	// writing is a mail change; the service's scope check decides which objects.
	{http.MethodPost, "/v1/conversation-objects/changes", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/conversation-objects/write", ActMailChange, FamilyNodeSync},

	{http.MethodPut, "/v1/search/settings", ActSettingsChange, FamilyNodeSync},
	{http.MethodPost, "/v1/notifications/policy/read", ActMailRead, FamilyNodeSync},
	{http.MethodPut, "/v1/notifications/policy", ActSettingsChange, FamilyNodeSync},

	// Provider credentials and mailbox assignments.
	{http.MethodPost, "/v1/providers/google", ActProvidersConfigure, FamilyNodeSync},
	{http.MethodGet, "/v1/mailboxes/assignments", ActMailRead, FamilyNodeSync},
	{http.MethodPut, "/v1/mailboxes/assignments", ActProvidersConfigure, FamilyNodeSync},

	// Mail mode (/v1/mail/*).
	{http.MethodGet, "/v1/mail/capabilities", ActDescribe, FamilyNodeSync},
	{http.MethodGet, "/v1/mail/accounts", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/mail/snapshot", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/mail/mailbox-page", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/mail/view-page", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/mail/deltas", ActMailRead, FamilyNodeSync},
	{http.MethodGet, "/v1/mail/unread-counts", ActMailRead, FamilyNodeSync},
	{http.MethodGet, "/v1/mail/unread-counts/conversations", ActMailRead, FamilyNodeSync},
	{http.MethodPost, "/v1/mail/mirror/coordinates", ActMailRead, FamilyNodeSync},
	{http.MethodGet, "/v1/mail/messages/{mailbox}/{message}", ActMailRead, FamilyNodeSync},
	{http.MethodGet, "/v1/mail/attachments/{mailbox}/{attachment}", ActMailRead, FamilyNodeSync},
	{http.MethodGet, "/v1/mail/providers/google/capabilities", ActDescribe, FamilyNodeSync},
	{http.MethodGet, "/v1/mail/providers/microsoft/capabilities", ActDescribe, FamilyNodeSync},
	{http.MethodPost, "/v1/mail/providers/google/import", ActProvidersConfigure, FamilyNodeSync},
	{http.MethodPost, "/v1/mail/providers/google/authorize", ActProvidersConfigure, FamilyNodeSync},
	{http.MethodPost, "/v1/mail/providers/microsoft/authorize", ActProvidersConfigure, FamilyNodeSync},
	{http.MethodPost, "/v1/mail/providers/imap/import", ActProvidersConfigure, FamilyNodeSync},
	{http.MethodPost, "/v1/mail/providers/gmail/password-import", ActProvidersConfigure, FamilyNodeSync},
	{http.MethodPost, "/v1/mail/providers/remove", ActProvidersConfigure, FamilyNodeSync},

	// Calendar (/v1/calendar/*).
	{http.MethodGet, "/v1/calendar/capabilities", ActDescribe, FamilyCalendar},
	{http.MethodPost, "/v1/calendar/connections/read", ActMailRead, FamilyCalendar},
	{http.MethodPost, "/v1/calendar/connections/configure", ActProvidersConfigure, FamilyCalendar},
	{http.MethodPost, "/v1/calendar/connections/disconnect", ActProvidersConfigure, FamilyCalendar},
	{http.MethodPost, "/v1/calendar/window", ActMailRead, FamilyCalendar},
	{http.MethodPost, "/v1/calendar/event", ActMailRead, FamilyCalendar},
	{http.MethodPost, "/v1/calendar/invitations", ActMailRead, FamilyCalendar},
	{http.MethodPost, "/v1/calendar/operations/read", ActMailRead, FamilyCalendar},
	{http.MethodPost, "/v1/calendar/commands", ActCalendarChange, FamilyCalendar},

	// Trust and devices.
	{http.MethodGet, "/v1/trust/chain", ActTrustRead, FamilyTrust},
	{http.MethodGet, "/v1/trust/join-offers/{offer}", ActTrustRead, FamilyTrust},
	{http.MethodPost, "/v1/trust/commits", ActTrustChange, FamilyTrust},
	{http.MethodPost, "/v1/trust/recovery-confirm", ActTrustChange, FamilyTrust},
	{http.MethodPost, "/v1/trust/join-offers", ActTrustChange, FamilyTrust},
	{http.MethodGet, "/v1/node/descriptor", ActDescribe, FamilyTrust},
	{http.MethodGet, "/v1/devices/activity", ActTrustRead, FamilyNodeSync},

	// Central link and push.
	{http.MethodPost, "/v1/central/link-challenge", ActCentralLink, FamilyCentralLink},
	{http.MethodPut, "/v1/central/link", ActCentralLink, FamilyCentralLink},
	{http.MethodDelete, "/v1/central/link", ActCentralLink, FamilyCentralLink},
	{http.MethodPost, "/v1/central/link/deletion-order", ActTenantErase, FamilyCentralLink}, // only for an erase (owner, 2026-11-20)
	{http.MethodPut, "/v1/devices/self/push-token", ActPushToken, FamilyCentralLink},
	{http.MethodDelete, "/v1/devices/self/push-token", ActPushToken, FamilyCentralLink},

	// Tenant operations.
	{http.MethodGet, "/v1/account/data-export", ActAccountExport, FamilyNodeSync},
	{http.MethodPost, "/v1/operations/backup", ActBackup, FamilyNodeSync},
	{http.MethodPost, "/v1/operations/erase", ActTenantErase, FamilyNodeSync},
	{http.MethodPost, "/v1/account/erase-authorization", ActTenantErase, FamilyNodeSync},
	{http.MethodPost, "/v1/account/erase-schedule/cancel", ActEraseCancel, FamilyNodeSync},
}

// Unauthenticated lists the routes the HTTP server answers before authentication:
// they carry no principal and never reach the policy point. They are listed so the
// completeness test knows every served path.
var Unauthenticated = []Route{
	{Method: http.MethodPost, Pattern: "/v1/bootstrap/enrollment-presentation"},
	{Method: http.MethodPost, Pattern: "/v1/bootstrap/genesis"},
	{Method: http.MethodPost, Pattern: "/v1/join/requests"},
	{Method: http.MethodGet, Pattern: "/v1/join/requests/{request}"},
	{Method: http.MethodPost, Pattern: "/v1/recovery/chain"},
	{Method: http.MethodPost, Pattern: "/v1/recovery/use"},
}

// Lookup finds the route for method and path. A path the table doesn't name, or a
// method it doesn't name for that path, is not found: such a request reaches no
// service (the route answers its own 404 or 405).
func Lookup(method, path string) (Route, bool) {
	for _, route := range Routes {
		if route.Method == method && Matches(route.Pattern, path) {
			return route, true
		}
	}
	return Route{}, false
}

// Matches reports whether path matches pattern, segment by segment.
func Matches(pattern, path string) bool {
	if !strings.Contains(pattern, "{") {
		return pattern == path
	}
	want, got := strings.Split(pattern, "/"), strings.Split(path, "/")
	if len(want) != len(got) {
		return false
	}
	for index, segment := range want {
		if strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}") {
			if got[index] == "" {
				return false
			}
			continue
		}
		if segment != got[index] {
			return false
		}
	}
	return true
}
