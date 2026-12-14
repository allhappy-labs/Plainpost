package clientapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

const eraseScheduleCancelBody = `{"kind":"node-account.erase-schedule-cancel-request.v1"}`

// cancelCounter is a HostedPolicy.CancelEraseSchedule that counts its calls
// and answers state, err.
type cancelCounter struct {
	calls int
	state string
	err   error
}

func (c *cancelCounter) cancel(context.Context) (string, error) {
	c.calls++
	return c.state, c.err
}

func expectProblemBody(t *testing.T, name string, response *httptest.ResponseRecorder, status int, category NodeSyncProblem, reason ProblemReason) {
	t.Helper()
	want, err := EncodeProblemV1(Problem{Category: category, Reason: reason})
	if err != nil {
		t.Fatal(err)
	}
	if response.Code != status || !bytes.Equal(response.Body.Bytes(), want) {
		t.Fatalf("%s = %d %s; want %d %s", name, response.Code, response.Body, status, want)
	}
}

func TestDeviceCancelRouteShape(t *testing.T) {
	counter := &cancelCounter{state: EraseScheduleCancelled}
	policy := HostedPolicy{CancelEraseSchedule: counter.cancel}
	handler := hostedHTTPHandler(clientAPIHTTPPrincipal(t), &mailModeHTTPServiceSpy{}, policy, clientAPIHTTPReady)

	ok := serveHosted(handler, http.MethodPost, EraseScheduleCancelPath, strings.NewReader(eraseScheduleCancelBody))
	if ok.Code != http.StatusOK || ok.Body.String() != `{"kind":"node-account.erase-schedule-cancel-result.v1","state":"cancelled"}` {
		t.Fatalf("cancel = %d %s", ok.Code, ok.Body)
	}
	if ok.Header().Get("Cache-Control") != "no-store" || ok.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("cancel headers = %v", ok.Header())
	}
	if counter.calls != 1 {
		t.Fatalf("cancel calls = %d", counter.calls)
	}

	get := serveHosted(handler, http.MethodGet, EraseScheduleCancelPath, nil)
	expectProblemBody(t, "GET", get, http.StatusMethodNotAllowed, ProblemInvalidRequest, "")
	if get.Header().Get("Allow") != http.MethodPost || get.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("GET headers = %v", get.Header())
	}
	for name, body := range map[string]string{
		"empty object":  `{}`,
		"empty":         ``,
		"other kind":    `{"kind":"node-account.erase-authorization-request.v1"}`,
		"extra member":  `{"kind":"node-account.erase-schedule-cancel-request.v1","x":1}`,
		"whitespace":    `{ "kind":"node-account.erase-schedule-cancel-request.v1"}`,
		"trailing data": eraseScheduleCancelBody + `{}`,
	} {
		expectProblemBody(t, name, serveHosted(handler, http.MethodPost, EraseScheduleCancelPath, strings.NewReader(body)), http.StatusBadRequest, ProblemInvalidRequest, "")
	}
	expectProblemBody(t, "query", serveHosted(handler, http.MethodPost, EraseScheduleCancelPath+"?x=1", strings.NewReader(eraseScheduleCancelBody)), http.StatusBadRequest, ProblemInvalidRequest, "")
	textPlain := httptest.NewRequest(http.MethodPost, EraseScheduleCancelPath, strings.NewReader(eraseScheduleCancelBody))
	textPlain.Header.Set("Content-Type", "text/plain")
	wrongType := httptest.NewRecorder()
	handler.ServeHTTP(wrongType, textPlain)
	expectProblemBody(t, "text/plain", wrongType, http.StatusUnsupportedMediaType, ProblemInvalidRequest, "")
	if counter.calls != 1 {
		t.Fatalf("a refused request reached the cancel: %d calls", counter.calls)
	}

	// No principal (what the session middleware leaves for a non-member)
	// is 403 unauthorized.
	direct := httptest.NewRequest(http.MethodPost, EraseScheduleCancelPath, strings.NewReader(eraseScheduleCancelBody))
	direct.Header.Set("Content-Type", "application/json")
	unauthorized := httptest.NewRecorder()
	newTestHTTPHandler(HTTPDependencies{Service: &mailModeHTTPServiceSpy{}, ClientAPIReady: clientAPIHTTPReady, MutationReady: clientAPIHTTPReady, Hosted: policy}).ServeHTTP(unauthorized, direct)
	expectProblemBody(t, "no principal", unauthorized, http.StatusForbidden, ProblemUnauthorized, "")

	// Not ready: 503 before the cancel runs.
	notReady := hostedHTTPHandler(clientAPIHTTPPrincipal(t), &mailModeHTTPServiceSpy{}, policy, func(context.Context) error { return errors.New("starting") })
	expectProblemBody(t, "not ready", serveHosted(notReady, http.MethodPost, EraseScheduleCancelPath, strings.NewReader(eraseScheduleCancelBody)), http.StatusServiceUnavailable, ProblemUnavailable, "")
	if counter.calls != 1 {
		t.Fatalf("a request before admission reached the cancel: %d calls", counter.calls)
	}

	// Single mode (no cancel): the route does not exist.
	single := hostedHTTPHandler(clientAPIHTTPPrincipal(t), &mailModeHTTPServiceSpy{}, HostedPolicy{}, clientAPIHTTPReady)
	expectProblemBody(t, "single mode", serveHosted(single, http.MethodPost, EraseScheduleCancelPath, strings.NewReader(eraseScheduleCancelBody)), http.StatusNotFound, ProblemInvalidRequest, "")
}

