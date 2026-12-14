package ffi

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
)

// registriesSealed is set by the first Open. The registries in this file, reads.go (readSpecs) and bounds.go
// (boundsChecks) are written only by init, then read without locks by every open core, so a registration after
// that point is a programming error and panics. Tests that swap registries unseal them for their own duration.
var registriesSealed atomic.Bool

func sealRegistries() { registriesSealed.Store(true) }

// mustRegisterBeforeOpen panics when a registration arrives after the first Open.
func mustRegisterBeforeOpen(caller string) {
	if registriesSealed.Load() {
		panic(caller + ": registries are sealed once a core has opened; register from init")
	}
}

// submitSpec registers a non-read request from a domain file's init. Existing registrations live in the
// init of mail.go, provider.go, node_store.go, sync.go and ffi.go; the convention for a new domain is its own
// submit_<domain>.go.
// Despite the name, Answer handles both Call and Submit: ctx is nil for Call and submitted
// controls any submit-only refusal. Answer owns role checks, context defaults and store locks,
// so registering a kind doesn't change those policies. Schema bounds belong in registerBounds.
// DebugOnly applies the common debugHooks gate before Answer.
//
// Registries are populated only during init and sealed by the first Open (registriesSealed). Has bridges
// the generated pointer union to Kind; TestRequestRegistry checks it against every schema kind.
// The kind index also lets another domain find an optional command without editing dispatch.
type submitSpec struct {
	Kind      string
	Has       func(api.Request) bool
	Answer    func(*core, context.Context, api.Request, bool) api.ResponseEnvelope
	DebugOnly bool
}

var (
	submitSpecs       []*submitSpec
	submitSpecsByKind = map[string]*submitSpec{}
)

func registerSubmit(spec submitSpec) {
	if spec.Kind == "" || spec.Has == nil || spec.Answer == nil {
		panic("registerSubmit: a kind needs Kind, Has and Answer")
	}
	mustRegisterBeforeOpen("registerSubmit")
	if submitSpecsByKind[spec.Kind] != nil {
		panic("registerSubmit: " + spec.Kind + " is registered twice")
	}
	if readSpecsByKind[spec.Kind] != nil {
		panic("registerSubmit: " + spec.Kind + " is already a read kind")
	}
	submitSpecs = append(submitSpecs, &spec)
	submitSpecsByKind[spec.Kind] = &spec
}

func submitKind(request api.Request) string {
	for _, spec := range submitSpecs {
		if spec.Has(request) {
			return spec.Kind
		}
	}
	return ""
}

// hostRequestSpec registers an outbound host port's successful reply contract. askHostContext
// still owns tokens, cancellation, timeouts and error replies; a domain just registers its
// request and result variants here from an init. The existing ones are in this file's init; the convention
// for a new domain is its own host_<domain>.go. Kind is the wire kind (not
// the Go type name). A missing/wrong result keeps the existing host_failed diagnostic.
type hostRequestSpec struct {
	Kind      string
	Has       func(api.HostRequest) bool
	HasResult func(api.HostResult) bool
}

var (
	hostRequests       []*hostRequestSpec
	hostRequestsByKind = map[string]*hostRequestSpec{}
)

func registerHostRequest(spec hostRequestSpec) {
	if spec.Kind == "" || spec.Has == nil || spec.HasResult == nil {
		panic("registerHostRequest: a kind needs Kind, Has and HasResult")
	}
	mustRegisterBeforeOpen("registerHostRequest")
	if hostRequestsByKind[spec.Kind] != nil {
		panic("registerHostRequest: " + spec.Kind + " is registered twice")
	}
	hostRequests = append(hostRequests, &spec)
	hostRequestsByKind[spec.Kind] = &spec
}

func hostRequestKind(request api.HostRequest) string {
	for _, spec := range hostRequests {
		if spec.Has(request) {
			return spec.Kind
		}
	}
	return ""
}

