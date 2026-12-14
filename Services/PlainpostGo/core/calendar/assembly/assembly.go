// Package assembly builds the calendar engine's provider side for a host: the
// network policy, the provider factory over the host's stored credentials and
// OAuth client, the resource projector, the durable owners (window
// coordinator, response service, worker, invitation reconciler) and the
// command routing over the create and edit services. It is pure: the host
// supplies its stores, credential slots and authority; nothing here knows
// tenants, HTTP or Postgres.
package assembly

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/admission"
	"github.com/allhappy-labs/plainpost/services/core/calendar/caldav"
	"github.com/allhappy-labs/plainpost/services/core/calendar/delivery"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	ical "github.com/allhappy-labs/plainpost/services/core/calendar/ical"
	"github.com/allhappy-labs/plainpost/services/core/calendar/setup"
	"github.com/allhappy-labs/plainpost/services/core/engine/wake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Network selects provider HTTP clients. The zero value is the Node's
// production policy: public-network-only CalDAV with system trust roots and
// the default Google client. Non-zero values are explicit administrator,
// device or fixture policy; they never change credential handling, origin
// checks or fencing.
type Network struct {
	// CalDAV returns the outbound client for one configured endpoint.
	CalDAV func(*url.URL) (*http.Client, error)
	// Google is used for OAuth exchange and Calendar API requests.
	Google *http.Client
}

// CalDAVClient opens the checked CalDAV client for one endpoint under the
// network's policy; approved are the origins beyond the endpoint's the person
// approved (setup.CalDAVConfiguration.ApprovedRedirectOrigins), reached through
// the same client and policy.
func (network Network) CalDAVClient(endpoint *url.URL, username, password string, approved ...string) (*caldav.Client, error) {
	var hc *http.Client
	if network.CalDAV != nil {
		var err error
		if hc, err = network.CalDAV(endpoint); err != nil {
			return nil, err
		}
	}
	return caldav.NewClientWithOrigins(endpoint, username, password, hc, approved)
}

// SetupProviders are the provider clients a connection setup uses.
func SetupProviders(oauth google.OAuthConfig, network Network) setup.Providers {
	return setup.Providers{OAuth: oauth, Google: network.Google, CalDAV: network.CalDAVClient}
}

// CredentialSlot reads and replaces one connection generation's stored
// credential (setup.StoredCredential bytes).
type CredentialSlot struct {
	Get func(context.Context) ([]byte, error)
	Put func(context.Context, []byte) error
}

// Credentials opens the credential slot of a connection's generation.
type Credentials func(calendar.Connection) (CredentialSlot, error)

// NewProviderFactory opens a connection's provider from its stored credential.
// A Google client refreshes as the host-configured OAuth client, never a
// client identity carried in stored or caller-supplied data, and persists a
// refreshed credential into the same slot.
func NewProviderFactory(oauth google.OAuthConfig, network Network, credentials Credentials) calendar.ProviderFactory {
	return func(ctx context.Context, c calendar.Connection) (calendar.Provider, error) {
		slot, err := credentials(c)
		if err != nil {
			return nil, err
		}
		raw, err := slot.Get(ctx)
		if err != nil {
			return nil, err
		}
		var stored setup.StoredCredential
		if json.Unmarshal(raw, &stored) != nil || stored.Generation != c.Generation {
			return nil, calendar.ErrStaleGeneration
		}
		if c.Kind == "google" {
			if setup.IsExistingGrant(stored.Credential) {
				// The device's existing-grant connection (decision 15) holds no
				// token: it opens on the account's token source, never here.
				return nil, setup.ErrExistingGrantUnavailable
			}
			var credential google.Credential
			if json.Unmarshal(stored.Credential, &credential) != nil {
				return nil, calendar.ErrInvalid
			}
			// Refresh authenticates as the Node-configured client, never a client
			// identity carried in stored or caller-supplied data.
			credential.ClientID = oauth.ClientID
			client := google.NewClient(credential, network.Google, func(ctx context.Context, next google.Credential) error {
				raw, err := json.Marshal(next)
				if err != nil {
					return err
				}
				stored.Credential = raw
				encoded, err := json.Marshal(stored)
				if err != nil {
					return err
				}
				return slot.Put(ctx, encoded)
			}).WithClientSecret(oauth.ClientSecret)
			if _, err = client.Collections(ctx); err != nil {
				return nil, err
			}
			return client, nil
		}
		var cfg setup.CalDAVConfiguration
		if json.Unmarshal(stored.Credential, &cfg) != nil {
			return nil, calendar.ErrInvalid
		}
		endpoint, err := url.Parse(c.Endpoint)
		if err != nil {
			return nil, err
		}
		client, err := network.CalDAVClient(endpoint, c.Username, cfg.Password, cfg.ApprovedRedirectOrigins...)
		if err != nil {
			return nil, err
		}
		return client, nil
	}
}