func TestDeviceCancelAnswers(t *testing.T) {
	for name, test := range map[string]struct {
		state  string
		err    error
		status int
		body   string
	}{
		"none":      {state: EraseScheduleNone, status: http.StatusOK, body: `{"kind":"node-account.erase-schedule-cancel-result.v1","state":"none"}`},
		"underway":  {err: ErrEraseUnderway, status: http.StatusConflict},
		"failed":    {err: errors.New("database down"), status: http.StatusServiceUnavailable},
		"bad state": {state: "consumed", status: http.StatusServiceUnavailable},
	} {
		counter := &cancelCounter{state: test.state, err: test.err}
		handler := hostedHTTPHandler(clientAPIHTTPPrincipal(t), &mailModeHTTPServiceSpy{}, HostedPolicy{CancelEraseSchedule: counter.cancel}, clientAPIHTTPReady)
		response := serveHosted(handler, http.MethodPost, EraseScheduleCancelPath, strings.NewReader(eraseScheduleCancelBody))
		switch {
		case test.body != "":
			if response.Code != test.status || response.Body.String() != test.body {
				t.Fatalf("%s = %d %s", name, response.Code, response.Body)
			}
		case test.status == http.StatusConflict:
			expectProblemBody(t, name, response, http.StatusConflict, ProblemConflict, ReasonEraseUnderway)
		default:
			expectProblemBody(t, name, response, test.status, ProblemUnavailable, "")
		}
		if response.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s headers = %v", name, response.Header())
		}
	}
}

