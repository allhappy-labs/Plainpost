package calendar

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/caldav"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/core/calendar/setup"
	"github.com/allhappy-labs/plainpost/services/core/calendar/window"
	"github.com/allhappy-labs/plainpost/services/core/calendar/wire"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

// Connection setup on the device (the Node's ConfigureCalendar journal state machine, P7-x2's "still in clientapi",
// for a Direct account): pending → in_flight → confirmed | failed, journaled in the store's setup rows. Two
// differences from the Node, both because the device's setups are idempotent reads:
//   - No setup journal secret. A CalDAV setup signs in and discovers (PROPFIND); a Google setup lists calendars with
//     the account's calendar grant. A new grant's code (GoogleGrant) is redeemed and its grant kept by the account
//     engine before the journal's in_flight step lists anything, so a setup a crash left in_flight is prepared again
//     by its exact retry on the grant already kept (the code isn't redeemed twice) instead of settling uncertain.
//   - The request digest is a plain SHA-256 of the command with the password and the code left out: nothing derived
//     from either is stored, and a retry of the same operation with another one is the same request (operation IDs
//     are one per attempt).

// ConfigureRequest is a Direct connection command (core-api-v1 CalendarConfigure's caldav, googleExistingGrant or
// googleGrant).
type ConfigureRequest struct {
	AccountID          string
	OperationID        string
	ConnectionID       string
	ExpectedGeneration uint64
	// CalDAV is a CalDAV connection's configuration; nil with GoogleExistingGrant.
	CalDAV *setup.CalDAVConfiguration
	// GoogleExistingGrant connects the account's Google calendar on the calendar grant it already holds (SPEC-H 8.1).
	GoogleExistingGrant bool
	// GoogleGrant connects it on a new calendar-only Google sign-in: the account engine redeems the code and keeps
	// the grant (accounts.Engine.InstallGoogleCalendarGrant), then the setup runs as GoogleExistingGrant's.
	GoogleGrant *accounts.GoogleAuthorizationCode
}

// google reports whether the request is a Google one.
func (q ConfigureRequest) google() bool { return q.GoogleExistingGrant || q.GoogleGrant != nil }

// ErrInvalidRequest is a command the engine refuses before any work.
var ErrInvalidRequest = errors.New("device calendar: invalid request")

func validIdentifier(s string, max int) bool { return s != "" && len(s) <= max }

func (q ConfigureRequest) validate(account accounts.Account) error {
	if !validIdentifier(q.OperationID, 128) || q.ExpectedGeneration >= nodecalendarv1.CounterMaximum {
		return ErrInvalidRequest
	}
	if q.ConnectionID == "" {
		if q.ExpectedGeneration != 0 {
			return ErrInvalidRequest
		}
	} else if parsed, err := uuid.Parse(q.ConnectionID); err != nil || parsed.String() != q.ConnectionID || q.ExpectedGeneration == 0 {
		return ErrInvalidRequest
	}
	kinds := 0
	for _, set := range []bool{q.GoogleExistingGrant, q.GoogleGrant != nil, q.CalDAV != nil} {
		if set {
			kinds++
		}
	}
	switch {
	case kinds != 1:
		return ErrInvalidRequest
	case q.google():
		if !account.GoogleCalendar() {
			return ErrInvalidRequest
		}
		if g := q.GoogleGrant; g != nil && (g.Code == "" || g.Verifier == "" || g.RedirectURI == "") {
			return ErrInvalidRequest
		}
	default:
		endpoint, err := url.Parse(q.CalDAV.Endpoint)
		if err != nil || caldav.ValidateEndpoint(endpoint) != nil || q.CalDAV.Username == "" || q.CalDAV.Password == "" {
			return ErrInvalidRequest
		}
		// Origins beyond the endpoint's the person approved after a setup answered
		// origin_approval_required: https origins, spelled as approvalOrigin was.
		if caldav.ValidApprovedOrigins(q.CalDAV.ApprovedRedirectOrigins) != nil {
			return ErrInvalidRequest
		}
	}
	return nil
}

