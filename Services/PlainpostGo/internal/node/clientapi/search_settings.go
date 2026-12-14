package clientapi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// SearchSettingsCapability is the /v1/capabilities feature a Node lists when
// it answers GET and PUT /v1/search/settings.
const SearchSettingsCapability = "search_settings.v1"

const (
	searchSettingsPath       = "/v1/search/settings"
	searchSettingsKind       = "node-sync.search-settings.v1"
	searchSettingsUpdateKind = "node-sync.search-settings-update.v1"

	// The settings and the update share the bound (TestGeneratedBoundsAgree).
	maxSearchSettingsAccounts = nodesyncv1.PlatformSearchSettingsAccountsMaxItems
)

// A mail account's own body index choice.
const (
	// SearchOverrideInherit follows the account default (bodyIndex).
	SearchOverrideInherit = "inherit"
	// SearchOverrideOn keeps a body index for the mail account.
	SearchOverrideOn = "on"
	// SearchOverrideOff indexes the mail account's sender, recipients and
	// subject only.
	SearchOverrideOff = "off"
)

// SearchSettingsResult is node-sync.search-settings.v1: whether the server
// keeps a body search index. BodyIndex is the Plainpost account's default:
// its stored choice, else the Node's configured default
// (PLAINPOST_NODE_SEARCH_BODY_INDEX_DEFAULT). Accounts holds every mail
// account (logical mailbox), sorted by ID bytes.
type SearchSettingsResult struct {
	BodyIndex bool
	Accounts  []SearchAccountState
}

// SearchAccountState is one mail account's setting. BodyIndex is the setting
// in force for it (its override, else the default); Rebuilding is whether
// its messages are still being reindexed to match.
type SearchAccountState struct {
	LogicalMailboxID identity.LogicalMailboxID
	Override         string
	BodyIndex        bool
	Rebuilding       bool
}

// SearchSettingsUpdateRequest is node-sync.search-settings-update.v1. It
// always carries the default, which the Node stores as the account's own
// choice: from the first update on, a change of the Node's configured
// default no longer applies to the account. Accounts lists the overrides to
// change, sorted by ID bytes; unlisted mail accounts keep theirs, and
// "inherit" clears one.
type SearchSettingsUpdateRequest struct {
	BodyIndex bool
	Accounts  []SearchAccountOverride
}

// SearchAccountOverride sets one mail account's override.
type SearchAccountOverride struct {
	LogicalMailboxID identity.LogicalMailboxID
	Override         string
}

// SearchSettingsService is an optional HTTPService capability.
type SearchSettingsService interface {
	SearchSettings(context.Context, sessionauth.Principal) (SearchSettingsResult, error)
	PutSearchSettings(context.Context, sessionauth.Principal, SearchSettingsUpdateRequest) (SearchSettingsResult, error)
}

// searchSettingsStore reads and writes the settings; *postgres.Repository
// implements it.
type searchSettingsStore interface {
	SearchSettings(context.Context, identity.AccountID, bool) (postgres.SearchSettings, error)
	PutSearchSettings(context.Context, identity.AccountID, bool, postgres.SearchSettingsUpdate) (postgres.SearchSettings, error)
}

type searchAccountStateWire struct {
	BodyIndex        bool   `json:"bodyIndex"`
	LogicalMailboxID string `json:"logicalMailboxID"`
	Override         string `json:"override"`
	Rebuilding       bool   `json:"rebuilding"`
}

type searchSettingsWire struct {
	Accounts  []searchAccountStateWire `json:"accounts"`
	BodyIndex bool                     `json:"bodyIndex"`
	Kind      string                   `json:"kind"`
}

type searchAccountOverrideWire struct {
	LogicalMailboxID string `json:"logicalMailboxID"`
	Override         string `json:"override"`
}

type searchSettingsUpdateWire struct {
	Accounts  []searchAccountOverrideWire `json:"accounts"`
	BodyIndex bool                        `json:"bodyIndex"`
	Kind      string                      `json:"kind"`
}

func validSearchOverride(value string) bool {
	return value == SearchOverrideInherit || value == SearchOverrideOn || value == SearchOverrideOff
}

// validSearchAccounts checks the shared list rules: at most 200 mail
// accounts, each nonzero, named once, in ID byte order, with a known
// override.
func validSearchAccounts(count int, at func(int) (identity.LogicalMailboxID, string)) error {
	if count > maxSearchSettingsAccounts {
		return invalid("search settings accounts")
	}
	var previous identity.LogicalMailboxID
	for index := 0; index < count; index++ {
		logical, override := at(index)
		if logical == (identity.LogicalMailboxID{}) || !validSearchOverride(override) {
			return invalid("search settings account")
		}
		if index > 0 && bytes.Compare(previous.Bytes(), logical.Bytes()) >= 0 {
			return invalid("search settings account order")
		}
		previous = logical
	}
	return nil
}

