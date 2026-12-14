package clientapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/calendar/caldav"
	"github.com/allhappy-labs/plainpost/services/core/calendar/google"
	"github.com/allhappy-labs/plainpost/services/core/calendar/setup"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodecalendarv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
)

// CalendarPreparedSetup is a setup's exchanged credential and discovered
// catalog (setup.Prepared).
type CalendarPreparedSetup = setup.Prepared
type calendarSetupJournal struct {
	OperationID string
	Digest      [32]byte
	Request     *CalendarConnectionCommand
	Prepared    *CalendarPreparedSetup
}

// encodeCalendarStoredCredential is the stored form of a connection's
// credential. A tenant's erase reads Google refresh tokens out of it
// (tenanterase.CalendarRefreshToken); a guard test pins the two together.
func encodeCalendarStoredCredential(generation uint64, operationID string, credential []byte) ([]byte, error) {
	return setup.EncodeStoredCredential(generation, operationID, credential)
}

func (s *Service) ConfigureCalendar(ctx context.Context, p sessionauth.Principal, q CalendarConnectionCommand) (CalendarConnectionResult, error) {
	if err := s.calendarAuthority(ctx, p); err != nil {
		return CalendarConnectionResult{}, err
	}
	if err := validateCalendarConnectionCommand(q); err != nil {
		return CalendarConnectionResult{}, err
	}
	runtime := s.calendar
	if runtime.Setup == nil || runtime.Secrets == nil || runtime.Prepare == nil {
		return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
	}
	runtime.setupMu.Lock()
	defer runtime.setupMu.Unlock()
	// Recheck after serialization; a queued request cannot retain stale authority.
	if err := s.calendarAuthority(ctx, p); err != nil {
		return CalendarConnectionResult{}, err
	}
	body, _ := EncodeCalendarJSON(q)
	record, err := runtime.Setup.CalendarSetup(ctx, p.AccountID, q.OperationID)
	isTerminal := err == nil && record.Result != "" && (record.State == "confirmed" || record.State == "uncertain" || record.State == "failed")
	if !runtime.Assembled() && !isTerminal {
		// An incomplete runtime admits no new setup work; only an exact retry of a
		// terminal setup may read its retained redacted result below.
		if err == nil {
			if digest, digestErr := calendarSetupDigest(ctx, runtime.Secrets, p.AccountID, body, false); digestErr != nil || record.Digest != digest || record.TrustEpoch != p.TrustEpoch.Uint64() {
				return CalendarConnectionResult{}, serviceProblem(ProblemConflict)
			}
		}
		return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
	}
	// The digest key is created only when a new setup is admitted below.
	digest, digestErr := calendarSetupDigest(ctx, runtime.Secrets, p.AccountID, body, false)
	if digestErr != nil && err == nil {
		return CalendarConnectionResult{}, serviceProblem(ProblemConflict)
	}
	var conn calendar.Connection
	if err == nil {
		if record.Digest != digest || record.TrustEpoch != p.TrustEpoch.Uint64() {
			return CalendarConnectionResult{}, serviceProblem(ProblemConflict)
		}
		if isTerminal {
			var original CalendarConnectionResult
			resultGeneration := record.Generation
			if record.State != "confirmed" {
				resultGeneration = setup.RowGeneration(record)
			}
			if DecodeCalendarJSON([]byte(record.Result), &original) != nil || original.OperationID != q.OperationID || original.Connection.ID != string(record.Connection) || original.Connection.Generation != resultGeneration || original.State != record.State {
				return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
			}
			return original, nil
		}
		conn, err = s.calendarConnection(ctx, p, string(record.Connection), setup.RowGeneration(record))
		if err != nil {
			return CalendarConnectionResult{}, err
		}
		conn.Generation = record.Generation
	} else if errors.Is(err, calendar.ErrNotFound) {
		if q.Kind == "google" {
			// New Google consent needs the Node-configured Desktop-app client;
			// the exchange authenticates as that client, never a caller's.
			if !runtime.GoogleOAuth.Configured() {
				return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
			}
			if q.Configuration.Google.ClientID != runtime.GoogleOAuth.ClientID {
				return CalendarConnectionResult{}, serviceProblem(ProblemInvalidRequest)
			}
		}
		id := ""
		if q.ConnectionID != nil {
			id = *q.ConnectionID
		}
		if id == "" {
			// Creation stops at the catalog bound so the native connections read
			// always fits; terminal and superseded attempts do not count.
			rows, countErr := runtime.Store.Connections(ctx, p.AccountID)
			if countErr != nil {
				return CalendarConnectionResult{}, mapCalendarError(countErr)
			}
			visible := 0
			for _, row := range rows {
				if row.Enabled {
					visible++
				}
			}
			if visible >= calendar.MaxCatalogConnections {
				return CalendarConnectionResult{}, serviceProblem(ProblemConflict)
			}
			id = uuid.NewString()
		} else {
			existing, lookupErr := s.calendarConnection(ctx, p, id, q.ExpectedGeneration)
			if lookupErr != nil {
				return CalendarConnectionResult{}, lookupErr
			}
			if existing.Kind != q.Kind {
				return CalendarConnectionResult{}, serviceProblem(ProblemConflict)
			}
		}
		if digestErr != nil {
			if digest, digestErr = calendarSetupDigest(ctx, runtime.Secrets, p.AccountID, body, true); digestErr != nil {
				return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
			}
		}
		conn = calendar.Connection{ID: calendar.ConnectionID(id), Account: p.AccountID, Generation: q.ExpectedGeneration + 1, Kind: q.Kind, Delivery: "email", Enabled: true}
		if q.Kind == "google" {
			conn.Delivery = "google"
		} else {
			conn.Endpoint = q.Configuration.CalDAV.Endpoint
			conn.Username = q.Configuration.CalDAV.Username
			if q.AttendeeAddress != nil {
				conn.AttendeeAddress = *q.AttendeeAddress
			}
		}
		if q.SendingMailboxID != nil {
			raw, _ := base64.RawURLEncoding.DecodeString(*q.SendingMailboxID)
			conn.SendingMailbox, _ = identity.NewLogicalMailboxID(raw)
		}
		record = calendar.SetupRecord{Account: p.AccountID, OperationID: q.OperationID, Connection: conn.ID, ExpectedGeneration: q.ExpectedGeneration, Generation: conn.Generation, TrustEpoch: p.TrustEpoch.Uint64(), Digest: digest, State: "pending"}
		if q.Kind == "google" {
			record.AuthorizationDigest = sha256.Sum256([]byte(q.Configuration.Google.ClientID + "\x00" + q.Configuration.Google.AuthorizationCode))
		}
		record, err = runtime.Setup.BeginCalendarSetup(ctx, record, conn)
		if err != nil {
			return CalendarConnectionResult{}, mapCalendarError(err)
		}
	} else {
		return CalendarConnectionResult{}, mapCalendarError(err)
	}
	result := func(state calendar.StepState) CalendarConnectionResult {
		out := CalendarConnectionResult{Connection: redactCalendarConnection(conn), OperationID: q.OperationID, State: state}
		if state != "confirmed" {
			// A failed creation is visible but never enabled; a failed reconnect
			// leaves the working connection at its current generation.
			out.Connection.Generation = setup.RowGeneration(record)
			out.Connection.Enabled = record.ExpectedGeneration > 0
		}
		return out
	}
	if record.State == "confirmed" || record.State == "uncertain" || record.State == "failed" {
		out := result(record.State)
		if record.State == "confirmed" {
			cols, err := runtime.Store.Collections(ctx, p.AccountID, nil)
			if err != nil {
				return CalendarConnectionResult{}, mapCalendarError(err)
			}
			for _, col := range cols {
				if col.Connection == conn.ID {
					out.Connection.Calendars = append(out.Connection.Calendars, redactCalendarCollection(col))
				}
			}
		}
		return out, nil
	}
	// Until completion the connection row keeps its pre-setup generation.
	ref, _ := secrets.NewCalendarGenerationSecretRef(p.AccountID, uuid.MustParse(string(conn.ID)), setup.RowGeneration(record), secrets.SecretKindCalendarSetupJournal)
	journal := calendarSetupJournal{OperationID: q.OperationID, Digest: digest, Request: &q}
	var raw []byte
	if record.State != "pending" {
		var readErr error
		raw, readErr = runtime.Secrets.Get(ctx, ref)
		if readErr == nil {
			if json.Unmarshal(raw, &journal) != nil || journal.OperationID != q.OperationID || journal.Digest != digest {
				return CalendarConnectionResult{}, serviceProblem(ProblemConflict)
			}
		} else if !errors.Is(readErr, secrets.ErrNotFound) {
			return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
		}
	}
	if record.State == "pending" {
		// Persist encrypted intent and claim in-flight BEFORE the single-use exchange.
		raw, _ = json.Marshal(journal)
		if err = runtime.Secrets.Put(ctx, ref, raw); err != nil {
			return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
		}
		if err = runtime.Setup.AdvanceCalendarSetup(ctx, record, "pending", "in_flight"); err != nil {
			return CalendarConnectionResult{}, mapCalendarError(err)
		}
		if err = s.calendarAuthority(ctx, p); err != nil {
			return CalendarConnectionResult{}, err
		}
		prepared, prepareErr := runtime.Prepare(ctx, q)
		if prepareErr != nil {
			// Only a Google code exchange whose outcome is unknown may have
			// consumed the single-use code; every other failure is definitive.
			state := calendar.StepState("failed")
			var ambiguous *google.ExchangeUncertainError
			if errors.As(prepareErr, &ambiguous) {
				state = "uncertain"
			}
			if errors.Is(prepareErr, google.ErrGmailScopeGranted) {
				// A hosted Node without Gmail OAuth: the grant is dropped and the
				// setup settles failed. The calendar wire answers 400
				// invalid_request: the apps read a 403 as expired authorization
				// and would ask the person to reconnect.
				if _, err := s.settleCalendarSetup(ctx, runtime, record, ref, result, "failed", ""); err != nil {
					return CalendarConnectionResult{}, err
				}
				return CalendarConnectionResult{}, errProviderMethodUnavailable()
			}
			code := ""
			if state == "failed" {
				code = setup.FailureCode(prepareErr)
			}
			// The person sees only the bounded code; the operator needs the
			// provider's own (bounded, secret-free) reason in the Node log.
			slog.Default().Warn("calendar setup failed", "kind", q.Kind, "state", string(state), "code", code, "cause", setup.FailureCause(prepareErr))
			if code == setup.OriginApprovalRequiredCode {
				// The origin to approve rides on the result (and its exact retries).
				origin, plain := setup.ApprovalOrigin(prepareErr), result
				result = func(state calendar.StepState) CalendarConnectionResult {
					out := plain(state)
					out.ApprovalOrigin = origin
					return out
				}
			}
			return s.settleCalendarSetup(ctx, runtime, record, ref, result, state, code)
		}
		// Bound checks run before the prepared journal is written: an over-bound
		// or unjournalable discovery settles terminally with a bounded code and
		// never promotes the exchanged credential.
		if len(prepared.Collections) > calendar.MaxConnectionCalendars {
			return s.failCalendarSetup(ctx, runtime, record, ref, result, setup.LimitCode)
		}
		journal.Prepared = &prepared
		journal.Request = nil
		raw, _ = json.Marshal(journal)
		if len(raw) > secrets.MaxSecretValueBytes {
			return s.failCalendarSetup(ctx, runtime, record, ref, result, setup.MetadataLimitCode)
		}
		if err = runtime.Secrets.Put(ctx, ref, raw); err != nil {
			return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
		}
	} else if journal.Prepared == nil {
		// The process could have died after the provider consumed the code. Never
		// exchange again when no committed credential can settle that ambiguity.
		return s.settleCalendarSetup(ctx, runtime, record, ref, result, "uncertain", "")
	}
	if journal.Prepared == nil {
		return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
	}
	if err = s.calendarAuthority(ctx, p); err != nil {
		return CalendarConnectionResult{}, err
	}
	if _, err = s.calendarConnection(ctx, p, string(conn.ID), setup.RowGeneration(record)); err != nil {
		return CalendarConnectionResult{}, err
	}
	prepared := journal.Prepared
	if len(prepared.Collections) > calendar.MaxConnectionCalendars {
		// A journal written before the bound check existed is still settled.
		return s.failCalendarSetup(ctx, runtime, record, ref, result, setup.LimitCode)
	}
	kind := secrets.SecretKindCalendarPassword
	if q.Kind == "google" {
		kind = secrets.SecretKindCalendarOAuthCredential
	}
	activeRef, _ := secrets.NewCalendarGenerationSecretRef(p.AccountID, uuid.MustParse(string(conn.ID)), setup.RowGeneration(record), kind)
	credential, _ := encodeCalendarStoredCredential(conn.Generation, q.OperationID, prepared.Credential)
	if err = runtime.Secrets.Put(ctx, activeRef, credential); err != nil {
		return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
	}
	conn.AttendeeAddress = prepared.AttendeeAddress
	conn.Delivery = prepared.Delivery
	collections := append([]calendar.Collection(nil), prepared.Collections...)
	for i := range collections {
		collections[i].Connection = conn.ID
		collections[i].ID = calendar.CalendarID(uuid.NewSHA1(uuid.MustParse(string(conn.ID)), []byte(collections[i].ProviderID)).String())
	}
	out := result("confirmed")
	for _, col := range collections {
		out.Connection.Calendars = append(out.Connection.Calendars, redactCalendarCollection(col))
	}
	terminal, err := EncodeCalendarJSON(out)
	if err != nil || len(terminal) > 1<<20 {
		return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
	}
	record.Result = string(terminal)
	if err = runtime.Setup.CompleteCalendarSetup(ctx, record, conn, collections); err != nil {
		return CalendarConnectionResult{}, mapCalendarError(err)
	}
	// A committed journal row is enough to answer exact retries. Remove the
	// temporary credential copy after promotion; account/connection erasure also
	// removes it if this final cleanup is interrupted.
	completed, _ := secrets.NewCalendarGenerationSecretRef(p.AccountID, uuid.MustParse(string(conn.ID)), conn.Generation, secrets.SecretKindCalendarSetupJournal)
	_ = runtime.Secrets.Delete(context.WithoutCancel(ctx), completed)
	return out, nil
}

