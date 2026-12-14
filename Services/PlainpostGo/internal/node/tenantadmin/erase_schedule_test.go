package tenantadmin

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment/attachmenttest"
	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantexport"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	problemEraseScheduleCancelled = `{"code":"erase_schedule_cancelled","kind":"node-admin.problem.v1"}`
	problemEraseScheduleExists    = `{"code":"erase_schedule_exists","kind":"node-admin.problem.v1"}`
	problemNotFound               = `{"code":"not_found","kind":"node-admin.problem.v1"}`
	problemTenantErasing          = `{"code":"tenant_erasing","kind":"node-admin.problem.v1"}`
)

func scheduleBody(id string, erasesAt time.Time) string {
	return `{"erasesAt":"` + wireTime(erasesAt) + `","id":"` + id + `","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`
}

func scheduledEraseBody(id string) string {
	return `{"eraseScheduleID":"` + id + `","kind":"node-admin.erase-request.v1"}`
}

func schedulePath(id tenant.ID) string { return "/admin/v1/tenants/" + id.String() + "/erase-schedule" }

func TestScheduleRequestShape(t *testing.T) {
	backend := &fakeBackend{active: true}
	h := newFakeHandler(t, backend, nil, nil)
	now := h.now()
	id := tenant.NewID()
	schedule := uuid.NewString()
	soon := wireTime(now.Add(7 * 24 * time.Hour))
	for name, body := range map[string]string{
		"in the past":      scheduleBody(schedule, now.Add(-time.Minute)),
		"now":              scheduleBody(schedule, now),
		"past 90 days":     scheduleBody(schedule, now.Add(90*24*time.Hour+time.Second)),
		"reason other":     `{"erasesAt":"` + soon + `","id":"` + schedule + `","kind":"node-admin.erase-schedule-request.v1","reason":"other"}`,
		"extra member":     `{"erasesAt":"` + soon + `","extra":1,"id":"` + schedule + `","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`,
		"no erasesAt":      `{"id":"` + schedule + `","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`,
		"no id":            `{"erasesAt":"` + soon + `","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`,
		"no reason":        `{"erasesAt":"` + soon + `","id":"` + schedule + `","kind":"node-admin.erase-schedule-request.v1"}`,
		"other kind":       `{"erasesAt":"` + soon + `","id":"` + schedule + `","kind":"node-admin.erase-request.v1","reason":"start_over"}`,
		"uppercase id":     `{"erasesAt":"` + soon + `","id":"` + strings.ToUpper(schedule) + `","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`,
		"braced id":        `{"erasesAt":"` + soon + `","id":"{` + schedule + `}","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`,
		"nil id":           `{"erasesAt":"` + soon + `","id":"00000000-0000-0000-0000-000000000000","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`,
		"fractional time":  `{"erasesAt":"` + strings.TrimSuffix(soon, "Z") + `.5Z","id":"` + schedule + `","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`,
		"offset time":      `{"erasesAt":"` + strings.TrimSuffix(soon, "Z") + `+00:00","id":"` + schedule + `","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`,
		"null member":      `{"erasesAt":null,"id":"` + schedule + `","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`,
		"duplicate member": `{"erasesAt":"` + soon + `","id":"` + schedule + `","id":"` + schedule + `","kind":"node-admin.erase-schedule-request.v1","reason":"start_over"}`,
		"not an object":    `[]`,
	} {
		if response := serve(h, http.MethodPost, schedulePath(id), body); response.Code != http.StatusBadRequest || response.Body.String() != problemInvalidRequest {
			t.Errorf("%s: POST = %d %s", name, response.Code, response.Body)
		}
	}
	// The edges are accepted (they reach the store, which this fake lacks:
	// 503).
	for name, at := range map[string]time.Time{"one second ahead": now.Add(time.Second), "90 days ahead": now.Add(90 * 24 * time.Hour)} {
		if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, at)); response.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: POST = %d %s; want the store's 503", name, response.Code, response.Body)
		}
	}
	if response := serve(h, http.MethodDelete, schedulePath(id), `{}`); response.Code != http.StatusBadRequest || response.Body.String() != problemInvalidRequest {
		t.Errorf("DELETE with a body = %d %s", response.Code, response.Body)
	}
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		if response := serve(h, method, schedulePath(id), ""); response.Code != http.StatusNotFound || response.Body.String() != problemNotFound {
			t.Errorf("%s = %d %s", method, response.Code, response.Body)
		}
	}
	if response := serve(h, http.MethodGet, "/admin/v1/tenants/not-a-tenant/erase-schedule", ""); response.Code != http.StatusNotFound {
		t.Errorf("GET with a bad tenant ID = %d %s", response.Code, response.Body)
	}
	// The erase's eraseScheduleID is a canonical UUID or nothing.
	for name, body := range map[string]string{
		"uppercase":  scheduledEraseBody(strings.ToUpper(schedule)),
		"not a uuid": scheduledEraseBody("x"),
		"nil":        scheduledEraseBody(uuid.Nil.String()),
		"null":       `{"eraseScheduleID":null,"kind":"node-admin.erase-request.v1"}`,
		"number":     `{"eraseScheduleID":1,"kind":"node-admin.erase-request.v1"}`,
		"other":      `{"kind":"node-admin.erase-request.v1","scheduleID":"` + schedule + `"}`,
	} {
		if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/erase", body); response.Code != http.StatusBadRequest || response.Body.String() != problemInvalidRequest {
			t.Errorf("erase %s = %d %s", name, response.Code, response.Body)
		}
	}
	if calls := backend.callList(); len(calls) != 0 {
		t.Fatalf("a refused request reached the store: %v", calls)
	}
}

