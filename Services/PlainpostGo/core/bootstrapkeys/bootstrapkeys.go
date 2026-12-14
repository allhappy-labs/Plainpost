// Package bootstrapkeys keeps a device's account bootstrap manifest current at
// runtime (#87; docs/plans/2026-11-22-backup-root-design.md §6). The core holds
// the manifest the app bundles or a newer one fetched from Central, verified
// under the pinned offline roots (protocol/account's refresh rules), and kept in
// the device store's carried meta so a schema bump or a reset keeps it. The
// transport adds no trust: a response is accepted only if the pinned roots
// authenticate it.
package bootstrapkeys

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
)

// The production trust the apps ship: copies of
// Protocol/account-v1/fixtures/production-root-set.json and
// central-bootstrap-manifest-v1.json (TestEmbeddedTrustMatchesTheProtocolFixtures
// keeps them equal).
var (
	//go:embed production-root-set.json
	productionRootSet []byte
	//go:embed central-bootstrap-manifest-v1.json
	productionManifest []byte
)

// Trust is what a device pins and ships: the offline roots and the bundled
// manifest they authenticate.
type Trust struct {
	Roots   account.RootSet
	Bundled account.HeldManifests
}

// Production is the trust built into this core. The root set parses leniently:
// a backup still pending hand-over pins the primary only (design D3).
func Production() (Trust, error) {
	return NewTrust(productionRootSet, productionManifest)
}

// NewTrust parses a plainpost.offline-root-set.v1 descriptor and a bundled
// central.bootstrap-key-manifest.v1 document it must authenticate.
func NewTrust(rootSet, bundledManifest []byte) (Trust, error) {
	descriptor, err := account.ParseRootSetDescriptor(rootSet, true)
	if err != nil {
		return Trust{}, fmt.Errorf("bootstrap keys: root set: %w", err)
	}
	bundled, err := account.ParseBundledManifest(descriptor.Set, bundledManifest)
	if err != nil {
		return Trust{}, fmt.Errorf("bootstrap keys: bundled manifest: %w", err)
	}
	return Trust{Roots: descriptor.Set, Bundled: bundled}, nil
}

// Meta is the device store's client meta (core/store/sqlite: ClientMetaValue,
// SetClientMetaValue).
type Meta interface {
	ClientMetaValue(ctx context.Context, key string) (string, bool, error)
	SetClientMetaValue(ctx context.Context, key, value string) error
}

// MetaKey is the record's key: a "client.carried." key, which a schema bump or
// a reset carries over.
const MetaKey = "client.carried.bootstrap-manifest.v1"

// Failure says why the last check didn't authenticate a response.
type Failure string

const (
	FailureNetwork    Failure = "network"     // no answer: DNS, TLS, timeout, offline
	FailureHTTP       Failure = "http"        // an answer that isn't 200 with a body within the bound
	FailureInvalid    Failure = "invalid"     // account.RefreshReasonInvalid
	FailureNotCurrent Failure = "not_current" // account.RefreshReasonNotCurrent
	FailureConflict   Failure = "conflict"    // account.RefreshReasonConflict
)

// record is the persisted state: the kept response (empty: none) and the
// schedule's facts.
type record struct {
	Version     int        `json:"version"`
	Response    string     `json:"response,omitempty"`
	AttemptedAt *time.Time `json:"attemptedAt,omitempty"`
	CheckedAt   *time.Time `json:"checkedAt,omitempty"`
	Failures    int        `json:"failures,omitempty"`
	LastFailure Failure    `json:"lastFailure,omitempty"`
}

// loadRecord reads the record; one that doesn't decode reads as empty (the
// bundled manifest is the floor, so nothing is lost but the schedule).
func loadRecord(ctx context.Context, meta Meta) (record, error) {
	value, ok, err := meta.ClientMetaValue(ctx, MetaKey)
	if err != nil || !ok {
		return record{Version: 1}, err
	}
	var decoded record
	if json.Unmarshal([]byte(value), &decoded) != nil || decoded.Version != 1 || decoded.Failures < 0 {
		return record{Version: 1}, nil
	}
	return decoded, nil
}

func saveRecord(ctx context.Context, meta Meta, value record) error {
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return meta.SetClientMetaValue(ctx, MetaKey, string(encoded))
}

// Status is what the app reads: the held response and the last check.
type Status struct {
	account.ManifestStatus
	// Response is the held central.bootstrap-key-manifest-response.v1
	// document, which the app's store verifies Central link documents with.
	Response    []byte
	CheckedAt   *time.Time
	LastFailure Failure
}