// NewProjector is the production resource projector: Google JSON or
// iCalendar, with edit policy derived from stored connection and collection
// metadata.
func NewProjector(store calendar.Store) calendar.ProjectResource {
	return NewProjectorWith(StoreLookup(store))
}

// ResourceLookup answers the enabled connection and the collection a stored
// resource belongs to, or calendar.ErrNotFound.
type ResourceLookup func(context.Context, calendar.Resource) (calendar.Connection, calendar.Collection, error)

// StoreLookup reads a resource's connection and collection from the store, for
// every resource (the Node's projector).
func StoreLookup(store calendar.Store) ResourceLookup {
	return func(ctx context.Context, r calendar.Resource) (calendar.Connection, calendar.Collection, error) {
		rows, err := store.Connections(ctx, r.Account)
		if err != nil {
			return calendar.Connection{}, calendar.Collection{}, err
		}
		var conn calendar.Connection
		for _, c := range rows {
			if c.ID == r.Connection && c.Account == r.Account && c.Enabled {
				conn = c
			}
		}
		if conn.ID == "" {
			return calendar.Connection{}, calendar.Collection{}, calendar.ErrNotFound
		}
		cols, err := store.Collections(ctx, r.Account, []calendar.CalendarID{r.Calendar})
		if err != nil || len(cols) != 1 || cols[0].Connection != conn.ID {
			return calendar.Connection{}, calendar.Collection{}, calendar.ErrNotFound
		}
		return conn, cols[0], nil
	}
}

// NewProjectorWith is NewProjector over a lookup of each resource's connection
// and collection (the device caches it across one window read).
func NewProjectorWith(lookup ResourceLookup) calendar.ProjectResource {
	return NewProjectorWithPolicies(lookup, nil)
}

// NewProjectorWithPolicies is NewProjectorWith keeping each event's edit policy in policies (nil keeps none): the
// policy doesn't depend on the window, and it was decoded again, twice, for every event of every window read (G5).
func NewProjectorWithPolicies(lookup ResourceLookup, policies *EditPolicyMemo) calendar.ProjectResource {
	return func(ctx context.Context, r calendar.Resource, w calendar.Window) ([]calendar.Event, error) {
		conn, col, err := lookup(ctx, r)
		if err != nil {
			return nil, err
		}
		if r.Kind == "google" {
			return google.ProjectStoredWindow(ctx, conn.AttendeeAddress, col, r, w)
		}
		doc, err := ical.Decode(r.Data)
		if err != nil {
			return nil, err
		}
		events, err := ical.Project(ctx, doc, calendar.EventKey{Account: r.Account, Connection: r.Connection, Calendar: r.Calendar, ProviderID: r.ProviderID}, w)
		for i := range events {
			events[i].Revision = r.Revision
			policy := policies.get(conn, col, r, events[i].Key.RecurrenceID)
			if policy.ok {
				events[i].CanEditOccurrence = policy.canEditOccurrence
				events[i].CanEditSeries = policy.canEditSeries
				events[i].DisabledReason = policy.disabledReason
			}
			if !col.Writable {
				events[i].CanRespond = false
				events[i].DisabledReason = "calendar_read_only"
			}
		}
		return events, err
	}
}