// liveTenant creates a tenant under host directly in the directory.
func (f *adminLive) liveTenant(t *testing.T, host string) tenant.ID {
	t.Helper()
	origin, err := tenant.CanonicalOrigin(host)
	if err != nil {
		t.Fatal(err)
	}
	record, err := f.runtime.CreateTenant(context.Background(), origin)
	if err != nil {
		t.Fatal(err)
	}
	return record.ID
}

type scheduleRead struct {
	CancelledAt *string `json:"cancelledAt"`
	ErasesAt    string  `json:"erasesAt"`
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Reason      string  `json:"reason"`
	RequestedAt string  `json:"requestedAt"`
	State       string  `json:"state"`
}

func readSchedule(t *testing.T, response *httptest.ResponseRecorder) scheduleRead {
	t.Helper()
	var read scheduleRead
	if err := decodeJSON(response.Body.Bytes(), &read); err != nil {
		t.Fatalf("schedule %s: %v", response.Body, err)
	}
	if read.Kind != "node-admin.erase-schedule.v1" || read.Reason != "start_over" {
		t.Fatalf("schedule = %s", response.Body)
	}
	assertCanonicalJSON(t, response.Body.Bytes())
	return read
}

// deviceRoute is the device's cancel route as a tenant node serves it: the
// client API behind a member's principal, cancelling through the
// repository by "device" and forgetting the directory entry.
func (f *adminLive) deviceRoute(t *testing.T, id tenant.ID, directory *nodepostgres.TenantDirectory) http.Handler {
	t.Helper()
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000811")
	client, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000811")
	node, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000811")
	principal := sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: 1}
	cancel := func(ctx context.Context) (string, error) {
		_, outcome, err := f.runtime.CancelTenantEraseSchedule(ctx, id, nodepostgres.EraseScheduleByDevice, time.Now())
		directory.Forget(id)
		switch {
		case err != nil:
			return "", err
		case outcome == nodepostgres.EraseScheduleCancelConsumed:
			return "", clientapi.ErrEraseUnderway
		}
		return outcome, nil
	}
	api := clientapi.NewHTTPHandler(clientapi.HTTPDependencies{ClientAPIReady: func(context.Context) error { return nil }, MutationReady: func(context.Context) error { return nil }, Hosted: clientapi.HostedPolicy{CancelEraseSchedule: cancel}})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.ServeHTTP(w, r.WithContext(sessionauth.WithPrincipalForTesting(r.Context(), principal)))
	})
}

func deviceCancel(h http.Handler) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, clientapi.EraseScheduleCancelPath, strings.NewReader(`{"kind":"node-account.erase-schedule-cancel-request.v1"}`))
	request.Header.Set("Content-Type", "application/json")
	// The device's version handshake (TF-3): without it the Node answers client_update_required.
	request.Header.Set(handshake.ClientHeader, "linux/tenantadmin-test protocol="+strconv.Itoa(handshake.Level))
	request.Header.Set(handshake.FeaturesHeader, handshake.MutationRecorded)
	response := httptest.NewRecorder()
	h.ServeHTTP(response, request)
	return response
}

const (
	cancelResultCancelled = `{"kind":"node-account.erase-schedule-cancel-result.v1","state":"cancelled"}`
	cancelResultNone      = `{"kind":"node-account.erase-schedule-cancel-result.v1","state":"none"}`
	cancelEraseUnderway   = `{"category":"conflict","kind":"node-sync.problem.v1","reason":"erase_underway"}`
)