// calendarSetupDigest keys the setup request digest with a Node-held account
// secret, so a stored digest cannot confirm a guessed password. Exact replays
// of the same request produce the same digest.
func calendarSetupDigest(ctx context.Context, store secrets.SecretStore, a identity.AccountID, body []byte, create bool) ([32]byte, error) {
	ref, err := secrets.NewAccountSecretRef(a, secrets.SecretKindCalendarSetupDigestKey)
	if err != nil || store == nil {
		return [32]byte{}, calendar.ErrInvalid
	}
	key, err := store.Get(ctx, ref)
	if errors.Is(err, secrets.ErrNotFound) && create {
		fresh := make([]byte, 32)
		if _, err = rand.Read(fresh); err != nil {
			return [32]byte{}, err
		}
		if err = store.Put(ctx, ref, fresh); err != nil {
			return [32]byte{}, err
		}
		// Use whatever key is durable, even if a concurrent writer won.
		key, err = store.Get(ctx, ref)
	}
	if err != nil || len(key) != 32 {
		return [32]byte{}, calendar.ErrInvalid
	}
	return setup.Digest(key, body)
}

// failCalendarSetup settles an in-flight setup as failed with a bounded code.
func (s *Service) failCalendarSetup(ctx context.Context, runtime *CalendarRuntime, record calendar.SetupRecord, journal secrets.SecretRef, result func(calendar.StepState) CalendarConnectionResult, code string) (CalendarConnectionResult, error) {
	return s.settleCalendarSetup(ctx, runtime, record, journal, result, "failed", code)
}