func (q ConfigureRequest) kind() calendar.ProviderKind {
	if q.google() {
		return "google"
	}
	return "caldav"
}

// digest is the setup's request digest (the password and the code left out).
func (q ConfigureRequest) digest() [32]byte {
	redacted := q
	if q.GoogleGrant != nil {
		redacted.GoogleGrant = &accounts.GoogleAuthorizationCode{}
	}
	if q.CalDAV != nil {
		c := *q.CalDAV
		c.Password = ""
		redacted.CalDAV = &c
	}
	raw, _ := json.Marshal(struct {
		Kind    string
		Request ConfigureRequest
	}{"device-calendar-setup-v1", redacted})
	return sha256.Sum256(raw)
}

// Configure connects (or reconnects) a Direct account's calendar.
func (e *Engine) Configure(ctx context.Context, q ConfigureRequest) (wire.CalendarConnectionResult, error) {
	account, ok := e.cfg.Accounts.Account(q.AccountID)
	if !ok {
		return wire.CalendarConnectionResult{}, ErrUnknownAccount
	}
	if err := q.validate(account); err != nil {
		return wire.CalendarConnectionResult{}, err
	}
	e.setupMu.Lock()
	defer e.setupMu.Unlock()
	inst, err := e.instance()
	if err != nil {
		return wire.CalendarConnectionResult{}, err
	}
	a := e.accountID(q.AccountID)
	if err := e.directAuthority(ctx, q.AccountID); err != nil {
		return wire.CalendarConnectionResult{}, err
	}
	digest := q.digest()
	record, err := inst.store.CalendarSetup(ctx, a, q.OperationID)
	var conn calendar.Connection
	switch {
	case err == nil:
		if record.Digest != digest || record.TrustEpoch != DeviceTrustEpoch {
			return wire.CalendarConnectionResult{}, calendar.ErrConflict
		}
		if record.State == "confirmed" || record.State == "uncertain" || record.State == "failed" {
			var original wire.CalendarConnectionResult
			if record.Result == "" || wire.DecodeCalendarJSON([]byte(record.Result), &original) != nil || original.OperationID != q.OperationID {
				return wire.CalendarConnectionResult{}, ErrUnavailable
			}
			return original, nil
		}
		if conn, err = e.setupConnection(ctx, inst, a, string(record.Connection), setup.RowGeneration(record)); err != nil {
			return wire.CalendarConnectionResult{}, err
		}
		conn.Generation = record.Generation
	case errors.Is(err, calendar.ErrNotFound):
		id, expected := q.ConnectionID, q.ExpectedGeneration
		if id == "" {
			rows, err := inst.store.Connections(ctx, a)
			if err != nil {
				return wire.CalendarConnectionResult{}, err
			}
			visible := 0
			for _, row := range rows {
				if row.Enabled {
					visible++
				}
			}
			listed, err := listedConnections(ctx, inst, a)
			if err != nil {
				return wire.CalendarConnectionResult{}, err
			}
			if existing, ok := googleConnection(rows, listed); ok && q.google() {
				// One Google calendar per account: every Direct Google connection runs on the account's one calendar
				// grant, so a second would list the same calendars twice. A new Google setup sets the account's own up
				// again in place.
				id, expected = string(existing.ID), existing.Generation
			} else {
				if visible >= calendar.MaxCatalogConnections {
					return wire.CalendarConnectionResult{}, calendar.ErrConflict
				}
				id = uuid.NewString()
			}
		}
		if expected > 0 {
			existing, err := e.setupConnection(ctx, inst, a, id, expected)
			if err != nil {
				return wire.CalendarConnectionResult{}, err
			}
			if existing.Kind != q.kind() {
				return wire.CalendarConnectionResult{}, calendar.ErrConflict
			}
		}
		_, box := device.AccountIdentity(q.AccountID)
		conn = calendar.Connection{ID: calendar.ConnectionID(id), Account: a, Generation: expected + 1, Kind: q.kind(), Delivery: "email", Enabled: true}
		if q.google() {
			conn.Delivery = "google"
		} else {
			conn.Endpoint, conn.Username = q.CalDAV.Endpoint, q.CalDAV.Username
			// iMIP goes out as the account itself (decision 8): its own mailbox and address.
			conn.SendingMailbox, conn.AttendeeAddress = box, account.Email
		}
		record = calendar.SetupRecord{Account: a, OperationID: q.OperationID, Connection: conn.ID, ExpectedGeneration: expected,
			Generation: conn.Generation, TrustEpoch: DeviceTrustEpoch, Digest: digest, State: "pending"}
		if record, err = inst.store.BeginCalendarSetup(ctx, record, conn); err != nil {
			return wire.CalendarConnectionResult{}, err
		}
	default:
		return wire.CalendarConnectionResult{}, err
	}
	result := func(state calendar.StepState) wire.CalendarConnectionResult {
		out := wire.CalendarConnectionResult{Connection: window.Connection(conn), OperationID: q.OperationID, State: state}
		if state != "confirmed" {
			out.Connection.Generation = setup.RowGeneration(record)
			out.Connection.Enabled = record.ExpectedGeneration > 0
		}
		return out
	}
	fresh := record.State == "pending"
	if fresh {
		if err := inst.store.AdvanceCalendarSetup(ctx, record, "pending", "in_flight"); err != nil {
			return wire.CalendarConnectionResult{}, err
		}
		record.State = "in_flight"
	}
	var prepared setup.Prepared
	err = nil
	if fresh && q.GoogleGrant != nil {
		// The new grant, once: only the call that moved the setup in_flight redeems the code. An exact retry of an
		// in_flight setup (a crash, a cancel) lists the calendars on whatever grant was kept, never redeeming the
		// single-use code twice; with none kept it answers access_not_granted, and the app asks Google again.
		err = e.installGoogleGrant(ctx, q)
	}
	if err == nil {
		request := setup.Request{Kind: q.kind(), CalDAV: q.CalDAV}
		if q.google() {
			request.Mode = setup.ModeExistingGrant
		} else {
			address := account.Email
			request.AttendeeAddress = &address
		}
		providers := setup.Providers{Google: e.cfg.Network.Google, CalDAV: e.cfg.Network.CalDAVClient}
		if q.google() {
			providers.GoogleTokens = NewGoogleTokenSource(e.cfg.Accounts, q.AccountID)
		}
		prepared, err = setup.Prepare(ctx, providers, request)
	}
	if err != nil {
		if ctx.Err() != nil {
			// Nothing settles a cancelled setup: its exact retry prepares again.
			return wire.CalendarConnectionResult{}, ctx.Err()
		}
		code := setup.FailureCode(err)
		if errors.Is(err, setup.ErrAccountMismatch) {
			// Another Google account signed in: nothing kept, and the account's access is as it was.
			code = setup.AccountMismatchCode
		} else if access, ok := GoogleAccessProblem(err); ok {
			e.noteAccess(q.AccountID, access)
			// Either way only Google's consent fixes it (SPEC-H 8.1: a refused calendar grant is the calendar's
			// alone): the app asks Google on access_not_granted.
			code = "access_not_granted"
		}
		e.log("calendar setup failed: kind=" + string(q.kind()) + " code=" + code + " cause=" + setup.FailureCause(err))
		if code == setup.OriginApprovalRequiredCode {
			// The origin to approve rides on the result (and its exact retries).
			origin, plain := setup.ApprovalOrigin(err), result
			result = func(state calendar.StepState) wire.CalendarConnectionResult {
				out := plain(state)
				out.ApprovalOrigin = origin
				return out
			}
		}
		return e.settleSetup(ctx, inst, record, result, "failed", code)
	}
	if len(prepared.Collections) > calendar.MaxConnectionCalendars {
		return e.settleSetup(ctx, inst, record, result, "failed", setup.LimitCode)
	}
	if err := e.directAuthority(ctx, q.AccountID); err != nil {
		return wire.CalendarConnectionResult{}, err
	}
	if _, err := e.setupConnection(ctx, inst, a, string(conn.ID), setup.RowGeneration(record)); err != nil {
		return wire.CalendarConnectionResult{}, err
	}
	if !q.google() {
		stored, err := setup.EncodeStoredCredential(conn.Generation, q.OperationID, prepared.Credential)
		if err != nil {
			return wire.CalendarConnectionResult{}, err
		}
		var keep []uint64
		if record.ExpectedGeneration > 0 {
			keep = append(keep, record.ExpectedGeneration)
		}
		if err := e.putCredential(ctx, q.AccountID, conn.ID, conn.Generation, stored, keep...); err != nil {
			return wire.CalendarConnectionResult{}, ErrUnavailable
		}
	}
	conn.AttendeeAddress = prepared.AttendeeAddress
	conn.Delivery = prepared.Delivery
	collections := connectionCollections(conn.ID, prepared.Collections)
	out := result("confirmed")
	for _, col := range collections {
		out.Connection.Calendars = append(out.Connection.Calendars, window.Collection(col))
	}
	terminal, err := wire.EncodeCalendarJSON(out)
	if err != nil || len(terminal) > 1<<20 {
		return wire.CalendarConnectionResult{}, ErrUnavailable
	}
	record.Result = string(terminal)
	if err := inst.store.CompleteCalendarSetup(ctx, record, conn, collections); err != nil {
		return wire.CalendarConnectionResult{}, err
	}
	if !q.google() {
		e.pruneCredentials(context.WithoutCancel(ctx), q.AccountID, conn.ID, conn.Generation)
	}
	e.lookups.clear()
	e.noteAccess(q.AccountID, "")
	e.markFirstSync(q.AccountID, conn.ID)
	e.changed(q.AccountID, ScopeConnections)
	e.changed(q.AccountID, ScopeAccess)
	return out, nil
}