func TestLiveScheduleIsSetWithoutChangingTheLifecycle(t *testing.T) {
	f := newAdminLive(t)
	deps := f.dependencies(f.keys)
	h := NewHandler(deps)
	id := f.liveTenant(t, "schedule-set.eu.sync.plainpost.dev")
	// The status reads the cached record: cache it before the set, which
	// must drop it.
	if record, _, err := deps.Directory.ByID(context.Background(), id); err != nil || record.EraseScheduledAt != nil {
		t.Fatalf("record before = %+v, %v", record, err)
	}
	erasesAt := time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour)
	schedule := uuid.NewString()
	before := time.Now().UTC().Truncate(time.Second)
	response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, erasesAt))
	if response.Code != http.StatusCreated || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("set = %d %s", response.Code, response.Body)
	}
	read := readSchedule(t, response)
	requested, err := time.Parse(wireTimeLayout, read.RequestedAt)
	if read.ID != schedule || read.State != "scheduled" || read.ErasesAt != wireTime(erasesAt) || read.CancelledAt != nil || err != nil || requested.Before(before) {
		t.Fatalf("set = %s", response.Body)
	}
	if strings.Contains(response.Body.String(), "cancelledAt") {
		t.Fatalf("a scheduled schedule carries cancelledAt: %s", response.Body)
	}
	tenantRead := serve(h, http.MethodGet, "/admin/v1/tenants/"+id.String(), "")
	if tenantRead.Code != http.StatusOK || !strings.Contains(tenantRead.Body.String(), `"lifecycle":"active"`) || strings.Contains(tenantRead.Body.String(), `"erasesAt"`) {
		t.Fatalf("tenant after the set = %d %s", tenantRead.Code, tenantRead.Body)
	}
	if got := serve(h, http.MethodGet, schedulePath(id), ""); got.Code != http.StatusOK || got.Body.String() != response.Body.String() {
		t.Fatalf("GET = %d %s; want %s", got.Code, got.Body, response.Body)
	}
	// The directory record status reads carries the schedule (this process
	// dropped its cached entry).
	record, found, err := deps.Directory.ByID(context.Background(), id)
	if err != nil || !found || record.EraseScheduledAt == nil || !record.EraseScheduledAt.Equal(erasesAt) || record.EraseScheduleReason != "start_over" || record.ErasesAt != nil || record.Lifecycle != tenant.Active {
		t.Fatalf("record after = %+v, %t, %v", record, found, err)
	}
	if byHost, _, err := deps.Directory.ByHost(context.Background(), record.Origin); err != nil || byHost.EraseScheduledAt == nil || byHost.EraseScheduleReason != "start_over" {
		t.Fatalf("ByHost = %+v, %v", byHost, err)
	}
	// A pause does not touch it (the lifecycle routes rewrite only their own dates).
	if pause := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/pause", `{"kind":"node-admin.lifecycle-request.v1"}`); pause.Code != http.StatusOK {
		t.Fatalf("pause = %d %s", pause.Code, pause.Body)
	}
	if got := readSchedule(t, serve(h, http.MethodGet, schedulePath(id), "")); got.State != "scheduled" || got.ID != schedule {
		t.Fatalf("schedule after pause = %+v", got)
	}
	// An unknown tenant: 404 for the set and the read.
	unknown := tenant.NewID()
	if response := serve(h, http.MethodPost, schedulePath(unknown), scheduleBody(uuid.NewString(), erasesAt)); response.Code != http.StatusNotFound || response.Body.String() != problemNotFound {
		t.Fatalf("set unknown = %d %s", response.Code, response.Body)
	}
	if response := serve(h, http.MethodGet, schedulePath(unknown), ""); response.Code != http.StatusNotFound || response.Body.String() != problemNotFound {
		t.Fatalf("GET unknown = %d %s", response.Code, response.Body)
	}
}

func TestLiveScheduleRetryIsIdempotent(t *testing.T) {
	f := newAdminLive(t)
	h := NewHandler(f.dependencies(f.keys))
	id := f.liveTenant(t, "schedule-retry.eu.sync.plainpost.dev")
	erasesAt := time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour)
	schedule := uuid.NewString()
	first := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, erasesAt))
	if first.Code != http.StatusCreated {
		t.Fatalf("first = %d %s", first.Code, first.Body)
	}
	second := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, erasesAt))
	if second.Code != http.StatusOK || second.Body.String() != first.Body.String() {
		t.Fatalf("retry = %d %s; want 200 %s", second.Code, second.Body, first.Body)
	}
	// A retry with another date answers the stored one.
	later := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, erasesAt.Add(24*time.Hour)))
	if later.Code != http.StatusOK || later.Body.String() != first.Body.String() {
		t.Fatalf("retry with another date = %d %s; want 200 %s", later.Code, later.Body, first.Body)
	}
}

// Review focus: an operator retries setting a schedule that a device
// already cancelled. The retry must not bring it back.
func TestLiveARetriedScheduleAfterCancelStaysCancelled(t *testing.T) {
	f := newAdminLive(t)
	deps := f.dependencies(f.keys)
	h := NewHandler(deps)
	id := f.liveTenant(t, "schedule-cancelled.eu.sync.plainpost.dev")
	erasesAt := time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour)
	schedule := uuid.NewString()
	if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, erasesAt)); response.Code != http.StatusCreated {
		t.Fatalf("set = %d %s", response.Code, response.Body)
	}
	device := f.deviceRoute(t, id, deps.Directory)
	if response := deviceCancel(device); response.Code != http.StatusOK || response.Body.String() != cancelResultCancelled {
		t.Fatalf("device cancel = %d %s", response.Code, response.Body)
	}
	for attempt := range 2 {
		if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, erasesAt)); response.Code != http.StatusConflict || response.Body.String() != problemEraseScheduleCancelled {
			t.Fatalf("retry %d after cancel = %d %s", attempt, response.Code, response.Body)
		}
	}
	got := readSchedule(t, serve(h, http.MethodGet, schedulePath(id), ""))
	if got.ID != schedule || got.State != "cancelled" || got.CancelledAt == nil {
		t.Fatalf("schedule after the retries = %+v", got)
	}
	var by string
	if err := f.base.QueryRow(context.Background(), "SELECT cancelled_by FROM "+pgx.Identifier{f.schema, "node_tenant_erase_schedules"}.Sanitize()+" WHERE tenant_id = $1", id.String()).Scan(&by); err != nil || by != "device" {
		t.Fatalf("cancelled_by = %q, %v", by, err)
	}
	if record, _, err := deps.Directory.ByID(context.Background(), id); err != nil || record.EraseScheduledAt != nil || record.EraseScheduleReason != "" {
		t.Fatalf("record after cancel = %+v, %v; want no schedule", record, err)
	}
	// The cancelled ID can't be erased with either.
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/erase", scheduledEraseBody(schedule)); response.Code != http.StatusConflict || response.Body.String() != problemEraseScheduleCancelled {
		t.Fatalf("erase with the cancelled ID = %d %s", response.Code, response.Body)
	}
}

