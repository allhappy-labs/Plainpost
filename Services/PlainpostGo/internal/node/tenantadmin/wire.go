package tenantadmin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// The admin wire is canonical JSON: sorted keys, no whitespace, UTC times
// to the second. Every struct below lists its fields in key order, and no
// value holds a character json.Marshal escapes differently. The one nested
// exception is tenant-created's "bootstrap": the v3 Server Setup file's own
// bytes, in its frozen key order (capability, capabilityID,
// canonicalOrigin, ...), because the apps accept the file only in that order
// (SyncNodeBootstrapProfile.decode) and Sync Control passes it through.
//
// A lost 201 (Sync Control never read a create's response) has exactly one
// recovery: find the tenant by its origin (GET /admin/v1/tenants?origin=),
// erase it (POST …/erase) and, once purged, create it again. The genesis
// capability exists only in that response and is never issued twice, so a
// retried create answers 409 tenant_exists and the stranded tenant can only
// be erased. The full wire is Deploy/sync-node/runbooks/node-admin-wire.md.
const (
	kindTenantCreate     = "node-admin.tenant-create.v1"
	kindTenantCreated    = "node-admin.tenant-created.v1"
	kindTenant           = "node-admin.tenant.v1"
	kindLifecycleRequest = "node-admin.lifecycle-request.v1"
	kindEraseRequest     = "node-admin.erase-request.v1"
	kindKeyDestroyed     = "node-admin.key-destroyed.v1"
	kindErasures         = "node-admin.erasures.v1"
	kindProblem          = "node-admin.problem.v1"
	// The erase schedule (erase_schedule.v1): a set request and the
	// schedule a set, read or clear answers.
	kindEraseScheduleRequest = "node-admin.erase-schedule-request.v1"
	kindEraseSchedule        = "node-admin.erase-schedule.v1"
)

// lifecycleErased is the wire lifecycle of a purged tenant: its directory
// row is gone and only its erasure receipt answers.
const lifecycleErased = "erased"

// Problem codes. The set is closed: Sync Control maps each to its own state.
const (
	codeInvalidRequest = "invalid_request"
	codeNotFound       = "not_found"
	codeTenantExists   = "tenant_exists"
	// codeTenantErasing (409) refuses a pause, resume or suspend of an
	// erasing tenant: erasing is terminal.
	codeTenantErasing = "tenant_erasing"
	// codeTenantNotErasing (409) refuses a key-destroyed confirmation for a
	// tenant without an erase receipt.
	codeTenantNotErasing = "tenant_not_erasing"
	// codeEraseScheduleCancelled (409) refuses a set of a schedule ID a
	// device or operator cancelled (a retry never revives it), and a
	// scheduled erase whose schedule is cancelled, replaced or missing.
	codeEraseScheduleCancelled = "erase_schedule_cancelled"
	// codeEraseScheduleExists (409) refuses a set while another schedule ID
	// is in force, and a tenant export while any is (a move would drop it).
	codeEraseScheduleExists = "erase_schedule_exists"
	codeUnavailable         = "unavailable"
)

// maxRequestBytes bounds an admin request body.
const maxRequestBytes = 4096

const wireTimeLayout = "2006-01-02T15:04:05Z"

func wireTime(value time.Time) string { return value.UTC().Format(wireTimeLayout) }

func optionalWireTime(value *time.Time) *string {
	if value == nil {
		return nil
	}
	text := wireTime(*value)
	return &text
}

// tenantWire is node-admin.tenant.v1: lifecycle state only, never content,
// provider identities or account IDs. An erased (purged) tenant has no
// directory row: it carries neither createdAt nor origin, only its ID, the
// lifecycle "erased" and its erase.
type tenantWire struct {
	CreatedAt       string     `json:"createdAt,omitempty"`
	Erase           *eraseWire `json:"erase,omitempty"`
	ErasesAt        *string    `json:"erasesAt,omitempty"`
	GenesisComplete bool       `json:"genesisComplete"`
	ID              string     `json:"id"`
	Kind            string     `json:"kind"`
	Lifecycle       string     `json:"lifecycle"`
	Origin          string     `json:"origin,omitempty"`
	PausesAt        *string    `json:"pausesAt,omitempty"`
}

// eraseWire is a tenant's erase, present once it was requested.
// keyDestroyedAt appears only from phase key_destroyed on: it is the signal
// Sync Control and the apps map the erase confirmation copy from (the Node
// returns states, never copy).
// purgedAt appears only at phase purged: the tenant's rows and objects are
// gone and only this receipt remains.
type eraseWire struct {
	KeyDestroyedAt *string         `json:"keyDestroyedAt,omitempty"`
	Phase          string          `json:"phase"`
	PurgedAt       *string         `json:"purgedAt,omitempty"`
	Report         eraseReportWire `json:"report"`
	RequestedAt    string          `json:"requestedAt"`
}

// eraseReportWire is the erase report: counts only.
type eraseReportWire struct {
	CalendarFailed  int `json:"calendarFailed"`
	CalendarRevoked int `json:"calendarRevoked"`
	SendsFailed     int `json:"sendsFailed"`
	SendsSaved      int `json:"sendsSaved"`
	SnoozesFailed   int `json:"snoozesFailed"`
	SnoozesReturned int `json:"snoozesReturned"`
}

func newTenantWire(record tenant.Record, genesisComplete bool) tenantWire {
	return tenantWire{
		CreatedAt: wireTime(record.CreatedAt), ErasesAt: optionalWireTime(record.ErasesAt), GenesisComplete: genesisComplete,
		ID: record.ID.String(), Kind: kindTenant, Lifecycle: string(record.Lifecycle), Origin: record.Origin, PausesAt: optionalWireTime(record.PausesAt),
	}
}

