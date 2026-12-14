package clientapi

import (
	"context"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/assembly"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/core/calendar/setup"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

type CalendarOAuthConfig = google.OAuthConfig

// calendarIngressClock bounds retried provider work for invitation discovery.
var calendarIngressClock = time.Now

// CalendarNetwork selects provider HTTP clients (assembly.Network). The zero
// value is the production policy: public-network-only CalDAV with system trust
// roots and the default Google client. Non-zero values are explicit
// administrator or fixture policy; they never change credential handling,
// origin checks or fencing.
type CalendarNetwork = assembly.Network

func NewCalendarRuntime(store calendar.Store, setup calendar.SetupStore, secretStore secrets.SecretStore, oauth CalendarOAuthConfig, sources ...attachment.PartSource) *CalendarRuntime {
	return NewCalendarRuntimeWithNetwork(store, setup, secretStore, oauth, CalendarNetwork{}, sources...)
}

func NewCalendarRuntimeWithNetwork(store calendar.Store, setupStore calendar.SetupStore, secretStore secrets.SecretStore, oauth CalendarOAuthConfig, network CalendarNetwork, sources ...attachment.PartSource) *CalendarRuntime {
	runtime := &CalendarRuntime{Store: store, Setup: setupStore, Secrets: secretStore, GoogleOAuth: oauth}
	providers := assembly.SetupProviders(oauth, network)
	runtime.Prepare = func(ctx context.Context, q CalendarConnectionCommand) (CalendarPreparedSetup, error) {
		return setup.Prepare(ctx, providers, calendarSetupRequest(q))
	}
	factory := assembly.NewProviderFactory(oauth, network, calendarCredentials(secretStore))
	engine := assembly.NewEngine(store, factory)
	runtime.Coordinator = engine.Coordinator
	runtime.Responses = engine.Responses
	runtime.Worker = engine.Worker
	wireCalendarEdits(runtime, factory)
	runtime.Reconciler = engine.Reconciler
	// One lifetime owns both durable workers; it is done only after both
	// stop. Neither parks a goroutine between passes (duework.Loop).
	runtime.StartInvitations = func(ctx context.Context, a identity.AccountID) <-chan struct{} {
		return assembly.RunWorkers(ctx, a, runtime.Worker, runtime.Reconciler)
	}
	var source calendar.InvitationPartSource
	if len(sources) > 0 {
		source, _ = sources[0].(calendar.InvitationPartSource)
	}
	if read := assembly.NewInvitationReader(store, source, func() time.Time { return calendarIngressClock() }); read != nil {
		runtime.Invitations = func(ctx context.Context, p sessionauth.Principal, ids []string) ([]calendar.Invitation, error) {
			return read(ctx, p.AccountID, ids)
		}
	}
	return runtime
}

// calendarSetupRequest is what the provider exchange needs of a validated
// connection command.
func calendarSetupRequest(q CalendarConnectionCommand) setup.Request {
	r := setup.Request{Kind: q.Kind, AttendeeAddress: q.AttendeeAddress}
	if g := q.Configuration.Google; g != nil {
		r.Google = &google.Authorization{Code: g.AuthorizationCode, Verifier: g.CodeVerifier, ClientID: g.ClientID, RedirectURI: g.RedirectURI}
	}
	if c := q.Configuration.CalDAV; c != nil {
		r.CalDAV = &setup.CalDAVConfiguration{Endpoint: c.Endpoint, Username: c.Username, Password: c.Password, ApprovedRedirectOrigins: c.ApprovedRedirectOrigins}
	}
	return r
}

// calendarCredentials stores each connection generation's credential in the
// Node's encrypted secret store.
func calendarCredentials(secretStore secrets.SecretStore) assembly.Credentials {
	return func(c calendar.Connection) (assembly.CredentialSlot, error) {
		kind := secrets.SecretKindCalendarPassword
		if c.Kind == "google" {
			kind = secrets.SecretKindCalendarOAuthCredential
		}
		id, err := uuid.Parse(string(c.ID))
		if err != nil {
			return assembly.CredentialSlot{}, calendar.ErrInvalid
		}
		ref, err := secrets.NewCalendarGenerationSecretRef(c.Account, id, c.Generation, kind)
		if err != nil {
			return assembly.CredentialSlot{}, err
		}
		return assembly.CredentialSlot{
			Get: func(ctx context.Context) ([]byte, error) { return secretStore.Get(ctx, ref) },
			Put: func(ctx context.Context, raw []byte) error { return secretStore.Put(ctx, ref, raw) },
		}, nil
	}
}