func TestLiveAnotherScheduleWhileOneIsActiveIsRefused(t *testing.T) {
	f := newAdminLive(t)
	deps := f.dependencies(f.keys)
	h := NewHandler(deps)
	id := f.liveTenant(t, "schedule-another.eu.sync.plainpost.dev")
	other := f.liveTenant(t, "schedule-neighbour.eu.sync.plainpost.dev")
	erasesAt := time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour)
	first, second := uuid.NewString(), uuid.NewString()
	if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(first, erasesAt)); response.Code != http.StatusCreated {
		t.Fatalf("set A = %d %s", response.Code, response.Body)
	}
	if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(second, erasesAt)); response.Code != http.StatusConflict || response.Body.String() != problemEraseScheduleExists {
		t.Fatalf("set B while A is scheduled = %d %s", response.Code, response.Body)
	}
	// A schedule ID is one tenant's: another tenant can't take it.
	if response := serve(h, http.MethodPost, schedulePath(other), scheduleBody(first, erasesAt)); response.Code != http.StatusConflict || response.Body.String() != problemEraseScheduleExists {
		t.Fatalf("set A on another tenant = %d %s", response.Code, response.Body)
	}
	if response := deviceCancel(f.deviceRoute(t, id, deps.Directory)); response.Code != http.StatusOK || response.Body.String() != cancelResultCancelled {
		t.Fatalf("device cancel = %d %s", response.Code, response.Body)
	}
	created := serve(h, http.MethodPost, schedulePath(id), scheduleBody(second, erasesAt.Add(time.Hour)))
	if created.Code != http.StatusCreated {
		t.Fatalf("set B after cancel = %d %s", created.Code, created.Body)
	}
	got := readSchedule(t, created)
	if got.ID != second || got.State != "scheduled" || got.CancelledAt != nil || got.ErasesAt != wireTime(erasesAt.Add(time.Hour)) {
		t.Fatalf("B = %+v", got)
	}
	// A late retry of the cancelled A while B is in force is still A's
	// answer, not B's.
	if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(first, erasesAt)); response.Code != http.StatusConflict || response.Body.String() != problemEraseScheduleCancelled {
		t.Fatalf("retry A while B is scheduled = %d %s", response.Code, response.Body)
	}
}

// Every schedule ID is kept: once B replaced a cancelled A and was itself
// cancelled, a late retry of A still can't revive it.
func TestLiveACancelledIDStaysCancelledAfterAReplacement(t *testing.T) {
	f := newAdminLive(t)
	deps := f.dependencies(f.keys)
	h := NewHandler(deps)
	id := f.liveTenant(t, "schedule-replaced.eu.sync.plainpost.dev")
	device := f.deviceRoute(t, id, deps.Directory)
	erasesAt := time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour)
	first, second := uuid.NewString(), uuid.NewString()
	for _, schedule := range []string{first, second} {
		if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, erasesAt)); response.Code != http.StatusCreated {
			t.Fatalf("set %s = %d %s", schedule, response.Code, response.Body)
		}
		if response := deviceCancel(device); response.Code != http.StatusOK || response.Body.String() != cancelResultCancelled {
			t.Fatalf("cancel %s = %d %s", schedule, response.Code, response.Body)
		}
	}
	for name, schedule := range map[string]string{"A": first, "B": second} {
		if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, erasesAt)); response.Code != http.StatusConflict || response.Body.String() != problemEraseScheduleCancelled {
			t.Fatalf("retry %s = %d %s", name, response.Code, response.Body)
		}
	}
	// GET reads the latest; both rows are kept.
	if got := readSchedule(t, serve(h, http.MethodGet, schedulePath(id), "")); got.ID != second || got.State != "cancelled" {
		t.Fatalf("GET = %+v; want B cancelled", got)
	}
	var rows int
	if err := f.base.QueryRow(context.Background(), "SELECT count(*) FROM "+pgx.Identifier{f.schema, "node_tenant_erase_schedules"}.Sanitize()+" WHERE tenant_id = $1 AND state = 'cancelled'", id.String()).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("cancelled rows = %d, %v; want 2", rows, err)
	}
	if record, _, err := deps.Directory.ByID(context.Background(), id); err != nil || record.EraseScheduledAt != nil {
		t.Fatalf("record = %+v, %v; want no schedule", record, err)
	}
	// A third ID is a new start-over.
	if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(uuid.NewString(), erasesAt)); response.Code != http.StatusCreated {
		t.Fatalf("set C = %d %s", response.Code, response.Body)
	}
}

