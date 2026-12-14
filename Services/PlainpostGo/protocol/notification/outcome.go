package notification

import "errors"

// Outcome is the closed result vocabulary shared by the Node producer and
// Central relay. It contains no provider response text or route identity.
type Outcome string

const (
	OutcomeAccepted   Outcome = "accepted"
	OutcomeIdempotent Outcome = "idempotent"
	OutcomeRetryable  Outcome = "retryable"
	OutcomeExpired    Outcome = "expired"
	OutcomeRevoked    Outcome = "revoked"
	OutcomeMalformed  Outcome = "malformed"
	OutcomeRejected   Outcome = "rejected"
)

var ErrRetryable = errors.New("notification delivery retryable")
var ErrNotConfigured = errors.New("notification delivery is not configured")
