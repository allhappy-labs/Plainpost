package switcher

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The diagnosis facts (Swift NodeAccountSwitchDiagnosis): a short, stable code for each error a switch meets,
// whether waiting is enough (transient), and whether the app's message alone tells the user what to do. The
// words stay Swift's (decision 9), keyed by the code. A code names only the failed check or error case, never an
// address, a server name or a secret.

// AdmissionRefusal is NodeAttachAdmission.Refusal: which attach check refused.
type AdmissionRefusal string

const (
	RefusalSourceChanged       AdmissionRefusal = "source_changed"
	RefusalNodeAccountNotReady AdmissionRefusal = "node_account_not_ready"
	RefusalProviderKind        AdmissionRefusal = "provider_kind"
	RefusalIdentityMismatch    AdmissionRefusal = "identity_mismatch"
)

// MailboxProblem is NodeAttachAdmission.MailboxProblem.
type MailboxProblem string

const (
	MailboxCount           MailboxProblem = "count"
	MailboxOwner           MailboxProblem = "owner"
	MailboxRole            MailboxProblem = "role"
	MailboxHandle          MailboxProblem = "handle"
	MailboxDuplicateHandle MailboxProblem = "duplicate_handle"
	MailboxInbox           MailboxProblem = "inbox"
	MailboxDuplicateRole   MailboxProblem = "duplicate_role"
)

// InvalidMailboxes is the admission refusal for a folder list that fails a check.
func InvalidMailboxes(problem MailboxProblem) AdmissionRefusal {
	return AdmissionRefusal("invalid_mailboxes." + string(problem))
}

func (r AdmissionRefusal) Error() string { return "switcher: attach refused: " + string(r) }

// SessionError is NodeSessionBrokerError: no trusted, admitted Node to switch to.
type SessionError string

const (
	// ErrSessionUnavailable: the trust or the Node can't be read now (it heals by itself).
	ErrSessionUnavailable SessionError = "unavailable"
	// ErrNotAdmitted: the device isn't admitted read-write, or the trust moved during the attach.
	ErrNotAdmitted SessionError = "notAdmitted"
	// ErrNoActiveSession: no Node-account membership (a Direct device): Swift's admission check throws it, and
	// the switch stops at once (it isn't transient).
	ErrNoActiveSession SessionError = "noActiveSession"
	// ErrNoEnrolledNode: the verified trust names no Sync Node: stops at once, as in Swift.
	ErrNoEnrolledNode SessionError = "noEnrolledNode"
)

// ContextRefusal is VerifiedNodeAttachContextLoader.Refusal, for a Sessions.Trust that reports which check of
// the attach context refused (Swift's codes, bare). storedSessionMismatch and noTrustCommit heal on their own
// (ServiceNodeAccounts.healable): the switch reads them as ErrSessionUnavailable and waits. The others stop it.
type ContextRefusal string

const (
	RefusalNoMembership          ContextRefusal = "no_membership"
	RefusalNoDeviceIdentity      ContextRefusal = "no_device_identity"
	RefusalNoTrustCommit         ContextRefusal = "no_trust_commit"
	RefusalNoTrustedNode         ContextRefusal = "no_trusted_node"
	RefusalStoredSessionMismatch ContextRefusal = "stored_session_mismatch"
)

func (r ContextRefusal) Error() string { return "switcher: attach context refused: " + string(r) }

// healable is ServiceNodeAccounts.healable.
func (r ContextRefusal) healable() bool {
	return r == RefusalStoredSessionMismatch || r == RefusalNoTrustCommit
}

// HostError is a host request the switch made that failed (the app DB or the keychain unreadable while the
// device is locked, the host busy): it heals, as Swift's CocoaError/POSIXError and secretUnavailable do.
type HostError struct{ Err error }

func (e *HostError) Error() string { return "switcher: host: " + e.Err.Error() }
func (e *HostError) Unwrap() error { return e.Err }

// ErrSignInUnreadable: the host couldn't say whether this device holds an account's provider sign-in (a locked
// keychain). A release never guesses: it fails for that account and runs again later.
var ErrSignInUnreadable = errors.New("switcher: the account's sign-in couldn't be read")