func TestLiveScheduledEraseNeedsTheScheduleInForce(t *testing.T) {
	f := newAdminLive(t)
	h := NewHandler(f.dependencies(f.keys))
	ctx := context.Background()
	erasesAt := time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour)

	scheduled := f.liveTenant(t, "schedule-erase.eu.sync.plainpost.dev")
	schedule := uuid.NewString()
	if response := serve(h, http.MethodPost, schedulePath(scheduled), scheduleBody(schedule, erasesAt)); response.Code != http.StatusCreated {
		t.Fatalf("set = %d %s", response.Code, response.Body)
	}
	// The Node does not check the due time: the operator owns it.
	erase := serve(h, http.MethodPost, "/admin/v1/tenants/"+scheduled.String()+"/erase", scheduledEraseBody(schedule))
	if erase.Code != http.StatusAccepted || !strings.Contains(erase.Body.String(), `"lifecycle":"erasing"`) || !strings.Contains(erase.Body.String(), `"phase":"requested"`) {
		t.Fatalf("scheduled erase = %d %s", erase.Code, erase.Body)
	}
	if got := readSchedule(t, serve(h, http.MethodGet, schedulePath(scheduled), "")); got.State != "consumed" || got.ID != schedule || got.CancelledAt != nil {
		t.Fatalf("schedule after the erase = %+v", got)
	}
	if again := serve(h, http.MethodPost, "/admin/v1/tenants/"+scheduled.String()+"/erase", scheduledEraseBody(schedule)); again.Code != http.StatusAccepted || again.Body.String() != erase.Body.String() {
		t.Fatalf("repeat = %d %s; want %s", again.Code, again.Body, erase.Body)
	}
	// An erasing tenant takes no new schedule.
	if response := serve(h, http.MethodPost, schedulePath(scheduled), scheduleBody(uuid.NewString(), erasesAt)); response.Code != http.StatusConflict || response.Body.String() != problemTenantErasing {
		t.Fatalf("set on an erasing tenant = %d %s", response.Code, response.Body)
	}

	cancelled := f.liveTenant(t, "schedule-no-erase.eu.sync.plainpost.dev")
	cancelledID := uuid.NewString()
	if response := serve(h, http.MethodPost, schedulePath(cancelled), scheduleBody(cancelledID, erasesAt)); response.Code != http.StatusCreated {
		t.Fatalf("set = %d %s", response.Code, response.Body)
	}
	if _, outcome, err := f.runtime.CancelTenantEraseSchedule(ctx, cancelled, nodepostgres.EraseScheduleByDevice, time.Now()); err != nil || outcome != nodepostgres.EraseScheduleCancelCancelled {
		t.Fatalf("cancel = %q, %v", outcome, err)
	}
	for name, body := range map[string]string{"the cancelled ID": scheduledEraseBody(cancelledID), "another ID": scheduledEraseBody(uuid.NewString())} {
		if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+cancelled.String()+"/erase", body); response.Code != http.StatusConflict || response.Body.String() != problemEraseScheduleCancelled {
			t.Fatalf("erase with %s = %d %s", name, response.Code, response.Body)
		}
	}
	if _, erased, err := f.runtime.TenantErasure(ctx, cancelled); err != nil || erased {
		t.Fatalf("a refused scheduled erase wrote a receipt: %t, %v", erased, err)
	}
	if read := serve(h, http.MethodGet, "/admin/v1/tenants/"+cancelled.String(), ""); !strings.Contains(read.Body.String(), `"lifecycle":"active"`) || strings.Contains(read.Body.String(), `"erase"`) {
		t.Fatalf("tenant after the refused erase = %s", read.Body)
	}
	// A tenant that never had a schedule, and a replaced schedule, refuse too.
	bare := f.liveTenant(t, "schedule-bare.eu.sync.plainpost.dev")
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+bare.String()+"/erase", scheduledEraseBody(uuid.NewString())); response.Code != http.StatusConflict || response.Body.String() != problemEraseScheduleCancelled {
		t.Fatalf("erase with no schedule = %d %s", response.Code, response.Body)
	}
	replacement := uuid.NewString()
	if response := serve(h, http.MethodPost, schedulePath(cancelled), scheduleBody(replacement, erasesAt)); response.Code != http.StatusCreated {
		t.Fatalf("replace = %d %s", response.Code, response.Body)
	}
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+cancelled.String()+"/erase", scheduledEraseBody(cancelledID)); response.Code != http.StatusConflict || response.Body.String() != problemEraseScheduleCancelled {
		t.Fatalf("erase with the replaced ID = %d %s", response.Code, response.Body)
	}
	// An unknown tenant is 404, as without the member.
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+tenant.NewID().String()+"/erase", scheduledEraseBody(uuid.NewString())); response.Code != http.StatusNotFound || response.Body.String() != problemNotFound {
		t.Fatalf("scheduled erase of an unknown tenant = %d %s", response.Code, response.Body)
	}
	// The device's cancel after the erase began is erase_underway.
	if response := deviceCancel(f.deviceRoute(t, scheduled, f.runtime.TenantDirectory(0))); response.Code != http.StatusConflict || response.Body.String() != cancelEraseUnderway {
		t.Fatalf("device cancel after the erase = %d %s", response.Code, response.Body)
	}
}

// Review focus: a device cancels a scheduled erase while the operator is
// erasing it. Exactly one wins: the cancel answers cancelled and the erase
// 409 erase_schedule_cancelled with nothing written, or the erase answers
// 202 and the cancel 409 erase_underway.
func TestLiveCancelAndScheduledEraseRaceHasOneWinner(t *testing.T) {
	f := newAdminLive(t)
	deps := f.dependencies(f.keys)
	h := NewHandler(deps)
	ctx := context.Background()
	erasesAt := time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour)
	wins := map[string]int{}
	for round := range 50 {
		id := f.liveTenant(t, fmt.Sprintf("race-%02d.eu.sync.plainpost.dev", round))
		schedule := uuid.NewString()
		if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, erasesAt)); response.Code != http.StatusCreated {
			t.Fatalf("round %d set = %d %s", round, response.Code, response.Body)
		}
		device := f.deviceRoute(t, id, deps.Directory)
		var cancel, erase *httptest.ResponseRecorder
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		// The cancel is the shorter path, so each round delays one side by
		// up to 4 ms, alternating, and both orders (and the overlaps
		// between them) happen.
		jitter := time.Duration(rand.IntN(4000)) * time.Microsecond
		go func() {
			defer wg.Done()
			<-start
			if round%2 == 0 {
				time.Sleep(jitter)
			}
			cancel = deviceCancel(device)
		}()
		go func() {
			defer wg.Done()
			<-start
			if round%2 == 1 {
				time.Sleep(jitter)
			}
			erase = serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/erase", scheduledEraseBody(schedule))
		}()
		close(start)
		wg.Wait()
		_, erased, err := f.runtime.TenantErasure(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		state := readSchedule(t, serve(h, http.MethodGet, schedulePath(id), "")).State
		switch {
		case cancel.Code == http.StatusOK && cancel.Body.String() == cancelResultCancelled &&
			erase.Code == http.StatusConflict && erase.Body.String() == problemEraseScheduleCancelled:
			if erased || state != "cancelled" {
				t.Fatalf("round %d: the cancel won but receipt %t, schedule %s", round, erased, state)
			}
			wins["cancel"]++
		case erase.Code == http.StatusAccepted &&
			cancel.Code == http.StatusConflict && cancel.Body.String() == cancelEraseUnderway:
			if !erased || state != "consumed" {
				t.Fatalf("round %d: the erase won but receipt %t, schedule %s", round, erased, state)
			}
			wins["erase"]++
		default:
			t.Fatalf("round %d: cancel %d %s, erase %d %s: not exactly one winner", round, cancel.Code, cancel.Body, erase.Code, erase.Body)
		}
	}
	t.Logf("winners over 50 rounds: %v", wins)
	if wins["cancel"] == 0 || wins["erase"] == 0 {
		t.Fatalf("winners over 50 rounds: %v; want each side to win at least once", wins)
	}
}

