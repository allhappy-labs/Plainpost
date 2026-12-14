package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/caldav"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
)

func TestFailureCodesNameWhatWentWrong(t *testing.T) {
	for err, want := range map[error]string{
		&google.APIError{Code: google.CodeAuthorizationRejected, Status: 400}:    "authorization_rejected",
		&google.APIError{Code: google.CodeClientRejected, Status: 401}:           "client_rejected",
		&google.APIError{Code: google.CodeAPIDisabled, Status: 403}:              "api_disabled",
		&google.APIError{Code: google.CodeInsufficientScope, Status: 403}:        "access_not_granted",
		&google.APIError{Code: "x", Status: 401}:                                 "access_denied",
		&google.APIError{Code: "google_calendar_permission_denied", Status: 403}: "access_denied",
		&google.APIError{Code: "x", Status: 503}:                                 "unreachable",
		&google.APIError{Code: "x", Status: 418}:                                 "provider_error",
		&caldav.BackoffError{}:                                                   "unreachable",
		fmt.Errorf("wrapped: %w", context.DeadlineExceeded):                      "unreachable",
		fmt.Errorf("dial: %w", caldav.ErrAddressDenied):                          "address_not_allowed",
		google.ErrMissingConsent:                                                 "access_not_granted",
		calendar.ErrNotFound:                                                     "no_calendars",
		errors.New("caldav_dns_failed"):                                          "unreachable",
		errors.New("caldav_http_401"):                                            "access_denied",
		errors.New("caldav_expected_multistatus"):                                "no_calendars",
		errors.New("something else"):                                             "provider_error",
	} {
		if got := FailureCode(err); got != want {
			t.Errorf("%v: %q, want %q", err, got, want)
		}
	}
	if got := FailureCause(&google.APIError{Code: "google_calendar_backoff", Status: 429}); got != "google_calendar_backoff (HTTP 429)" {
		t.Fatal(got)
	}
	if got := FailureCause(errors.New(strings.Repeat("x", 200))); len(got) != 160 {
		t.Fatal(len(got))
	}
}

// The stored credential keeps the Node's stored field names, which a tenant's
// erase reads.
func TestStoredCredentialKeepsItsStoredForm(t *testing.T) {
	raw, err := EncodeStoredCredential(3, "op", []byte(`{"refresh_token":"r"}`))
	if err != nil || string(raw) != `{"Generation":3,"OperationID":"op","Credential":"eyJyZWZyZXNoX3Rva2VuIjoiciJ9"}` {
		t.Fatalf("%s %v", raw, err)
	}
	cfg, _ := json.Marshal(CalDAVConfiguration{Endpoint: "https://dav.example.test/", Username: "u", Password: "p"})
	if string(cfg) != `{"endpoint":"https://dav.example.test/","username":"u","password":"p","approvedRedirectOrigins":null}` {
		t.Fatal(string(cfg))
	}
}

func TestDigestIsKeyedAndStable(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	a, err := Digest(key, []byte("body"))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Digest(key, []byte("body"))
	c, _ := Digest(bytes.Repeat([]byte{8}, 32), []byte("body"))
	if a != b || a == c {
		t.Fatal("digest not keyed or not stable")
	}
	if _, err := Digest(key[:31], nil); !errors.Is(err, calendar.ErrInvalid) {
		t.Fatal(err)
	}
}

func TestRowGenerationIsThePreSetupGeneration(t *testing.T) {
	if RowGeneration(calendar.SetupRecord{ExpectedGeneration: 4, Generation: 5}) != 4 || RowGeneration(calendar.SetupRecord{Generation: 1}) != 1 {
		t.Fatal("row generation")
	}
}

func TestPrepareDiscoversThroughTheGivenCalDAVClient(t *testing.T) {
	opened := ""
	p := Providers{CalDAV: func(endpoint *url.URL, username, password string, _ ...string) (*caldav.Client, error) {
		opened = endpoint.String() + " " + username + " " + password
		return nil, errors.New("caldav_connect_failed")
	}}
	address := "me@example.test"
	_, err := Prepare(context.Background(), p, Request{Kind: "caldav", CalDAV: &CalDAVConfiguration{Endpoint: "https://dav.example.test/", Username: "u", Password: "p"}, AttendeeAddress: &address})
	if err == nil || opened != "https://dav.example.test/ u p" {
		t.Fatalf("%q %v", opened, err)
	}
}

// CAL-5: a discovery refused at a foreign origin settles origin_approval_required and names the origin.
func TestOriginDeniedAsksForApproval(t *testing.T) {
	err := fmt.Errorf("discovery: %w", &caldav.OriginDeniedError{Origin: "https://p07-caldav.icloud.com"})
	if FailureCode(err) != OriginApprovalRequiredCode || ApprovalOrigin(err) != "https://p07-caldav.icloud.com" {
		t.Fatalf("code %q origin %q", FailureCode(err), ApprovalOrigin(err))
	}
	// One that couldn't be approved (not https) stays a provider error.
	if code := FailureCode(&caldav.OriginDeniedError{}); code != "provider_error" {
		t.Fatalf("code %q", code)
	}
}
