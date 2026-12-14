package clientapi

import (
	"context"
	"net/http"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// HostedCapability is listed only by a multi-mode (hosted) Node: GET
// /v1/status carries "hosted" (the tenant's state and scheduled dates), and
// scheduling refuses while the tenant is paused or suspended.
const HostedCapability = "hosted.v1"

// hostedStateUnknown is what status says when the tenant's record can't be read
// or written: the Node is hosted, and devices keep what they last read. Leaving
// "hosted" out would say the Node isn't hosted, and that a pause has ended.
const hostedStateUnknown tenant.Lifecycle = "unknown"

// HostedStatus is a hosted tenant's state as devices see it: status's
// "hosted" member. Display only.
type HostedStatus struct {
	State              tenant.Lifecycle
	PausesAt, ErasesAt *time.Time
	// EraseSchedule is the tenant's scheduled erase (erase_schedule.v1): set
	// only while its schedule is in force and the tenant is not erasing.
	// ErasesAt is the lifecycle's own, unrelated date.
	EraseSchedule *EraseSchedule
}

// EraseSchedule is a scheduled erase as status shows it: when it is due
// and why (EraseScheduleReasonStartOver).
type EraseSchedule struct {
	At     time.Time
	Reason string
}

// deviceState is what a device is told: an erasing tenant reads as
// suspended (the apps never learn of erasing from the Node; Sync Control
// tells the user), and shows no erase schedule, which can no longer be
// cancelled.
func (status HostedStatus) deviceState() HostedStatus {
	if status.State == tenant.Erasing {
		status.State = tenant.Suspended
		status.EraseSchedule = nil
	}
	return status
}

// HostedPolicy is what a hosted Node refuses that a self-hosted one serves.
// The zero value is the self-hosted Node: it refuses nothing.
type HostedPolicy struct {
	// RefuseGmailOAuth is PLAINPOST_NODE_GMAIL_OAUTH=off: the four Gmail OAuth
	// routes and PUT /v1/mailboxes/assignments (which promotes a pending
	// Gmail credential) refuse, and /v1/mail/capabilities reports
	// googleImport false. Calendar grants are guarded by
	// CalendarOAuthConfig.RefuseGmailScopes. A multi-mode (hosted) Node always
	// refuses: Gmail mail signs in with an app password there (owner ruling
	// 2026-11-20, issue #50; no CASA at launch), so the switch has no on path
	// for a tenant's mail.
	RefuseGmailOAuth bool
	// Lifecycle reads the tenant's lifecycle and scheduled dates from its
	// directory record (multi mode, cached for the directory TTL); nil in
	// single mode: always active, and status carries no "hosted".
	Lifecycle func(ctx context.Context) (HostedStatus, error)
	// Multi is multi-tenancy mode: POST /v1/operations/erase and /backup are
	// installation-wide, so they refuse. A cell is erased through its
	// runbook and backed up with pgBackRest.
	Multi bool
	// Credentials is what the tenant lets a mailbox credential open
	// (provider.CheckCredentialSubject, Protocol/oauth-v1
	// credential-subject-v1). The zero value is every tenant's today: a
	// Microsoft sign-in opens only the signed-in account's own mailbox.
	// SharedMailbox (shared_mailbox.v1, a team tenant's delegated Full Access)
	// is set by nothing yet: the Node learns its tenant's audience from Sync
	// Control in a later slice.
	Credentials provider.CredentialPolicy
	// CancelEraseSchedule cancels the tenant's scheduled erase for a member
	// device (POST /v1/account/erase-schedule/cancel, erase_schedule.v1):
	// "cancelled", or "none" when nothing is scheduled; ErrEraseUnderway
	// once the erase began. nil in single mode: the route does not exist.
	CancelEraseSchedule func(ctx context.Context) (string, error)
}

// status is the "hosted" member for GET /v1/status: nil in single mode, and
// state "unknown" when the lifecycle can't be read (it is display only; the
// status still answers).
func (p HostedPolicy) status(ctx context.Context) *HostedStatus {
	if p.Lifecycle == nil {
		return nil
	}
	status, err := p.Lifecycle(ctx)
	if err != nil {
		return &HostedStatus{State: hostedStateUnknown}
	}
	// The wire carries UTC seconds: a directory date with a fraction is
	// truncated, and anything still unwritable says unknown rather than
	// failing the status.
	status = status.deviceState()
	status.PausesAt, status.ErasesAt = truncatedSecond(status.PausesAt), truncatedSecond(status.ErasesAt)
	if status.EraseSchedule != nil {
		schedule := *status.EraseSchedule
		schedule.At = *truncatedSecond(&schedule.At)
		status.EraseSchedule = &schedule
	}
	if status.validate() != nil {
		return &HostedStatus{State: hostedStateUnknown}
	}
	return &status
}

func truncatedSecond(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	truncated := value.UTC().Truncate(time.Second)
	return &truncated
}

// schedulingKinds are the mutation kinds a paused or suspended tenant
// refuses. cancel_scheduled_job, every read and every mail mutation are
// still served.
var schedulingKinds = map[string]bool{"schedule_job": true, "update_scheduled_job": true}

// refuseScheduling answers 503 unavailable with reason hosted_paused or
// hosted_suspended for a scheduling operation while the tenant is not
// active, and 503 without a reason when its lifecycle can't be read. It
// runs before the operation reaches the service, so nothing is recorded.
func (p HostedPolicy) refuseScheduling(ctx context.Context, w http.ResponseWriter, kind string) bool {
	if p.Lifecycle == nil || !schedulingKinds[kind] {
		return false
	}
	status, err := p.Lifecycle(ctx)
	if err != nil {
		writeHTTPProblem(w, http.StatusServiceUnavailable, ProblemUnavailable)
		return true
	}
	switch status.deviceState().State {
	case tenant.Active:
		return false
	case tenant.Paused:
		writeHTTPProblemBecause(w, http.StatusServiceUnavailable, ProblemUnavailable, ReasonHostedPaused)
	default:
		writeHTTPProblemBecause(w, http.StatusServiceUnavailable, ProblemUnavailable, ReasonHostedSuspended)
	}
	return true
}

// gmailOAuthRoutes are the routes that take or use a Gmail OAuth grant.
var gmailOAuthRoutes = map[string]bool{
	"/v1/providers/google":                   true,
	"/v1/mail/providers/google/authorize":    true,
	"/v1/mail/providers/google/import":       true,
	"/v1/mail/providers/google/capabilities": true,
}

// refuseGmailOAuth answers 403 invalid_request with reason
// provider_method_unavailable when Gmail OAuth is off. Callers run it after
// method, content-type and admission checks and before decoding the body, so
// a refused request never reads a token or code.
func (p HostedPolicy) refuseGmailOAuth(w http.ResponseWriter) bool {
	if !p.RefuseGmailOAuth {
		return false
	}
	writeHTTPProblemBecause(w, http.StatusForbidden, ProblemInvalidRequest, ReasonProviderMethodUnavailable)
	return true
}

// errProviderMethodUnavailable is the service-level form of the same refusal.
func errProviderMethodUnavailable() error {
	return serviceProblemBecause(ProblemInvalidRequest, ReasonProviderMethodUnavailable)
}

// refuseInstallationOperation answers 403 invalid_request with reason
// provider_method_unavailable for the installation-wide erase and backup in
// multi mode. Callers run it after method, content-type and admission checks
// and before decoding the body.
func (p HostedPolicy) refuseInstallationOperation(w http.ResponseWriter) bool {
	if !p.Multi {
		return false
	}
	writeHTTPProblemBecause(w, http.StatusForbidden, ProblemInvalidRequest, ReasonProviderMethodUnavailable)
	return true
}
