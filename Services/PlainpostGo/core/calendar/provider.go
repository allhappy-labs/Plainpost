package calendar

import (
	"context"
	"errors"
	"time"
)

var ErrSchedulingUnavailable = errors.New("calendar_scheduling_unavailable")

// RetryableError exposes server backoff without a dependency on an adapter.
type RetryableError interface {
	error
	RetryDelay() time.Duration
}

// Provider adapters own pagination: Fetch returns only a complete batch or an
// error with a zero batch. Checkpoints are opaque and scoped to one collection.
type Provider interface {
	Collections(context.Context) ([]Collection, error)
	Fetch(context.Context, Collection, string) (Batch, error)
	Get(context.Context, Collection, string) (Resource, error)
	// Put uses an expected ETag; empty means create-if-absent for a new attendee copy.
	Put(context.Context, Collection, Resource, string) (Resource, error)
	Respond(context.Context, Collection, Resource, string, Participation) (Resource, error)
}

// EventCreator writes a new event from the payload frozen at admission. An
// identity already there is read back and returned, with ErrAlreadyCreated, when it
// is this event, and is ErrConflict otherwise.
type EventCreator interface {
	Create(context.Context, Collection, Resource) (Resource, error)
}

// ProviderFactory is injected by the composition root, which resolves credentials.
type ProviderFactory func(context.Context, Connection) (Provider, error)

// DeliveryError keeps delivery ownership after an attempted provider write.
// Coordinators must never fall back to SMTP when Attempted is true, including
// transport failures where the server may already have accepted the write.
type DeliveryError struct {
	Owner     DeliveryOwner
	Attempted bool
	Err       error
}

func (e *DeliveryError) Error() string { return "calendar_provider_delivery_failed" }
func (e *DeliveryError) Unwrap() error { return e.Err }

// PreparedResponseProvider sends the exact payload frozen at admission while
// retaining the provider's scheduling ownership and precondition checks.
type PreparedResponseProvider interface {
	RespondPrepared(context.Context, Collection, Resource, Resource, string, Participation) (Resource, error)
}