// editPolicy is what the projection takes from admission.InspectEdit for one event.
type editPolicy struct {
	ok                               bool
	canEditOccurrence, canEditSeries bool
	disabledReason                   string
}

func inspectEditPolicy(conn calendar.Connection, col calendar.Collection, r calendar.Resource, rid string) editPolicy {
	policy, _, policyErr := admission.InspectEdit(conn, col, r, rid, "occurrence")
	if policyErr != nil {
		return editPolicy{}
	}
	seriesPolicy, _, seriesErr := admission.InspectEdit(conn, col, r, rid, "series")
	return editPolicy{ok: true, canEditOccurrence: policy.CanEditOccurrence, canEditSeries: seriesErr == nil && seriesPolicy.CanEditSeries, disabledReason: policy.DisabledReason}
}

// maxEditPolicies bounds an EditPolicyMemo: past it the memo starts over.
const maxEditPolicies = 50_000

// editPolicyKey is everything a CalDAV event's edit policy depends on (admission.inspectProviderEdit): the resource's
// bytes (by identity, revision and size), the occurrence, the connection's attendee and sending mailbox, and the
// collection's writable and scheduling flags.
type editPolicyKey struct {
	account                            identity.AccountID
	connection                         calendar.ConnectionID
	calendar                           calendar.CalendarID
	providerID, revision, recurrenceID string
	size                               int
	attendee                           string
	sendingMailbox                     identity.LogicalMailboxID
	writable, scheduling               bool
}

// EditPolicyMemo keeps CalDAV events' edit policies across window reads (NewProjectorWithPolicies). Its zero value is
// ready; a nil memo keeps nothing.
type EditPolicyMemo struct {
	mu      sync.Mutex
	entries map[editPolicyKey]editPolicy
}

func (m *EditPolicyMemo) get(conn calendar.Connection, col calendar.Collection, r calendar.Resource, rid string) editPolicy {
	if m == nil {
		return inspectEditPolicy(conn, col, r, rid)
	}
	key := editPolicyKey{account: r.Account, connection: r.Connection, calendar: r.Calendar, providerID: r.ProviderID, revision: r.Revision,
		recurrenceID: rid, size: len(r.Data), attendee: conn.AttendeeAddress, sendingMailbox: conn.SendingMailbox, writable: col.Writable, scheduling: col.Scheduling}
	m.mu.Lock()
	policy, ok := m.entries[key]
	m.mu.Unlock()
	if ok {
		return policy
	}
	policy = inspectEditPolicy(conn, col, r, rid)
	m.mu.Lock()
	if m.entries == nil || len(m.entries) >= maxEditPolicies {
		m.entries = map[editPolicyKey]editPolicy{}
	}
	m.entries[key] = policy
	m.mu.Unlock()
	return policy
}

// Clear drops every kept policy.
func (m *EditPolicyMemo) Clear() {
	m.mu.Lock()
	m.entries = nil
	m.mu.Unlock()
}

// Engine is the durable owners over one store. The host still assigns the
// owners' authority and mail delivery.
type Engine struct {
	Coordinator *calendar.Coordinator
	Responses   *calendar.ResponseService
	Worker      *calendar.Worker
	// Reconciler is nil when the store keeps no invitation reconciliation jobs.
	Reconciler *calendar.InvitationReconciler
}

// LogWorkerFailure is the durable workers' bounded failure log.
func LogWorkerFailure(phase, code string) {
	slog.Default().Warn("calendar worker failure", "phase", phase, "code", code)
}