// The same race, ordered by the database: a side transaction holds the
// tenant row FOR UPDATE until both requests wait on it, then lets go.
// Whichever the lock queue serves first wins, and the other answers as the
// loser; never both, never neither.
func TestLiveCancelAndScheduledEraseQueuedOnTheTenantRowHaveOneWinner(t *testing.T) {
	f := newAdminLive(t)
	deps := f.dependencies(f.keys)
	h := NewHandler(deps)
	ctx := context.Background()
	erasesAt := time.Now().UTC().Truncate(time.Second).Add(7 * 24 * time.Hour)
	wins := map[string]int{}
	for round := range 6 {
		id := f.liveTenant(t, fmt.Sprintf("queued-%02d.eu.sync.plainpost.dev", round))
		schedule := uuid.NewString()
		if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, erasesAt)); response.Code != http.StatusCreated {
			t.Fatalf("round %d set = %d %s", round, response.Code, response.Body)
		}
		side, err := f.base.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := side.Exec(ctx, "SELECT 1 FROM "+pgx.Identifier{f.schema, "node_tenants"}.Sanitize()+" WHERE tenant_id = $1 FOR UPDATE", id.String()); err != nil {
			t.Fatal(err)
		}
		var holder int32
		if err := side.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&holder); err != nil {
			t.Fatal(err)
		}
		device := f.deviceRoute(t, id, deps.Directory)
		var cancel, erase *httptest.ResponseRecorder
		var wg sync.WaitGroup
		wg.Add(2)
		// Alternate who queues first.
		first, second := func() { cancel = deviceCancel(device) }, func() {
			erase = serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/erase", scheduledEraseBody(schedule))
		}
		if round%2 == 1 {
			first, second = second, first
		}
		waitBlocked := func(want int) {
			t.Helper()
			deadline := time.Now().Add(10 * time.Second)
			for {
				var blocked int
				// Only the request backends queued behind the holder count: the first
				// waits on the holder, the second on the first (the row's tuple-lock
				// queue), so follow pg_blocking_pids from the holder down. Sessions
				// that wait on anything else do not match.
				if err := f.base.QueryRow(ctx, `WITH RECURSIVE queued(pid) AS (
	SELECT pid FROM pg_stat_activity WHERE datname = current_database() AND pg_blocking_pids(pid) @> ARRAY[$1::int]
	UNION
	SELECT a.pid FROM pg_stat_activity a JOIN queued q ON pg_blocking_pids(a.pid) @> ARRAY[q.pid] WHERE a.datname = current_database()
) SELECT count(*) FROM queued`, holder).Scan(&blocked); err != nil {
					t.Fatal(err)
				}
				if blocked >= want {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("round %d: %d requests wait on the tenant row; want %d", round, blocked, want)
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		go func() { defer wg.Done(); first() }()
		waitBlocked(1)
		go func() { defer wg.Done(); second() }()
		waitBlocked(2)
		if err := side.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		_, erased, err := f.runtime.TenantErasure(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case cancel.Code == http.StatusOK && cancel.Body.String() == cancelResultCancelled &&
			erase.Code == http.StatusConflict && erase.Body.String() == problemEraseScheduleCancelled && !erased:
			wins["cancel"]++
		case erase.Code == http.StatusAccepted && cancel.Code == http.StatusConflict && cancel.Body.String() == cancelEraseUnderway && erased:
			wins["erase"]++
		default:
			t.Fatalf("round %d: cancel %d %s, erase %d %s, receipt %t: not exactly one winner", round, cancel.Code, cancel.Body, erase.Code, erase.Body, erased)
		}
	}
	t.Logf("winners over 6 queued rounds: %v", wins)
	if wins["cancel"] == 0 || wins["erase"] == 0 {
		t.Fatalf("winners = %v; the first in the lock queue should win, so each side should win", wins)
	}
}

func TestLiveDeviceCancelWithNothingScheduledIsNone(t *testing.T) {
	f := newAdminLive(t)
	deps := f.dependencies(f.keys)
	h := NewHandler(deps)
	id := f.liveTenant(t, "schedule-none.eu.sync.plainpost.dev")
	device := f.deviceRoute(t, id, deps.Directory)
	if response := deviceCancel(device); response.Code != http.StatusOK || response.Body.String() != cancelResultNone || response.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("cancel with nothing scheduled = %d %s", response.Code, response.Body)
	}
	if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(uuid.NewString(), time.Now().Add(time.Hour))); response.Code != http.StatusCreated {
		t.Fatalf("set = %d %s", response.Code, response.Body)
	}
	// Two devices tap cancel: the first cancels, the second's is harmless.
	if response := deviceCancel(device); response.Code != http.StatusOK || response.Body.String() != cancelResultCancelled {
		t.Fatalf("first cancel = %d %s", response.Code, response.Body)
	}
	if response := deviceCancel(device); response.Code != http.StatusOK || response.Body.String() != cancelResultNone {
		t.Fatalf("second cancel = %d %s", response.Code, response.Body)
	}
}