func (e SessionError) Error() string { return "switcher: session " + string(e) }

// SwitchFailure is NodeAccountSwitch.Failure: the Node's catalog has no single copy of the account.
type SwitchFailure string

const (
	ErrAccountNotOnNode SwitchFailure = "account_not_on_node"
	ErrAmbiguousAccount SwitchFailure = "ambiguous_account"
)

func (e SwitchFailure) Error() string { return "switcher: " + string(e) }

// nodeAnswer is a Node's non-2xx answer as Swift's NodeSyncClient.map(_:) reads it into a NodeSyncClientError.
type nodeAnswer struct {
	// kind is notFound, conflict, invalidResponse or problem.
	kind     string
	category string // problem only: a known category, or "unknown"
	reason   string
}

// readAnswer is the classified answer (wire.NewResponseError is NodeSyncClient.map).
func readAnswer(problem *wire.ResponseError) nodeAnswer {
	return nodeAnswer{kind: problem.Kind, category: problem.Category, reason: problem.Reason}
}

// Code is NodeAccountSwitchDiagnosis.code(for:).
func Code(err error) string {
	var (
		admission AdmissionRefusal
		refusal   ContextRefusal
		session   SessionError
		failure   SwitchFailure
		problem   *wire.ResponseError
		host      *HostError
	)
	if reason, ok := sqlite.AsRefusal(err); ok {
		if reason == sqlite.RefusalInvalidMailSource {
			return "source.invalidSource"
		}
		return "store." + string(reason)
	}
	switch {
	case errors.As(err, &admission):
		return string(admission)
	case errors.As(err, &session):
		return "session." + string(session)
	case errors.As(err, &failure):
		return "switch." + string(failure)
	case errors.As(err, &refusal):
		if refusal.healable() {
			return "session." + string(ErrSessionUnavailable)
		}
		return string(refusal)
	case errors.As(err, &problem):
		answer := readAnswer(problem)
		if answer.kind != "problem" {
			return "node." + answer.kind
		}
		code := "node." + answer.category
		if answer.reason != "" {
			code += "." + answer.reason
		}
		return code
	case errors.Is(err, wire.ErrInvalid):
		return "node.invalidResponse"
	case errors.Is(err, ErrSignInUnreadable):
		return "host.signInUnreadable"
	case errors.Is(err, ErrServedByLiveNode):
		return "release.served_by_live_node"
	case errors.Is(err, ErrLiveNodeUnread):
		return "release.live_node_unread"
	case errors.As(err, &host):
		return "host.failed"
	case errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch), errors.Is(err, nodeclient.ErrApplicationResultUncertain):
		return "node.transportAfterDispatch"
	case errors.Is(err, nodeclient.ErrNodeUnreachable), errors.Is(err, nodeclient.ErrTransportFailure),
		errors.Is(err, nodeclient.ErrLaneSuspended), errors.Is(err, nodeclient.ErrLaneInvalidated):
		return "node.transport"
	case errors.Is(err, nodeclient.ErrAuthenticationRejected):
		return "node.unauthorized"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "node.cancelled"
	}
	if refusal := nodeclient.RefusalOf(err); refusal != "" {
		return "session.custody." + string(refusal)
	}
	return "unexpected"
}