func TestStatusHostedCarriesTheScheduleCanonically(t *testing.T) {
	due := time.Date(2026, 11, 4, 10, 0, 0, 0, time.UTC)
	status := StatusResult{Revision: "2", State: "ready", Assignments: []DiscoveredMailbox{}, Hosted: &HostedStatus{State: tenant.Active, EraseSchedule: &EraseSchedule{At: due, Reason: EraseScheduleReasonStartOver}}}
	wire, err := EncodeStatusResultV1(status)
	if err != nil || !bytes.Contains(wire, []byte(`"hosted":{"eraseScheduleReason":"start_over","eraseScheduledAt":"2026-11-04T10:00:00Z","state":"active"}`)) {
		t.Fatalf("status wire = %s, %v", wire, err)
	}
	decoded, err := DecodeStatusResultV1(wire)
	if err != nil || decoded.Hosted == nil || decoded.Hosted.EraseSchedule == nil || !decoded.Hosted.EraseSchedule.At.Equal(due) || decoded.Hosted.EraseSchedule.Reason != "start_over" {
		t.Fatalf("decoded = %#v, %v", decoded.Hosted, err)
	}
	// Key order with every member: the lifecycle's own erasesAt is unrelated.
	pauses, erases := due.Add(time.Hour), due.Add(48*time.Hour)
	all, err := EncodeStatusResultV1(StatusResult{Revision: "2", State: "ready", Assignments: []DiscoveredMailbox{}, Hosted: &HostedStatus{State: tenant.Paused, PausesAt: &pauses, ErasesAt: &erases, EraseSchedule: &EraseSchedule{At: due, Reason: EraseScheduleReasonStartOver}}})
	if err != nil || !bytes.Contains(all, []byte(`"hosted":{"eraseScheduleReason":"start_over","eraseScheduledAt":"2026-11-04T10:00:00Z","erasesAt":"2026-11-06T10:00:00Z","pausesAt":"2026-11-04T11:00:00Z","state":"paused"}`)) {
		t.Fatalf("all members = %s, %v", all, err)
	}
	// One member without the other is refused.
	for name, bad := range map[string][]byte{
		"reason only":  bytes.Replace(wire, []byte(`"eraseScheduledAt":"2026-11-04T10:00:00Z",`), nil, 1),
		"time only":    bytes.Replace(wire, []byte(`"eraseScheduleReason":"start_over",`), nil, 1),
		"other reason": bytes.Replace(wire, []byte(`"start_over"`), []byte(`"other"`), 1),
		"fraction":     bytes.Replace(wire, []byte(`10:00:00Z`), []byte(`10:00:00.5Z`), 1),
	} {
		if bytes.Equal(bad, wire) {
			t.Fatalf("%s: the replacement did not apply", name)
		}
		if _, err := DecodeStatusResultV1(bad); err == nil {
			t.Fatalf("%s: DecodeStatusResultV1 accepted %s", name, bad)
		}
	}
	if _, err := EncodeStatusResultV1(StatusResult{Revision: "2", State: "ready", Assignments: []DiscoveredMailbox{}, Hosted: &HostedStatus{State: tenant.Active, EraseSchedule: &EraseSchedule{At: due, Reason: "other"}}}); err == nil {
		t.Fatal("EncodeStatusResultV1 accepted reason other")
	}
	principal := clientAPIHTTPPrincipalForPolicy()
	// The service truncates a fractional due time, and hides the schedule
	// of an erasing tenant (it reads as suspended and can't be cancelled).
	precise := due.Add(500 * time.Millisecond)
	served, err := (&Service{status: &clientAPIStatusStub{head: 2}, hosted: HostedPolicy{Lifecycle: func(context.Context) (HostedStatus, error) {
		return HostedStatus{State: tenant.Active, EraseSchedule: &EraseSchedule{At: precise, Reason: EraseScheduleReasonStartOver}}, nil
	}}}).Status(context.Background(), principal, StatusRequest{})
	if err != nil || served.Hosted == nil || served.Hosted.EraseSchedule == nil || !served.Hosted.EraseSchedule.At.Equal(due) {
		t.Fatalf("served = %#v, %v", served.Hosted, err)
	}
	erasing, err := (&Service{status: &clientAPIStatusStub{head: 2}, hosted: HostedPolicy{Lifecycle: func(context.Context) (HostedStatus, error) {
		return HostedStatus{State: tenant.Erasing, EraseSchedule: &EraseSchedule{At: due, Reason: EraseScheduleReasonStartOver}}, nil
	}}}).Status(context.Background(), principal, StatusRequest{})
	if err != nil || erasing.Hosted == nil || erasing.Hosted.State != tenant.Suspended || erasing.Hosted.EraseSchedule != nil {
		t.Fatalf("erasing = %#v, %v", erasing.Hosted, err)
	}
}

func TestEraseUnderwayIsAConflictReason(t *testing.T) {
	if ReasonEraseUnderway != "erase_underway" || !ReasonEraseUnderway.valid() || ReasonEraseUnderway.validForAccount() {
		t.Fatalf("erase_underway: valid %t, per account %t", ReasonEraseUnderway.valid(), ReasonEraseUnderway.validForAccount())
	}
	raw, err := EncodeProblemV1(Problem{Category: ProblemConflict, Reason: ReasonEraseUnderway})
	if err != nil || string(raw) != `{"category":"conflict","kind":"node-sync.problem.v1","reason":"erase_underway"}` {
		t.Fatalf("problem = %s, %v", raw, err)
	}
}
