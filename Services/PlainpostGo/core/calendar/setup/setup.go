// Package setup is a calendar connection's setup outside its journal: the
// provider exchange and discovery a new or reconnected connection runs
// (Prepare), the stored credential it promotes, the keyed request digest, and
// the bounded failure codes a setup settles with. The host keeps the journal,
// its secret store and its authority checks.
package setup

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/caldav"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
)

// Prepared is a setup's exchanged credential and discovered catalog, journaled
// before the credential is promoted.
type Prepared struct {
	Credential      []byte
	Collections     []calendar.Collection
	AttendeeAddress string
	Delivery        calendar.DeliveryOwner
}

// CalDAVConfiguration is a CalDAV connection's configuration. Its JSON form is
// the stored CalDAV credential, so its field names and order are the
// node-calendar-v1 `caldav` configuration's.
type CalDAVConfiguration struct {
	Endpoint                string   `json:"endpoint"`
	Username                string   `json:"username"`
	Password                string   `json:"password"`
	ApprovedRedirectOrigins []string `json:"approvedRedirectOrigins"`
}

// Mode is how a Google connection gets its grant.
type Mode string

const (
	// ModeAuthorization exchanges a calendar consent's authorization code as
	// the host's OAuth client (the Node's Google connection).
	ModeAuthorization Mode = ""
	// ModeExistingGrant uses the account's mail grant (decision 15, the
	// device's Direct Google account): calendars are listed with the account's
	// token from Providers.GoogleTokens; no code is exchanged, no client
	// secret is needed, and no token is stored with the connection.
	ModeExistingGrant Mode = "existingGrant"
)

// ExistingGrantCredential is the stored credential of an existing-grant
// Google connection. It names the grant and holds no token, so nothing that
// reads a connection's credential (a disconnect, a tenant erase) can find a
// refresh token to revoke: the grant is mail's too, and only removing the
// account revokes it.
var ExistingGrantCredential = []byte(`{"grant":"account"}`)

// IsExistingGrant reports whether a stored Google credential is
// ExistingGrantCredential.
func IsExistingGrant(credential []byte) bool {
	return bytes.Equal(credential, ExistingGrantCredential)
}

// Request is what Prepare needs of a validated connection command: Google's
// authorization for a Google connection (or ModeExistingGrant), the
// configuration for a CalDAV one.
type Request struct {
	Kind            calendar.ProviderKind
	Mode            Mode
	Google          *google.Authorization
	CalDAV          *CalDAVConfiguration
	AttendeeAddress *string
}

// Providers are the provider clients a setup talks to: the host's OAuth client
// and network policy (assembly.Network).
type Providers struct {
	OAuth google.OAuthConfig
	// Google is used for the OAuth exchange and Calendar API requests.
	Google *http.Client
	// CalDAV opens the checked CalDAV client for one configured endpoint and the
	// origins the person approved beyond it.
	CalDAV func(endpoint *url.URL, username, password string, approved ...string) (*caldav.Client, error)
	// GoogleTokens is the account's token source for ModeExistingGrant (the
	// device's, over the account's one refresher); nil refuses that mode.
	GoogleTokens google.TokenSource
}

// ErrExistingGrantUnavailable is a ModeExistingGrant setup without the
// account's token source, or on a provider other than Google.
var ErrExistingGrantUnavailable = errors.New("calendar_existing_grant_unavailable")

// Prepare exchanges a Google authorization or signs in to a CalDAV server and
// discovers the connection's calendars. Nothing is stored.
func Prepare(ctx context.Context, p Providers, q Request) (Prepared, error) {
	if q.Mode == ModeExistingGrant {
		return prepareExistingGrant(ctx, p, q)
	}
	if q.Mode != ModeAuthorization {
		return Prepared{}, calendar.ErrInvalid
	}
	if q.Kind == "google" {
		credential, err := google.Exchange(ctx, p.OAuth, *q.Google, p.Google)
		if err != nil {
			return Prepared{}, err
		}
		client := google.NewClient(credential, p.Google, nil).WithClientSecret(p.OAuth.ClientSecret)
		cols, err := client.Collections(ctx)
		if err != nil {
			return Prepared{}, err
		}
		raw, err := json.Marshal(credential)
		return Prepared{Credential: raw, Collections: cols, AttendeeAddress: credential.Email, Delivery: "google"}, err
	}
	cfg := q.CalDAV
	endpoint, err := url.Parse(cfg.Endpoint)
	if err != nil {
		return Prepared{}, err
	}
	client, err := p.CalDAV(endpoint, cfg.Username, cfg.Password, cfg.ApprovedRedirectOrigins...)
	if err != nil {
		return Prepared{}, err
	}
	cols, err := client.Collections(ctx)
	if err != nil {
		return Prepared{}, err
	}
	raw, err := json.Marshal(cfg)
	address := ""
	if q.AttendeeAddress != nil {
		address = *q.AttendeeAddress
	}
	// Delivery ownership is selected per collection by the command coordinator;
	// this connection default never claims server delivery without confirmation.
	return Prepared{Credential: raw, Collections: cols, AttendeeAddress: address, Delivery: "email"}, err
}

// prepareExistingGrant lists the account's calendars with its own token. The
// grant's scopes are the token source's to check: a grant without the calendar
// scopes, or a token Google refuses for scope, is google.ErrMissingConsent
// (FailureCode access_not_granted), and nothing is exchanged or stored.
func prepareExistingGrant(ctx context.Context, p Providers, q Request) (Prepared, error) {
	if q.Kind != "google" || p.GoogleTokens == nil || q.Google != nil || q.CalDAV != nil {
		return Prepared{}, ErrExistingGrantUnavailable
	}
	client := google.NewClientWithTokenSource(p.GoogleTokens, p.Google)
	cols, err := client.Collections(ctx)
	if err != nil {
		return Prepared{}, err
	}
	return Prepared{Credential: bytes.Clone(ExistingGrantCredential), Collections: cols, AttendeeAddress: client.PrimaryAddress(), Delivery: "google"}, nil
}

// StoredCredential is the stored form of a connection generation's credential.
// A Node tenant's erase reads Google refresh tokens out of it
// (tenanterase.CalendarRefreshToken); a guard test pins the two together.
type StoredCredential struct {
	Generation  uint64
	OperationID string
	Credential  []byte
}

// EncodeStoredCredential is a StoredCredential's stored bytes.
func EncodeStoredCredential(generation uint64, operationID string, credential []byte) ([]byte, error) {
	return json.Marshal(StoredCredential{Generation: generation, OperationID: operationID, Credential: credential})
}

// RowGeneration is the connection generation before a setup completes.
func RowGeneration(record calendar.SetupRecord) uint64 {
	if record.ExpectedGeneration > 0 {
		return record.ExpectedGeneration
	}
	return record.Generation
}

// Digest keys a setup request's digest with a host-held 32-byte account
// secret, so a stored digest cannot confirm a guessed password. Exact replays
// of the same request produce the same digest.
func Digest(key, body []byte) ([32]byte, error) {
	if len(key) != 32 {
		return [32]byte{}, calendar.ErrInvalid
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("plainpost-calendar-setup-digest-v1\x00"))
	mac.Write(body)
	var digest [32]byte
	copy(digest[:], mac.Sum(nil))
	return digest, nil
}