func (value SearchSettingsResult) validate() error {
	return validSearchAccounts(len(value.Accounts), func(index int) (identity.LogicalMailboxID, string) {
		return value.Accounts[index].LogicalMailboxID, value.Accounts[index].Override
	})
}

func (value SearchSettingsUpdateRequest) validate() error {
	return validSearchAccounts(len(value.Accounts), func(index int) (identity.LogicalMailboxID, string) {
		return value.Accounts[index].LogicalMailboxID, value.Accounts[index].Override
	})
}

func EncodeSearchSettingsV1(value SearchSettingsResult) ([]byte, error) {
	if err := value.validate(); err != nil {
		return nil, err
	}
	wire := searchSettingsWire{Accounts: make([]searchAccountStateWire, len(value.Accounts)), BodyIndex: value.BodyIndex, Kind: searchSettingsKind}
	for index, account := range value.Accounts {
		logical, err := encodeLogicalMailboxIDV1(account.LogicalMailboxID)
		if err != nil {
			return nil, err
		}
		wire.Accounts[index] = searchAccountStateWire{BodyIndex: account.BodyIndex, LogicalMailboxID: logical, Override: account.Override, Rebuilding: account.Rebuilding}
	}
	return encodePlatformFamily(searchSettingsKind, wire)
}

// DecodeSearchSettingsV1 is the strict reader (tests and fixtures; the app
// reads the family forward-compatibly).
func DecodeSearchSettingsV1(raw []byte) (SearchSettingsResult, error) {
	var wire searchSettingsWire
	if err := decodePlatformFamily(raw, searchSettingsKind, &wire); err != nil || wire.Kind != searchSettingsKind {
		return SearchSettingsResult{}, invalid("search settings")
	}
	value := SearchSettingsResult{BodyIndex: wire.BodyIndex, Accounts: make([]SearchAccountState, len(wire.Accounts))}
	for index, account := range wire.Accounts {
		logical, err := DecodeLogicalMailboxIDV1(account.LogicalMailboxID)
		if err != nil {
			return SearchSettingsResult{}, err
		}
		value.Accounts[index] = SearchAccountState{LogicalMailboxID: logical, Override: account.Override, BodyIndex: account.BodyIndex, Rebuilding: account.Rebuilding}
	}
	return value, value.validate()
}

func EncodeSearchSettingsUpdateV1(value SearchSettingsUpdateRequest) ([]byte, error) {
	if err := value.validate(); err != nil {
		return nil, err
	}
	wire := searchSettingsUpdateWire{Accounts: make([]searchAccountOverrideWire, len(value.Accounts)), BodyIndex: value.BodyIndex, Kind: searchSettingsUpdateKind}
	for index, account := range value.Accounts {
		logical, err := encodeLogicalMailboxIDV1(account.LogicalMailboxID)
		if err != nil {
			return nil, err
		}
		wire.Accounts[index] = searchAccountOverrideWire{LogicalMailboxID: logical, Override: account.Override}
	}
	return encodePlatformFamily(searchSettingsUpdateKind, wire)
}

func DecodeSearchSettingsUpdateV1(raw []byte) (SearchSettingsUpdateRequest, error) {
	var wire searchSettingsUpdateWire
	if err := decodePlatformFamily(raw, searchSettingsUpdateKind, &wire); err != nil || wire.Kind != searchSettingsUpdateKind {
		return SearchSettingsUpdateRequest{}, invalid("search settings update")
	}
	value := SearchSettingsUpdateRequest{BodyIndex: wire.BodyIndex, Accounts: make([]SearchAccountOverride, len(wire.Accounts))}
	for index, account := range wire.Accounts {
		logical, err := DecodeLogicalMailboxIDV1(account.LogicalMailboxID)
		if err != nil {
			return SearchSettingsUpdateRequest{}, err
		}
		value.Accounts[index] = SearchAccountOverride{LogicalMailboxID: logical, Override: account.Override}
	}
	return value, value.validate()
}

// SearchSettings reads the principal's own account's settings.
func (service *Service) SearchSettings(ctx context.Context, principal sessionauth.Principal) (SearchSettingsResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return SearchSettingsResult{}, err
	}
	if service == nil || service.searchSettings == nil {
		return SearchSettingsResult{}, serviceProblem(ProblemUnavailable)
	}
	settings, err := service.searchSettings.SearchSettings(ctx, principal.AccountID, service.searchBodyIndexDefault)
	if err != nil {
		return SearchSettingsResult{}, mapSearchSettingsError(err)
	}
	return searchSettingsResult(settings)
}