func TestLiveOperatorClearsTheSchedule(t *testing.T) {
	f := newAdminLive(t)
	deps := f.dependencies(f.keys)
	h := NewHandler(deps)
	id := f.liveTenant(t, "schedule-clear.eu.sync.plainpost.dev")
	schedule := uuid.NewString()
	if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, time.Now().Add(48*time.Hour))); response.Code != http.StatusCreated {
		t.Fatalf("set = %d %s", response.Code, response.Body)
	}
	if record, _, err := deps.Directory.ByID(context.Background(), id); err != nil || record.EraseScheduledAt == nil {
		t.Fatalf("record before clear = %+v, %v", record, err)
	}
	cleared := serve(h, http.MethodDelete, schedulePath(id), "")
	if cleared.Code != http.StatusOK {
		t.Fatalf("DELETE = %d %s", cleared.Code, cleared.Body)
	}
	got := readSchedule(t, cleared)
	if got.ID != schedule || got.State != "cancelled" || got.CancelledAt == nil {
		t.Fatalf("cleared = %s", cleared.Body)
	}
	var by string
	if err := f.base.QueryRow(context.Background(), "SELECT cancelled_by FROM "+pgx.Identifier{f.schema, "node_tenant_erase_schedules"}.Sanitize()+" WHERE tenant_id = $1", id.String()).Scan(&by); err != nil || by != "operator" {
		t.Fatalf("cancelled_by = %q, %v", by, err)
	}
	if record, _, err := deps.Directory.ByID(context.Background(), id); err != nil || record.EraseScheduledAt != nil {
		t.Fatalf("record after clear = %+v, %v", record, err)
	}
	if again := serve(h, http.MethodDelete, schedulePath(id), ""); again.Code != http.StatusNotFound || again.Body.String() != problemNotFound {
		t.Fatalf("second DELETE = %d %s", again.Code, again.Body)
	}
	if response := serve(h, http.MethodDelete, schedulePath(tenant.NewID()), ""); response.Code != http.StatusNotFound {
		t.Fatalf("DELETE of an unknown tenant = %d %s", response.Code, response.Body)
	}
	if read := serve(h, http.MethodGet, schedulePath(id), ""); read.Code != http.StatusOK || read.Body.String() != cleared.Body.String() {
		t.Fatalf("GET after clear = %d %s", read.Code, read.Body)
	}
}

// The purge deletes the tenant's schedules except the consumed one, which
// outlives it with the erase receipt: a retried scheduled erase answers
// that receipt (202, erased).
func TestLivePurgeRemovesTheSchedule(t *testing.T) {
	f := newAdminLive(t)
	ctx := context.Background()
	deps := f.dependencies(f.keys)
	h := NewHandler(deps)
	if created := serve(h, http.MethodPost, "/admin/v1/tenants", createBody(testOrigin)); created.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", created.Code, created.Body)
	}
	id := f.createdTenantID(t)
	cancelled := uuid.NewString()
	if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(cancelled, time.Now().Add(time.Hour))); response.Code != http.StatusCreated {
		t.Fatalf("set the first = %d %s", response.Code, response.Body)
	}
	if response := serve(h, http.MethodDelete, schedulePath(id), ""); response.Code != http.StatusOK {
		t.Fatalf("clear = %d %s", response.Code, response.Body)
	}
	schedule := uuid.NewString()
	if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(schedule, time.Now().Add(time.Hour))); response.Code != http.StatusCreated {
		t.Fatalf("set = %d %s", response.Code, response.Body)
	}
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/erase", scheduledEraseBody(schedule)); response.Code != http.StatusAccepted {
		t.Fatalf("scheduled erase = %d %s", response.Code, response.Body)
	}
	claim, claimed, err := f.runtime.ClaimTenantErase(ctx, "admin-test", time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim = %t, %v", claimed, err)
	}
	for _, to := range []nodepostgres.TenantErasePhase{nodepostgres.TenantEraseWorkersStopped, nodepostgres.TenantEraseProviderDrained, nodepostgres.TenantEraseKeyDestroyed} {
		if err := f.runtime.AdvanceTenantErase(ctx, "admin-test", claim, to, claim.Report, time.Now()); err != nil {
			t.Fatalf("advance to %s: %v", to, err)
		}
		claim.Phase = to
	}
	if err := f.keys.Destroy(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.saga(t, f.keys, deps.Directory).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if read := serve(h, http.MethodGet, "/admin/v1/tenants/"+id.String(), ""); !strings.Contains(read.Body.String(), `"phase":"purged"`) {
		t.Fatalf("tenant after the saga = %s", read.Body)
	}
	rows, err := f.base.Query(ctx, "SELECT schedule_id::text, state FROM "+pgx.Identifier{f.schema, "node_tenant_erase_schedules"}.Sanitize()+" WHERE tenant_id = $1", id.String())
	if err != nil {
		t.Fatal(err)
	}
	kept, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var scheduleID, state string
		err := row.Scan(&scheduleID, &state)
		return scheduleID + ":" + state, err
	})
	if err != nil || len(kept) != 1 || kept[0] != schedule+":consumed" {
		t.Fatalf("schedule rows after the purge = %v, %v; want only %s consumed", kept, err, schedule)
	}
	if got := readSchedule(t, serve(h, http.MethodGet, schedulePath(id), "")); got.ID != schedule || got.State != "consumed" {
		t.Fatalf("GET after the purge = %+v", got)
	}
	// A retried scheduled erase answers the receipt: the tenant is erased.
	retry := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/erase", scheduledEraseBody(schedule))
	if retry.Code != http.StatusAccepted || !strings.Contains(retry.Body.String(), `"lifecycle":"erased"`) || !strings.Contains(retry.Body.String(), `"phase":"purged"`) {
		t.Fatalf("scheduled erase after the purge = %d %s", retry.Code, retry.Body)
	}
	// The cleared ID went with the tenant's rows; an erased tenant takes no
	// new schedule.
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/erase", scheduledEraseBody(cancelled)); response.Code != http.StatusConflict || response.Body.String() != problemEraseScheduleCancelled {
		t.Fatalf("erase with the cleared ID after the purge = %d %s", response.Code, response.Body)
	}
	if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(uuid.NewString(), time.Now().Add(time.Hour))); response.Code != http.StatusConflict || response.Body.String() != problemTenantErasing {
		t.Fatalf("set on an erased tenant = %d %s", response.Code, response.Body)
	}
}