// installGoogleGrant redeems a googleGrant setup's code and keeps the calendar grant (the account engine), answering
// what Prepare would for the same outcome: a grant without both calendar scopes is google.ErrMissingConsent
// (access_not_granted, nothing kept); Google refusing the code or the client is the Node's exchange codes; a
// transport failure is an uncertain exchange (unreachable).
func (e *Engine) installGoogleGrant(ctx context.Context, q ConfigureRequest) error {
	account, ok := e.cfg.Accounts.Account(q.AccountID)
	if !ok {
		return ErrUnknownAccount
	}
	// The grant must be the mail account's own Google account: its primary calendar is that address. Checked before
	// the grant is kept, so a wrong sign-in leaves an earlier grant as it was.
	verify := func(ctx context.Context, accessToken string) error {
		client := google.NewClientWithTokenSource(staticGoogleToken(accessToken), e.cfg.Network.Google)
		if _, err := client.Collections(ctx); err != nil {
			return err
		}
		if !SameGoogleAccount(client.PrimaryAddress(), account.Email) {
			return setup.ErrAccountMismatch
		}
		return nil
	}
	got, err := e.cfg.Accounts.InstallGoogleCalendarGrant(ctx, q.AccountID, *q.GoogleGrant, verify)
	var refused *accounts.ProviderError
	switch {
	case err == nil && !got.Calendar:
		return google.ErrMissingConsent
	case err == nil:
		return nil
	case errors.As(err, &refused) && refused.Failure != nil && refused.Failure.HTTPStatus >= 400 && refused.Failure.HTTPStatus < 500 && refused.Failure.HTTPStatus != 408 && refused.Failure.HTTPStatus != 429:
		if m := refused.Failure.Message; m == "invalid_client" || m == "unauthorized_client" || m == "deleted_client" {
			return &google.APIError{Status: refused.Failure.HTTPStatus, Code: google.CodeClientRejected}
		}
		return &google.APIError{Status: refused.Failure.HTTPStatus, Code: google.CodeAuthorizationRejected}
	case errors.As(err, &refused):
		return &google.ExchangeUncertainError{Err: err}
	}
	return err
}