// settleCalendarSetup records a terminal failed or uncertain setup. The
// redacted terminal result answers exact retries; no credential or calendar is
// promoted, and the encrypted setup journal (password, authorization code and
// verifier) is always erased. A failure to record the outcome is reported.
func (s *Service) settleCalendarSetup(ctx context.Context, runtime *CalendarRuntime, record calendar.SetupRecord, journal secrets.SecretRef, result func(calendar.StepState) CalendarConnectionResult, state calendar.StepState, code string) (CalendarConnectionResult, error) {
	out := result(state)
	out.Code = code
	terminal, err := EncodeCalendarJSON(out)
	if err != nil {
		return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
	}
	record.Result = string(terminal)
	// The provider exchange already happened; record its outcome even if the
	// request context ends.
	settle := context.WithoutCancel(ctx)
	advanceErr := runtime.Setup.AdvanceCalendarSetup(settle, record, "in_flight", state)
	if deleteErr := runtime.Secrets.Delete(settle, journal); deleteErr != nil && !errors.Is(deleteErr, secrets.ErrNotFound) && advanceErr == nil {
		return CalendarConnectionResult{}, serviceProblem(ProblemUnavailable)
	}
	if advanceErr != nil {
		return CalendarConnectionResult{}, mapCalendarError(advanceErr)
	}
	return out, nil
}