// newEraseWire is erasure on the wire.
func newEraseWire(erasure nodepostgres.TenantErasure) *eraseWire {
	wire := &eraseWire{
		Phase: string(erasure.Phase), RequestedAt: wireTime(erasure.RequestedAt),
		Report: eraseReportWire{
			CalendarFailed: erasure.Report.CalendarFailed, CalendarRevoked: erasure.Report.CalendarRevoked,
			SendsFailed: erasure.Report.SendsFailed, SendsSaved: erasure.Report.SendsSaved,
			SnoozesFailed: erasure.Report.SnoozesFailed, SnoozesReturned: erasure.Report.SnoozesReturned,
		},
	}
	if erasure.Phase.KeyDestroyed() {
		wire.KeyDestroyedAt = optionalWireTime(erasure.KeyDestroyedAt)
	}
	if erasure.Phase == nodepostgres.TenantErasePurged {
		wire.PurgedAt = optionalWireTime(erasure.PurgedAt)
	}
	return wire
}

// newErasedTenantWire is a tenant whose row is gone: only its receipt
// remains. Its lifecycle is "erased" once the erase is purged.
func newErasedTenantWire(erasure nodepostgres.TenantErasure) tenantWire {
	lifecycle := lifecycleErased
	if erasure.Phase != nodepostgres.TenantErasePurged {
		lifecycle = string(tenant.Erasing)
	}
	return tenantWire{Erase: newEraseWire(erasure), ID: erasure.Tenant.String(), Kind: kindTenant, Lifecycle: lifecycle}
}

type problemWire struct {
	Code string `json:"code"`
	Kind string `json:"kind"`
}

type createRequest struct {
	Kind   *string `json:"kind"`
	Origin *string `json:"origin"`
}

var errInvalidRequest = errors.New("tenant admin request is invalid")

// decodeCreateRequest reads one node-admin.tenant-create.v1 object and
// returns its origin, which is canonical: tenant.CanonicalOrigin of its host
// and enrollment.CanonicalEndpoint (a public origin).
func decodeCreateRequest(w http.ResponseWriter, r *http.Request) (string, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		return "", errInvalidRequest
	}
	if err := exactMembers(body, "kind", "origin"); err != nil {
		return "", err
	}
	var request createRequest
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return "", errInvalidRequest
	}
	if request.Kind == nil || *request.Kind != kindTenantCreate || request.Origin == nil {
		return "", errInvalidRequest
	}
	origin := *request.Origin
	if err := checkCanonicalOrigin(origin); err != nil {
		return "", err
	}
	return origin, nil
}

// checkCanonicalOrigin accepts origin only when it is tenant.CanonicalOrigin
// of its host and enrollment.CanonicalEndpoint (a public origin): the check
// a create and an origin lookup share.
func checkCanonicalOrigin(origin string) error {
	host, ok := strings.CutPrefix(origin, "https://")
	if !ok {
		return errInvalidRequest
	}
	if canonical, err := tenant.CanonicalOrigin(host); err != nil || canonical != origin {
		return errInvalidRequest
	}
	if endpoint, err := enrollment.CanonicalEndpoint(origin); err != nil || endpoint != origin {
		return errInvalidRequest
	}
	return nil
}

// decodeOriginQuery reads the origin lookup's query: exactly one parameter,
// origin, once, holding a canonical origin.
func decodeOriginQuery(r *http.Request) (string, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || len(values) != 1 || len(values["origin"]) != 1 {
		return "", errInvalidRequest
	}
	origin := values["origin"][0]
	if err := checkCanonicalOrigin(origin); err != nil {
		return "", err
	}
	return origin, nil
}

// exactMembers checks body is one JSON object whose member names are each
// exactly one of allowed (encoding/json matches names case-insensitively),
// with no name twice and no null value, and nothing after it.
func exactMembers(body []byte, allowed ...string) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return errInvalidRequest
	}
	seen := make(map[string]bool, len(allowed))
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok || seen[name] || !slices.Contains(allowed, name) {
			return errInvalidRequest
		}
		seen[name] = true
		var value json.RawMessage
		if decoder.Decode(&value) != nil || bytes.Equal(value, []byte("null")) {
			return errInvalidRequest
		}
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return errInvalidRequest
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errInvalidRequest
	}
	return nil
}

func writeHeaders(w http.ResponseWriter, status int) {
	header := w.Header()
	header.Set("Content-Type", "application/json")
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		writeProblem(w, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	writeHeaders(w, status)
	_, _ = w.Write(body)
}

func writeProblem(w http.ResponseWriter, status int, code string) {
	body, _ := json.Marshal(problemWire{Code: code, Kind: kindProblem})
	writeHeaders(w, status)
	_, _ = w.Write(body)
}

// createdBody is node-admin.tenant-created.v1 around profile, the v3 Server
// Setup file without its newline. It is built in one buffer the caller owns
// and wipes, because it carries the raw capability.
func createdBody(profile []byte, created tenantWire) ([]byte, error) {
	profile = bytes.TrimSuffix(profile, []byte("\n"))
	if !json.Valid(profile) {
		return nil, errors.New("bootstrap profile is invalid")
	}
	tenantJSON, err := json.Marshal(created)
	if err != nil {
		return nil, err
	}
	const (
		head   = `{"bootstrap":`
		middle = `,"kind":"` + kindTenantCreated + `","tenant":`
	)
	body := make([]byte, 0, len(head)+len(profile)+len(middle)+len(tenantJSON)+1)
	body = append(body, head...)
	body = append(body, profile...)
	body = append(body, middle...)
	body = append(body, tenantJSON...)
	body = append(body, '}')
	return body, nil
}