// staticGoogleToken is a just-redeemed access token, for the grant's check before it is kept.
type staticGoogleToken string

func (s staticGoogleToken) AccessToken(_ context.Context, rejected string) (string, error) {
	if rejected != "" {
		return "", errGoogleTokenStillRejected
	}
	return string(s), nil
}

// SameGoogleAccount reports whether a Google Calendar grant's primary calendar address is the mail account's
// address: compared case-insensitively, and for a Gmail address (gmail.com, googlemail.com) as Google reads it, dots
// and a +tag in the name ignored. An empty primary address is never the same.
func SameGoogleAccount(primary, mail string) bool {
	canonical := func(address string) string {
		address = strings.ToLower(strings.TrimSpace(address))
		at := strings.LastIndex(address, "@")
		if at <= 0 {
			return address
		}
		name, domain := address[:at], address[at+1:]
		if domain == "googlemail.com" {
			domain = "gmail.com"
		}
		if domain == "gmail.com" {
			if plus := strings.Index(name, "+"); plus >= 0 {
				name = name[:plus]
			}
			name = strings.ReplaceAll(name, ".", "")
		}
		return name + "@" + domain
	}
	return primary != "" && canonical(primary) == canonical(mail)
}

// googleConnection is the account's enabled Google connection among rows. When an older build left more than one,
// every caller picks the same: one with calendars stored (listed) first, then the highest generation, then the lowest
// ID.
func googleConnection(rows []calendar.Connection, listed map[calendar.ConnectionID]bool) (calendar.Connection, bool) {
	var found calendar.Connection
	ok := false
	for _, row := range rows {
		if !row.Enabled || row.Kind != "google" {
			continue
		}
		better := !ok
		if ok {
			switch {
			case listed[row.ID] != listed[found.ID]:
				better = listed[row.ID]
			case row.Generation != found.Generation:
				better = row.Generation > found.Generation
			default:
				better = row.ID < found.ID
			}
		}
		if better {
			found, ok = row, true
		}
	}
	return found, ok
}