// held selects the held response from the record (a kept one the roots don't
// authenticate, or no newer than the bundled one, is ignored).
func (trust Trust) held(value record) (account.HeldManifests, bool) {
	return account.SelectHeldManifests(trust.Roots, trust.Bundled, []byte(value.Response))
}

// ReadStatus reports the held response at now. It doesn't write: a reader core
// answers it too.
func ReadStatus(ctx context.Context, meta Meta, trust Trust, now time.Time) (Status, error) {
	value, err := loadRecord(ctx, meta)
	if err != nil {
		return Status{}, err
	}
	held, _ := trust.held(value)
	return Status{ManifestStatus: account.HeldManifestStatus(held, now), Response: held.Document, CheckedAt: value.CheckedAt, LastFailure: value.LastFailure}, nil
}

// Fetch gets a response body from Central.
type Fetch func(ctx context.Context) ([]byte, error)

// Path is where Central serves the manifest response.
const Path = "/.well-known/plainpost/account-bootstrap-keys"

// MaxResponseBytes bounds a body, as account.ParseManifestResponse does.
const MaxResponseBytes = 64 * 1024

// FetchTimeout bounds one fetch.
const FetchTimeout = 30 * time.Second

// errHTTP marks an answer that isn't a usable body.
var errHTTP = errors.New("bootstrap keys: central's answer is not a manifest response")

// ValidOrigin reports whether origin is a canonical https origin: no path,
// query, fragment or user, a lowercase host, no :443 (the form the app's
// CentralServerConfiguration produces).
func ValidOrigin(origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return false
	}
	return parsed.Host == strings.ToLower(parsed.Host) && parsed.Port() != "443" && parsed.String() == origin
}

// HTTPFetch fetches origin's manifest response with client.
func HTTPFetch(client *http.Client, origin string) Fetch {
	return func(ctx context.Context) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, FetchTimeout)
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+Path, nil)
		if err != nil {
			return nil, err
		}
		request.Header.Set("Accept", "application/json")
		response, err := client.Do(request)
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("%w: status %d", errHTTP, response.StatusCode)
		}
		body, err := io.ReadAll(io.LimitReader(response.Body, MaxResponseBytes+1))
		if err != nil {
			return nil, err
		}
		if len(body) > MaxResponseBytes {
			return nil, fmt.Errorf("%w: over %d bytes", errHTTP, MaxResponseBytes)
		}
		return body, nil
	}
}

// CheckResult is one check's outcome.
type CheckResult struct {
	Outcome account.RefreshOutcome // empty when the fetch failed
	Failure Failure
	Status  Status
}

// Check fetches once and applies the body (Apply). A failure keeps the held
// response.
func Check(ctx context.Context, meta Meta, trust Trust, fetch Fetch, now func() time.Time) (CheckResult, error) {
	body, err := fetch(ctx)
	if err != nil && ctx.Err() != nil {
		return CheckResult{}, ctx.Err() // closing: not the network's fault
	}
	return Apply(ctx, meta, trust, body, err, now())
}

// Apply records one fetch at at: a body is applied to the held response
// (account.DecideManifestRefresh), a fetch error counts as a failure, and the
// record is persisted. A kept response the roots no longer authenticate, or
// that a release caught up with, is dropped.
func Apply(ctx context.Context, meta Meta, trust Trust, body []byte, fetchErr error, at time.Time) (CheckResult, error) {
	value, err := loadRecord(ctx, meta)
	if err != nil {
		return CheckResult{}, err
	}
	held, keep := trust.held(value)
	if !keep {
		value.Response = ""
	}
	value.AttemptedAt = &at
	var result CheckResult
	if fetchErr != nil {
		result.Failure = FailureNetwork
		if errors.Is(fetchErr, errHTTP) {
			result.Failure = FailureHTTP
		}
	} else {
		var reason account.RefreshReason
		held, result.Outcome, reason = account.DecideManifestRefresh(trust.Roots, held, body, at)
		switch {
		case result.Outcome == account.RefreshRejected:
			result.Failure = Failure(reason)
		case result.Outcome == account.RefreshAdopted:
			value.Response = string(body)
		}
	}
	if result.Failure != "" {
		value.Failures++
		value.LastFailure = result.Failure
	} else {
		value.Failures, value.LastFailure = 0, ""
		value.CheckedAt = &at
	}
	if err := saveRecord(ctx, meta, value); err != nil {
		return CheckResult{}, err
	}
	result.Status = Status{ManifestStatus: account.HeldManifestStatus(held, at), Response: held.Document, CheckedAt: value.CheckedAt, LastFailure: value.LastFailure}
	return result, nil
}