// PutSearchSettings stores the default and the listed overrides, and answers
// the settings after them. A mail account whose setting changed is reindexed
// in the background (Rebuilding).
func (service *Service) PutSearchSettings(ctx context.Context, principal sessionauth.Principal, request SearchSettingsUpdateRequest) (SearchSettingsResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return SearchSettingsResult{}, err
	}
	if service == nil || service.searchSettings == nil {
		return SearchSettingsResult{}, serviceProblem(ProblemUnavailable)
	}
	if request.validate() != nil {
		return SearchSettingsResult{}, serviceProblem(ProblemInvalidRequest)
	}
	update := postgres.SearchSettingsUpdate{Default: request.BodyIndex, Overrides: make(map[identity.LogicalMailboxID]postgres.SearchOverride, len(request.Accounts))}
	for _, account := range request.Accounts {
		update.Overrides[account.LogicalMailboxID] = postgres.SearchOverride(account.Override)
	}
	settings, err := service.searchSettings.PutSearchSettings(ctx, principal.AccountID, service.searchBodyIndexDefault, update)
	if err != nil {
		return SearchSettingsResult{}, mapSearchSettingsError(err)
	}
	return searchSettingsResult(settings)
}

// searchSettingsResult maps the repository's settings onto the family; an
// answer the family can't carry (over 200 mail accounts) is a conflict,
// never a truncated list.
func searchSettingsResult(settings postgres.SearchSettings) (SearchSettingsResult, error) {
	result := SearchSettingsResult{BodyIndex: settings.Default, Accounts: make([]SearchAccountState, len(settings.Accounts))}
	for index, account := range settings.Accounts {
		result.Accounts[index] = SearchAccountState{LogicalMailboxID: account.Logical, Override: string(account.Override), BodyIndex: account.Effective, Rebuilding: account.Rebuilding}
	}
	if result.validate() != nil {
		return SearchSettingsResult{}, serviceProblem(ProblemConflict)
	}
	return result, nil
}

func mapSearchSettingsError(err error) error {
	switch {
	case errors.Is(err, postgres.ErrUnknownLogicalMailbox), errors.Is(err, postgres.ErrInvalidSearchOverride):
		return serviceProblem(ProblemInvalidRequest)
	case errors.Is(err, mail.ErrNotFound):
		return serviceProblem(ProblemConflict)
	default:
		return serviceProblem(ProblemUnavailable)
	}
}

var _ SearchSettingsService = (*Service)(nil)

// serveSearchSettingsHTTP is GET and PUT /v1/search/settings, with ordinary
// session admission. Only a failure is logged, in fixed vocabulary.
func serveSearchSettingsHTTP(writer http.ResponseWriter, request *http.Request, dependencies HTTPDependencies, principal sessionauth.Principal) {
	switch request.Method {
	case http.MethodGet:
		if !requireEmptyHTTPBody(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
			return
		}
		service, ok := dependencies.Service.(SearchSettingsService)
		if !ok {
			writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
			return
		}
		result, err := service.SearchSettings(request.Context(), principal)
		logSearchSettingsFailure("read", err)
		writeHTTPJSONResult(writer, result, err, EncodeSearchSettingsV1)
	case http.MethodPut:
		if !requireJSONContentType(writer, request) || !requireHTTPAdmission(writer, request, dependencies.ClientAPIReady) {
			return
		}
		service, ok := dependencies.Service.(SearchSettingsService)
		if !ok {
			writeHTTPProblem(writer, http.StatusServiceUnavailable, ProblemUnavailable)
			return
		}
		raw, ok := readHTTPJSON(writer, request)
		if !ok {
			return
		}
		value, err := DecodeSearchSettingsUpdateV1(raw)
		if err != nil {
			writeHTTPProblem(writer, http.StatusBadRequest, ProblemInvalidRequest)
			return
		}
		result, err := service.PutSearchSettings(request.Context(), principal, value)
		logSearchSettingsFailure("update", err)
		writeHTTPJSONResult(writer, result, err, EncodeSearchSettingsV1)
	default:
		writer.Header().Set("Allow", http.MethodGet+", "+http.MethodPut)
		writeHTTPProblem(writer, http.StatusMethodNotAllowed, ProblemInvalidRequest)
	}
}

func logSearchSettingsFailure(operation string, err error) {
	if err != nil {
		slog.Warn("sync node search settings route", "route", "search_settings", "operation", operation, "outcome", "failed", "category", string(ProblemCategory(err)))
	}
}