// A move would drop the schedule (a directory table), so a tenant with one
// in force is not exported: 409 erase_schedule_exists, nothing written.
// Cleared, it exports.
func TestLiveExportIsRefusedWhileAnEraseIsScheduled(t *testing.T) {
	f := newAdminLive(t)
	deps := f.dependencies(f.keys)
	root := attachmenttest.Root(t)
	deps.Exporter = &tenantexport.Exporter{Repository: f.runtime, Blobs: func(_ context.Context, id tenant.ID) (attachment.BlobStore, error) {
		return attachment.NewFilesystemBlobStore(root, attachment.TenantNamespace(id))
	}, Keys: f.keys.(tenantkeys.ArchiveKeys)}
	h := NewHandler(deps)
	if created := serve(h, http.MethodPost, "/admin/v1/tenants", createBody(testOrigin)); created.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", created.Code, created.Body)
	}
	id := f.createdTenantID(t)
	if response := serve(h, http.MethodPost, schedulePath(id), scheduleBody(uuid.NewString(), time.Now().Add(time.Hour))); response.Code != http.StatusCreated {
		t.Fatalf("set = %d %s", response.Code, response.Body)
	}
	refused := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/export", "")
	if refused.Code != http.StatusConflict || refused.Body.String() != problemEraseScheduleExists {
		t.Fatalf("export while scheduled = %d %s", refused.Code, refused.Body)
	}
	// Nor is it held for a move: the schedule would not travel.
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/move/begin", ""); response.Code != http.StatusConflict || response.Body.String() != problemEraseScheduleExists {
		t.Fatalf("move/begin while scheduled = %d %s", response.Code, response.Body)
	}
	if response := serve(h, http.MethodDelete, schedulePath(id), ""); response.Code != http.StatusOK {
		t.Fatalf("clear = %d %s", response.Code, response.Body)
	}
	// Only a tenant held for its move is exported (NL-3).
	if response := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/move/begin", ""); response.Code != http.StatusOK {
		t.Fatalf("move/begin after the clear = %d %s", response.Code, response.Body)
	}
	exported := serve(h, http.MethodPost, "/admin/v1/tenants/"+id.String()+"/export", "")
	if exported.Code != http.StatusOK || exported.Header().Get("Content-Type") != "application/vnd.plainpost.tenant-archive" || exported.Body.Len() == 0 {
		t.Fatalf("export after the clear = %d (%d bytes)", exported.Code, exported.Body.Len())
	}
}

// The runtime role can't touch the schedule table except through the
// definers.
func TestLiveRuntimeRoleReadsSchedulesOnlyThroughDefiners(t *testing.T) {
	f := newAdminLive(t)
	ctx := context.Background()
	var role string
	if err := f.base.QueryRow(ctx, "SELECT rolname FROM pg_roles WHERE rolname LIKE 'plainpost_rt_%' ORDER BY oid DESC LIMIT 1").Scan(&role); err != nil {
		t.Fatal(err)
	}
	var any, public bool
	if err := f.base.QueryRow(ctx, "SELECT has_table_privilege($1, $2::regclass, 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER'), has_function_privilege('public', $3::regprocedure, 'EXECUTE')",
		role, pgx.Identifier{f.schema, "node_tenant_erase_schedules"}.Sanitize(), pgx.Identifier{f.schema}.Sanitize()+".plainpost_cancel_tenant_erase_schedule(uuid, text, timestamptz)").Scan(&any, &public); err != nil {
		t.Fatal(err)
	}
	if any || public {
		t.Fatalf("runtime table privilege %t, PUBLIC execute %t", any, public)
	}
}