// listedConnections are the account's connections with at least one calendar stored.
func listedConnections(ctx context.Context, inst *instance, a identity.AccountID) (map[calendar.ConnectionID]bool, error) {
	cols, err := inst.store.Collections(ctx, a, nil)
	if err != nil {
		return nil, err
	}
	listed := map[calendar.ConnectionID]bool{}
	for _, c := range cols {
		listed[c.Connection] = true
	}
	return listed, nil
}

// connectionCollections are a provider's calendars as connection id stores them: each under an ID derived from the
// connection and the provider's own ID, so listing them again gives the same IDs.
func connectionCollections(id calendar.ConnectionID, found []calendar.Collection) []calendar.Collection {
	collections := append([]calendar.Collection(nil), found...)
	for i := range collections {
		collections[i].Connection = id
		collections[i].ID = calendar.CalendarID(uuid.NewSHA1(uuid.MustParse(string(id)), []byte(collections[i].ProviderID)).String())
	}
	return collections
}

// settleSetup records a terminal setup with its redacted result, which answers exact retries.
func (e *Engine) settleSetup(ctx context.Context, inst *instance, record calendar.SetupRecord, result func(calendar.StepState) wire.CalendarConnectionResult, state calendar.StepState, code string) (wire.CalendarConnectionResult, error) {
	out := result(state)
	out.Code = code
	terminal, err := wire.EncodeCalendarJSON(out)
	if err != nil {
		return wire.CalendarConnectionResult{}, ErrUnavailable
	}
	record.Result = string(terminal)
	if err := inst.store.AdvanceCalendarSetup(context.WithoutCancel(ctx), record, "in_flight", state); err != nil {
		return wire.CalendarConnectionResult{}, err
	}
	e.changed(e.mustDevice(record), ScopeConnections)
	return out, nil
}

func (e *Engine) mustDevice(record calendar.SetupRecord) string {
	id, _ := e.deviceAccount(record.Account)
	return id
}

// setupConnection is the account's enabled connection id at generation (the Node's calendarConnection).
func (e *Engine) setupConnection(ctx context.Context, inst *instance, a identity.AccountID, id string, generation uint64) (calendar.Connection, error) {
	if generation == 0 || generation > nodecalendarv1.CounterMaximum {
		return calendar.Connection{}, ErrInvalidRequest
	}
	rows, err := inst.store.Connections(ctx, a)
	if err != nil {
		return calendar.Connection{}, err
	}
	for _, c := range rows {
		if string(c.ID) == id && c.Account == a && c.Enabled && c.Generation == generation {
			return c, nil
		}
	}
	return calendar.Connection{}, calendar.ErrConflict
}