// IsTransient is NodeAccountSwitchDiagnosis.isTransient: the switch may succeed later without the user doing
// anything (the Node catching up, a send going out, a dropped connection, a busy store, a locked device). Anything
// else, an error this list doesn't know included, stops automatic retries until the user moves the account again.
func IsTransient(err error) bool {
	if reason, ok := sqlite.AsRefusal(err); ok {
		switch reason {
		case sqlite.RefusalGenerationConflict, sqlite.RefusalDirectSendUnresolved, sqlite.RefusalNodeSendUnresolved,
			sqlite.RefusalOperationUnresolved:
			return true
		}
		return false
	}
	var (
		admission AdmissionRefusal
		refusal   ContextRefusal
		session   SessionError
		problem   *wire.ResponseError
		host      *HostError
	)
	switch {
	case errors.As(err, &admission):
		return admission == RefusalSourceChanged || admission == RefusalNodeAccountNotReady
	case errors.As(err, &refusal):
		return refusal.healable()
	case errors.As(err, &session):
		return session == ErrSessionUnavailable || session == ErrNotAdmitted
	case errors.As(err, &problem):
		answer := readAnswer(problem)
		return answer.kind == "conflict" || (answer.kind == "problem" && (answer.category == "unavailable" || answer.category == "conflict"))
	case nodeclient.RefusalOf(err) != "":
		return nodeclient.RefusalOf(err) == nodeclient.RefusalLaneSuspended || nodeclient.RefusalOf(err) == nodeclient.RefusalPendingMismatch
	case errors.Is(err, nodeclient.ErrNodeUnreachable), errors.Is(err, nodeclient.ErrTransportFailure),
		errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch), errors.Is(err, nodeclient.ErrApplicationResultUncertain),
		errors.Is(err, nodeclient.ErrLaneSuspended), errors.Is(err, nodeclient.ErrLaneInvalidated),
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return true
	case errors.Is(err, ErrSignInUnreadable), errors.As(err, &host), sqlite.IsBusy(err):
		// The device is locked or the database busy (Swift's secretUnavailable, CocoaError, POSIXError).
		return true
	}
	return false
}

// IsUserActionable is NodeAccountSwitchDiagnosis.isUserActionable: the app's message alone tells the user what to
// do; otherwise the app shows the code too (ReportCode).
func IsUserActionable(err error) bool {
	if reason, ok := sqlite.AsRefusal(err); ok {
		switch reason {
		case sqlite.RefusalGenerationConflict, sqlite.RefusalDirectSendUnresolved, sqlite.RefusalNodeSendUnresolved,
			sqlite.RefusalOperationUnresolved:
			return true
		}
		return false
	}
	var (
		admission AdmissionRefusal
		refusal   ContextRefusal
		session   SessionError
		failure   SwitchFailure
		problem   *wire.ResponseError
	)
	switch {
	case errors.As(err, &admission):
		return false
	case errors.As(err, &refusal):
		// A healable one reads as the session's unavailable (Swift rethrows it as NodeSessionBrokerError).
		return refusal.healable()
	case errors.As(err, &session), errors.As(err, &failure):
		return true
	case errors.As(err, &problem):
		answer := readAnswer(problem)
		return answer.kind != "invalidResponse" && !(answer.kind == "problem" && answer.category == "unknown")
	case errors.Is(err, wire.ErrInvalid):
		return false
	case errors.Is(err, ErrSignInUnreadable):
		// Swift's secretUnavailable: "unlock your device, then try again".
		return true
	case errors.Is(err, nodeclient.ErrNodeUnreachable), errors.Is(err, nodeclient.ErrTransportFailure),
		errors.Is(err, nodeclient.ErrTransportFailureAfterDispatch), errors.Is(err, context.Canceled),
		errors.Is(err, nodeclient.ErrAuthenticationRejected):
		return true
	}
	return false
}

// ReportCode is the code to show under a failed account's message, or "" when the message says enough.
func ReportCode(err error) string {
	if IsUserActionable(err) {
		return ""
	}
	return Code(err)
}

// logLine is a failed step's log line: its code only.
func logLine(stage string, err error) string {
	return fmt.Sprintf("move %s failed: %s transient=%t", stage, Code(err), IsTransient(err))
}

// normalized is NodeAccountSwitch.normalized (trimmed, lower-case) for comparing addresses as Swift's String ==
// does: canonical equivalents are equal, so both sides are NFC-normalised (an NFD address from one side matches
// the NFC one from the other). İ lowers to i̇ as Swift's lowercased() does.
func normalized(identity string) string {
	var builder strings.Builder
	for _, r := range strings.TrimSpace(identity) {
		if r == 'İ' {
			builder.WriteString("i̇")
			continue
		}
		builder.WriteRune(unicode.ToLower(r))
	}
	return norm.NFC.String(builder.String())
}

// sameAddress is Swift's normalized(a) == normalized(b).
func sameAddress(a, b string) bool { return normalized(a) == normalized(b) }
