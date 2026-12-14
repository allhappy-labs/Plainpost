// Package vocabulary defines the closed semantic values shared below the
// provider and mail packages. It deliberately imports neither package, so
// durable mail records and Task 4 can use the same types without a cycle.
package vocabulary

// OperationKind describes the one provider mutation semantic being journaled.
type OperationKind string

const (
	OperationSetFlags  OperationKind = "set_flags"
	OperationSetLabels OperationKind = "set_labels"
	OperationMove      OperationKind = "move"
	OperationDelete    OperationKind = "delete"
	OperationAppend    OperationKind = "append"
	OperationSubmit    OperationKind = "submit"
)

func (kind OperationKind) Valid() bool {
	switch kind {
	case OperationSetFlags, OperationSetLabels, OperationMove, OperationDelete, OperationAppend, OperationSubmit:
		return true
	default:
		return false
	}
}

// ErrorTag is the closed, stable provider failure vocabulary persisted by
// checkpoint backoff. It is not an adapter error string or a transport cause.
type ErrorTag string

const (
	ErrorInvalid        ErrorTag = "invalid"
	ErrorUnsupported    ErrorTag = "unsupported"
	ErrorAuthentication ErrorTag = "authentication"
	ErrorPermission     ErrorTag = "permission"
	ErrorNotFound       ErrorTag = "not_found"
	ErrorConflict       ErrorTag = "conflict"
	ErrorRateLimited    ErrorTag = "rate_limited"
	ErrorUnavailable    ErrorTag = "unavailable"
	ErrorProtocol       ErrorTag = "protocol"
	ErrorTLS            ErrorTag = "tls"
	ErrorResourceLimit  ErrorTag = "resource_limit"
	ErrorClosed         ErrorTag = "closed"
)

func (tag ErrorTag) Valid() bool {
	switch tag {
	case ErrorInvalid, ErrorUnsupported, ErrorAuthentication, ErrorPermission, ErrorNotFound, ErrorConflict, ErrorRateLimited, ErrorUnavailable, ErrorProtocol, ErrorTLS, ErrorResourceLimit, ErrorClosed:
		return true
	default:
		return false
	}
}

// SentCopyState records only the closed submit/Sent observation state.
type SentCopyState string

const (
	SentCopyNotApplicable   SentCopyState = "not_applicable"
	SentCopyProviderManaged SentCopyState = "provider_managed"
	SentCopyAppended        SentCopyState = "appended"
	SentCopyObserved        SentCopyState = "observed"
	SentCopyMissing         SentCopyState = "missing"
	SentCopyUnknown         SentCopyState = "unknown"
)

func (state SentCopyState) Valid() bool {
	switch state {
	case SentCopyNotApplicable, SentCopyProviderManaged, SentCopyAppended, SentCopyObserved, SentCopyMissing, SentCopyUnknown:
		return true
	default:
		return false
	}
}