// directAuthority is the account's own authority for a setup: registered and Direct.
func (e *Engine) directAuthority(ctx context.Context, accountID string) error {
	if _, ok := e.cfg.Accounts.Account(accountID); !ok {
		return ErrUnknownAccount
	}
	direct, err := e.cfg.Direct(ctx, accountID)
	if err != nil {
		return err
	}
	if !direct {
		return calendar.ErrTrustChanged
	}
	return nil
}

// ErrUnknownAccount is a request for an account the device hasn't registered.
var ErrUnknownAccount = errors.New("device calendar: unknown account")

// DisconnectRequest is CalendarDisconnect.
type DisconnectRequest struct {
	AccountID          string
	OperationID        string
	ConnectionID       string
	ExpectedGeneration uint64
}

// Disconnect retires a connection (the Node's DisconnectCalendar): its rows go, its password goes with it
// (SecretsRetired), and undispatched work settles as the store's disconnect does. The account's last Google
// connection takes the calendar grant with it (accounts.Engine.ForgetGoogleCalendarGrant), so connecting again asks
// Google; it is never revoked at Google, where revoking ends the client's every grant for the person, a Google mail
// sign-in's too (SPEC-H 8.1).
func (e *Engine) Disconnect(ctx context.Context, q DisconnectRequest) (wire.CalendarConnectionResult, error) {
	if !validIdentifier(q.OperationID, 128) || q.ExpectedGeneration == 0 || q.ExpectedGeneration >= nodecalendarv1.CounterMaximum {
		return wire.CalendarConnectionResult{}, ErrInvalidRequest
	}
	if parsed, err := uuid.Parse(q.ConnectionID); err != nil || parsed.String() != q.ConnectionID {
		return wire.CalendarConnectionResult{}, ErrInvalidRequest
	}
	e.setupMu.Lock()
	defer e.setupMu.Unlock()
	inst, err := e.instance()
	if err != nil {
		return wire.CalendarConnectionResult{}, err
	}
	a := e.accountID(q.AccountID)
	inst.coordinator.Stop(a, calendar.ConnectionID(q.ConnectionID))
	body, _ := json.Marshal(q)
	op := calendar.SetupRecord{Account: a, Connection: calendar.ConnectionID(q.ConnectionID), ExpectedGeneration: q.ExpectedGeneration,
		Generation: q.ExpectedGeneration + 1, TrustEpoch: DeviceTrustEpoch, OperationID: q.OperationID, Digest: sha256.Sum256(body)}
	c, err := inst.store.DisconnectCalendar(ctx, op)
	e.lookups.clear()
	if err != nil {
		return wire.CalendarConnectionResult{}, err
	}
	if c.Kind == "google" {
		e.forgetGoogleGrantIfUnused(ctx, inst, q.AccountID)
	}
	e.changed(q.AccountID, ScopeConnections)
	e.changed(q.AccountID, ScopeWindow)
	e.changed(q.AccountID, ScopeAccess)
	return wire.CalendarConnectionResult{Connection: window.Connection(c), OperationID: q.OperationID, State: "confirmed"}, nil
}

// forgetGoogleGrantIfUnused deletes the account's calendar grant once no enabled Google connection is left. A vault
// failure is logged: the grant stays until the next disconnect or the account's removal deletes it.
func (e *Engine) forgetGoogleGrantIfUnused(ctx context.Context, inst *instance, accountID string) {
	rows, err := inst.store.Connections(ctx, e.accountID(accountID))
	if err != nil {
		e.log("calendar disconnect: google grant kept (connections unreadable)")
		return
	}
	for _, row := range rows {
		if row.Enabled && row.Kind == "google" {
			return
		}
	}
	if err := e.cfg.Accounts.ForgetGoogleCalendarGrant(context.WithoutCancel(ctx), accountID); err != nil {
		e.log("calendar disconnect: google grant kept (vault)")
	}
}