// NewEngine builds the coordinator over the production projector, the
// response service with calendar mail's preparation, its worker, and (when the
// store keeps the jobs) the invitation reconciler.
func NewEngine(store calendar.Store, factory calendar.ProviderFactory) Engine {
	var e Engine
	e.Coordinator = calendar.NewCoordinator(store, factory, NewProjector(store), time.Now)
	e.Responses = NewResponses(store, factory)
	e.Worker = &calendar.Worker{Service: e.Responses, Reconcile: ReconcileResponse, ErrorLog: LogWorkerFailure}
	e.Reconciler = NewReconciler(store, factory, LogWorkerFailure)
	return e
}

// NewResponses is the response service with calendar mail's preparation; the
// host assigns its Authority.
func NewResponses(store calendar.Store, factory calendar.ProviderFactory) *calendar.ResponseService {
	return &calendar.ResponseService{Store: store, ProviderFactory: factory, PrepareReply: delivery.PrepareReply, PrepareUpdate: delivery.PrepareUpdate, InspectResponse: delivery.InspectResponse}
}

// ReconcileResponse proves from a provider read-back that a frozen write applied
// (the worker's Reconcile).
func ReconcileResponse(r calendar.Resource, o calendar.OperationRecord) bool {
	return delivery.ReconcileResponse(r, o)
}

// NewReconciler is the invitation reconciler over a store that keeps the jobs,
// or nil; the host assigns its Authority.
func NewReconciler(store calendar.Store, factory calendar.ProviderFactory, log func(phase, code string)) *calendar.InvitationReconciler {
	jobs, ok := store.(calendar.InvitationReconciliationStore)
	if !ok {
		return nil
	}
	return &calendar.InvitationReconciler{Store: jobs, Factory: factory, Apply: ical.ReconcileInvitation, ErrorLog: log}
}

// RunWorkers starts both durable workers for one lifetime; the channel is
// closed once ctx ended and both stopped. Neither parks a goroutine between
// passes (wake.Loop).
func RunWorkers(ctx context.Context, a identity.AccountID, worker *calendar.Worker, reconciler *calendar.InvitationReconciler) <-chan struct{} {
	done, _ := worker.Start(ctx)
	var reconciled <-chan struct{}
	if reconciler != nil {
		reconciled = reconciler.Start(ctx, a)
	}
	return wake.JoinDone(ctx, done, reconciled)
}

// InvitationMessages is a store that ingests invitation parts and names the
// mail message they came from.
type InvitationMessages interface {
	calendar.InvitationPartStore
	InvitationMessageIdentity(context.Context, identity.AccountID, string) (calendar.MessageProvenance, error)
}

// NewInvitationReader reads and, on first sight, ingests the invitations of
// mail messages, or is nil when the store cannot. source discovers the parts
// of a message not yet ingested (nil: none); now bounds retried provider work.
func NewInvitationReader(store calendar.Store, source calendar.InvitationPartSource, now func() time.Time) func(context.Context, identity.AccountID, []string) ([]calendar.Invitation, error) {
	ingress := NewInvitationIngress(store, source, now)
	if ingress == nil {
		return nil
	}
	return ingress.Read
}

// NewInvitationIngress is NewInvitationReader's ingress itself (its Read, and the device's Peek), or nil when the
// store cannot ingest.
func NewInvitationIngress(store calendar.Store, source calendar.InvitationPartSource, now func() time.Time) *calendar.InvitationIngress {
	invitations, ok := store.(InvitationMessages)
	if !ok {
		return nil
	}
	service := &calendar.InvitationService{Store: invitations, ParseInvitations: ical.ParseInvitations, MessageIdentity: invitations.InvitationMessageIdentity}
	ingress := &calendar.InvitationIngress{Store: invitations, Service: service, Now: now}
	if source != nil {
		ingress.Source = source
	}
	return ingress
}

// WindowReader is the coordinator surface command services refresh through.
type WindowReader interface {
	Refresh(context.Context, identity.AccountID, []calendar.CalendarID, calendar.Window) (calendar.WindowSnapshot, error)
	Read(context.Context, identity.AccountID, []calendar.CalendarID, calendar.Window) (calendar.WindowSnapshot, error)
}

