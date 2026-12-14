package setup

import (
	"context"
	"errors"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/caldav"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
)

// Bounded connection-result failure codes.
const (
	// LimitCode: discovery found more calendars than one connection carries.
	LimitCode = "calendar_limit"
	// MetadataLimitCode: a within-bound catalog's prepared setup journal
	// exceeds the encrypted secret ceiling (for example very long names or hrefs).
	MetadataLimitCode = "calendar_metadata_limit"
)

// Failure codes for a provider exchange or discovery that did not complete.
// Each names what went wrong closely enough for the apps to say what to do.
const (
	// calendarAccessNotGrantedCode: Google's grant lacks the Calendar permissions
	// (a permission left unticked on Google's consent screen).
	calendarAccessNotGrantedCode = "access_not_granted"
	// calendarAuthorizationRejectedCode: Google refused the authorization code
	// (expired, already used, or for another redirect).
	calendarAuthorizationRejectedCode = "authorization_rejected"
	// calendarClientRejectedCode: Google refused the Node's OAuth client ID or secret.
	calendarClientRejectedCode = "client_rejected"
	// calendarAPIDisabledCode: the Google Calendar API is off for the Node's
	// Google Cloud project.
	calendarAPIDisabledCode = "api_disabled"
	// calendarAccessDeniedCode: the provider refused the credentials (CalDAV
	// username or password, or a Google account without calendar access).
	calendarAccessDeniedCode = "access_denied"
	// calendarUnreachableCode: the provider could not be reached or is busy.
	calendarUnreachableCode = "unreachable"
	// calendarAddressNotAllowedCode: the CalDAV address resolves to a private or
	// local network address the Node does not connect to.
	calendarAddressNotAllowedCode = "address_not_allowed"
	// calendarNotFoundCode: the CalDAV address answered, but not as a calendar server.
	calendarNotFoundCode = "no_calendars"
	// calendarProviderErrorCode: any other provider answer; the Node log names it.
	calendarProviderErrorCode = "provider_error"
	// OriginApprovalRequiredCode: the CalDAV server keeps the calendars on
	// another origin (iCloud's principal names a pNN-caldav.icloud.com home).
	// The result's approvalOrigin names it; the person approves it and the
	// setup is retried with it in approvedRedirectOrigins (CAL-5).
	OriginApprovalRequiredCode = "origin_approval_required"
	// AccountMismatchCode: a device's new Google Calendar grant is another
	// Google account's than the mail account's (SPEC-H 8.1); nothing is kept.
	AccountMismatchCode = "account_mismatch"
)

// ErrAccountMismatch is a Google Calendar grant for another Google account
// than the one the calendar's mail account is (AccountMismatchCode).
var ErrAccountMismatch = errors.New("google_calendar_account_mismatch")

// ApprovalOrigin is the origin an origin_approval_required failure asks the
// person to approve, or "".
func ApprovalOrigin(err error) string { return caldav.ForeignOrigin(err) }

// FailureCode classifies a definitive Prepare failure.
func FailureCode(err error) string {
	var api *google.APIError
	if errors.As(err, &api) {
		switch {
		case api.Code == google.CodeAuthorizationRejected:
			return calendarAuthorizationRejectedCode
		case api.Code == google.CodeClientRejected:
			return calendarClientRejectedCode
		case api.Code == google.CodeAPIDisabled:
			return calendarAPIDisabledCode
		case api.Code == google.CodeInsufficientScope:
			// The grant's token lacks the calendar scopes: a new consent fixes it.
			return calendarAccessNotGrantedCode
		case api.Status == 401 || api.Status == 403 && api.Code == "google_calendar_permission_denied":
			return calendarAccessDeniedCode
		case api.Status == 429 || api.Status >= 500 || api.Code == "google_calendar_backoff":
			return calendarUnreachableCode
		}
		return calendarProviderErrorCode
	}
	var backoff *caldav.BackoffError
	var uncertain *google.ExchangeUncertainError
	if errors.As(err, &backoff) || errors.As(err, &uncertain) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return calendarUnreachableCode
	}
	if errors.Is(err, caldav.ErrAddressDenied) {
		return calendarAddressNotAllowedCode
	}
	if caldav.ForeignOrigin(err) != "" {
		return OriginApprovalRequiredCode
	}
	if errors.Is(err, google.ErrMissingConsent) {
		return calendarAccessNotGrantedCode
	}
	if errors.Is(err, ErrAccountMismatch) {
		return AccountMismatchCode
	}
	if errors.Is(err, calendar.ErrNotFound) {
		return calendarNotFoundCode
	}
	switch err.Error() {
	case "google_calendar_transport_failed", "caldav_transport_failed", "caldav_read_failed", "caldav_dns_failed", "caldav_connect_failed":
		return calendarUnreachableCode
	case "caldav_http_401", "caldav_http_403":
		return calendarAccessDeniedCode
	case "caldav_expected_207", "caldav_expected_multistatus", "caldav_calendar_home_missing", "caldav_missing_discovery_resource",
		"caldav_wrong_discovery_resource", "caldav_ambiguous_discovery_resource", "caldav_http_400", "caldav_http_405", "caldav_http_501":
		return calendarNotFoundCode
	}
	return calendarProviderErrorCode
}

// FailureCause is the provider's bounded reason for the Node log.
// Provider adapters report stable codes, never bodies, tokens or passwords.
func FailureCause(err error) string {
	cause := err.Error()
	var api *google.APIError
	if errors.As(err, &api) {
		cause = fmt.Sprintf("%s (HTTP %d)", api.Code, api.Status)
	}
	if len(cause) > 160 {
		cause = cause[:160]
	}
	return cause
}