// lifecycleHook.Notify runs in registration order on the host thread. It must return at
// once after signalling suspend/resume; its optional wait runs on a tracked goroutine, with
// panic recovery, and Close waits for it. Waits may overlap; only Notify order is guaranteed.
// Sync seeds the ordered registries in sync.go before any init appends another domain.
type lifecycleHook struct {
	Name   string
	Notify func(*core, int32) (wait func())
}

func registerLifecycleHook(hook lifecycleHook) {
	if hook.Name == "" || hook.Notify == nil {
		panic("registerLifecycleHook: a hook needs Name and Notify")
	}
	mustRegisterBeforeOpen("registerLifecycleHook")
	for _, existing := range lifecycleHooks {
		if existing.Name == hook.Name {
			panic("registerLifecycleHook: " + hook.Name + " is registered twice")
		}
	}
	lifecycleHooks = append(lifecycleHooks, hook)
}

// runForParticipant runs in registration order, sync first, with one absolute deadline for
// the whole window and the submit's cancellation context. The writer's store is held by
// dispatchSync: callbacks must not acquire useStore again. All participants get a turn,
// including after an error; the first error is returned with the existing sync error mapping.
// Participants must respect deadline and ctx, and may return early when there is no work.
//
// A Concurrent participant (P6-j: the job runner's loops) runs alongside the ordered ones for the whole window
// instead of after them, so a long sync never leaves it a deadline already past; it shares the held store's
// contract (it must not reacquire useStore). runFor waits for it before it returns; the first error is still by
// registration order.
type runForParticipant struct {
	Name       string
	Run        func(*core, context.Context, time.Time) error
	Concurrent bool
}

func registerRunForParticipant(participant runForParticipant) {
	if participant.Name == "" || participant.Run == nil {
		panic("registerRunForParticipant: a participant needs Name and Run")
	}
	mustRegisterBeforeOpen("registerRunForParticipant")
	for _, existing := range runForParticipants {
		if existing.Name == participant.Name {
			panic("registerRunForParticipant: " + participant.Name + " is registered twice")
		}
	}
	runForParticipants = append(runForParticipants, participant)
}

func (c *core) runFor(ctx context.Context, deadline time.Time) error {
	errs := make([]error, len(runForParticipants))
	var concurrent sync.WaitGroup
	for i, participant := range runForParticipants {
		if participant.Concurrent {
			concurrent.Add(1)
			go func() {
				defer concurrent.Done()
				// FFI-1: the export's recover doesn't reach this goroutine; a participant that panics fails alone.
				errs[i] = safego.Guard("runFor: "+participant.Name, c.backgroundFault, func() error {
					return participant.Run(c, ctx, deadline)
				})
			}()
		}
	}
	for i, participant := range runForParticipants {
		if !participant.Concurrent {
			errs[i] = participant.Run(c, ctx, deadline)
		}
	}
	concurrent.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

func init() {
	registerHostRequest(hostRequestSpec{Kind: api.HostDebugEchoKind,
		Has:       func(r api.HostRequest) bool { return r.HostDebugEcho != nil },
		HasResult: func(r api.HostResult) bool { return r.HostDebugEchoResult != nil },
	})
	registerHostRequest(hostRequestSpec{Kind: api.HostSecretGetKind,
		Has:       func(r api.HostRequest) bool { return r.HostSecretGet != nil },
		HasResult: func(r api.HostResult) bool { return r.HostSecretGetResult != nil },
	})
	registerHostRequest(hostRequestSpec{Kind: api.HostSecretPutKind,
		Has:       func(r api.HostRequest) bool { return r.HostSecretPut != nil },
		HasResult: func(r api.HostResult) bool { return r.HostSecretPutResult != nil },
	})
	registerHostRequest(hostRequestSpec{Kind: api.HostSecretDeleteKind,
		Has:       func(r api.HostRequest) bool { return r.HostSecretDelete != nil },
		HasResult: func(r api.HostResult) bool { return r.HostSecretDeleteResult != nil },
	})
}