// Live reads the host's current owners at call time, so an owner the host
// replaces after wiring is the one used from then on.
type Live struct {
	Coordinator func() WindowReader
	Responses   func() *calendar.ResponseService
}

// Commands is the wired command surface.
type Commands struct {
	Creator *calendar.CreateService
	// Submit routes an admitted command to the create, response or edit
	// service under the principal's trust epoch.
	Submit func(ctx context.Context, account identity.AccountID, trustEpoch uint64, q calendar.Command) (calendar.Receipt, error)
}

// WireCommands builds the edit and create services over the current worker and
// response service, completes the worker's create inspection and the response
// service's invitation preparation, and routes commands.
func WireCommands(store calendar.Store, factory calendar.ProviderFactory, worker *calendar.Worker, responses *calendar.ResponseService, live Live) Commands {
	editor := &calendar.EditService{Durable: responses, Store: store, ProviderFactory: factory, PrepareEdit: admission.PrepareEdit, InspectEdit: admission.InspectEdit}
	editor.Refresh = func(ctx context.Context, c calendar.Connection, col calendar.Collection, r calendar.Resource, source calendar.Event) error {
		start, err := admission.EditInstant(source.Start)
		if err != nil {
			return err
		}
		w := calendar.Window{Start: start.Add(-time.Hour), End: start.Add(24 * time.Hour), Timezone: admission.WindowZone(source.Start)}
		_, err = live.Coordinator().Refresh(ctx, c.Account, []calendar.CalendarID{col.ID}, w)
		if err != nil {
			return err
		}
		// A moved event may leave the original window; project its new location from
		// the complete refreshed store so the opaque event remains reviewable.
		scope := calendar.Scope("occurrence")
		next, _, inspectErr := admission.InspectEdit(c, col, r, source.Key.RecurrenceID, scope)
		if inspectErr == nil {
			if nextStart, e := admission.EditInstant(next.Start); e == nil {
				w.Start = nextStart.Add(-time.Hour)
				w.End = nextStart.Add(24 * time.Hour)
				w.Timezone = admission.WindowZone(next.Start)
				_, err = live.Coordinator().Read(ctx, c.Account, []calendar.CalendarID{col.ID}, w)
			}
		}
		return err
	}
	creator := wireCreates(store, factory, worker, responses, live)
	submit := func(ctx context.Context, account identity.AccountID, trustEpoch uint64, q calendar.Command) (calendar.Receipt, error) {
		ctx = calendar.WithTrustEpoch(ctx, trustEpoch)
		if q.Create != nil {
			return creator.SubmitCreate(ctx, account, q)
		}
		if q.Response != nil {
			if live.Responses() == nil {
				return calendar.Receipt{}, calendar.ErrSchedulingUnavailable
			}
			return live.Responses().SubmitResponse(ctx, account, q)
		}
		return editor.SubmitEdit(ctx, account, q)
	}
	return Commands{Creator: creator, Submit: submit}
}

func wireCreates(store calendar.Store, factory calendar.ProviderFactory, worker *calendar.Worker, responses *calendar.ResponseService, live Live) *calendar.CreateService {
	refresh := func(ctx context.Context, o calendar.OperationRecord) error {
		if o.Command.Create == nil {
			return calendar.ErrInvalid
		}
		w, err := admission.CreateWindow(o.Command.Create.Start)
		if err != nil {
			return err
		}
		_, err = live.Coordinator().Refresh(ctx, o.Account, []calendar.CalendarID{o.Command.Create.Calendar}, w)
		return err
	}
	if worker != nil {
		worker.InspectCreate = admission.InspectCreate
		worker.RefreshCreate = refresh
	}
	if responses != nil {
		responses.PrepareInvite = delivery.PrepareInvite
	}
	return &calendar.CreateService{Durable: responses, Store: store, ProviderFactory: factory, PrepareCreate: admission.PrepareCreate, Inspect: admission.InspectCreate, Refresh: refresh}
}