func validateCalendarConnectionCommand(q CalendarConnectionCommand) error {
	invalid := serviceProblem(ProblemInvalidRequest)
	if !validIdentifierBound(q.OperationID, 128) || q.ExpectedGeneration >= nodecalendarv1.CounterMaximum {
		return invalid
	}
	if q.ConnectionID == nil {
		if q.ExpectedGeneration != 0 {
			return invalid
		}
	} else if !validCanonicalUUID(*q.ConnectionID) || q.ExpectedGeneration == 0 {
		return invalid
	}
	if q.SendingMailboxID != nil {
		raw, err := base64.RawURLEncoding.DecodeString(*q.SendingMailboxID)
		if err != nil || len(raw) != 32 || base64.RawURLEncoding.EncodeToString(raw) != *q.SendingMailboxID {
			return invalid
		}
	}
	switch q.Kind {
	case "google":
		g := q.Configuration.Google
		if g == nil || q.Configuration.CalDAV != nil || g.AuthorizationCode == "" || !validPKCECodeVerifier(g.CodeVerifier) || g.ClientID == "" || !google.ValidLoopbackRedirectURI(g.RedirectURI) || q.AttendeeAddress != nil || q.SendingMailboxID != nil {
			return invalid
		}
	case "caldav":
		c := q.Configuration.CalDAV
		if c == nil || q.Configuration.Google != nil {
			return invalid
		}
		endpoint, err := url.Parse(c.Endpoint)
		if err != nil || caldav.ValidateEndpoint(endpoint) != nil || c.Username == "" || c.Password == "" {
			return invalid
		}
		// Origins beyond the endpoint's the person approved after a setup answered
		// origin_approval_required (CAL-5): https origins, spelled as approvalOrigin
		// was. The client reaches them through the same checked dialer and address
		// policy, and sends its Basic credentials nowhere else.
		if caldav.ValidApprovedOrigins(c.ApprovedRedirectOrigins) != nil {
			return invalid
		}
		if (q.SendingMailboxID == nil) != (q.AttendeeAddress == nil) {
			return invalid
		}
	default:
		return invalid
	}
	return nil
}
