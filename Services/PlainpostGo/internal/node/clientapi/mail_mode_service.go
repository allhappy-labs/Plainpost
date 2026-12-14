package clientapi

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var _ MailModeService = (*Service)(nil)

// MailCapabilities reports the mail-mode surface this Node serves. Several
// provider accounts per Plainpost account are always supported. IMAP import
// needs the assembled importer; Google import also needs the Desktop-app
// OAuth client and a Node that offers Gmail OAuth. Mirror coordinates need the assembled coordinate reader.
func (service *Service) MailCapabilities(ctx context.Context, principal sessionauth.Principal) (MailCapabilities, error) {
	if err := validatePrincipal(principal); err != nil {
		return MailCapabilities{}, err
	}
	if service == nil {
		return MailCapabilities{}, serviceProblem(ProblemUnavailable)
	}
	capabilities := MailCapabilities{MirrorCoordinates: service.coordinates != nil, MultiAccount: true}
	if service.mailboxLimit != nil {
		capabilities.MailboxLimit = service.mailboxLimit(ctx)
	}
	if service.providerImport != nil {
		capabilities.IMAPImport = true
		capabilities.GoogleImport = !service.hosted.RefuseGmailOAuth && service.providerImport.GoogleImportConfigured()
	}
	return capabilities, nil
}

// MailAccounts lists every provider account of the principal's Plainpost
// account with its per-account state. An account the closed wire family
// cannot represent (for example a deployed non-ASCII generic identity, a
// generic profile without a composing identity, or an assignment that does
// not map) is not described, rather than failing the whole list: it is named
// in Unavailable, with every logical mailbox the Node holds without an enabled
// configuration. When that account is the primary, PrimaryState says
// unavailable and the secondaries are still listed. Accounts removed from the
// Node are named in Removed. A device lets go of its copy of an account only
// for Removed: an account that was simply left out read to it as removed, and
// it removed the account with its mail (SW-3). Only a data-integrity failure
// (configured accounts without a primary) is a conflict.
func (service *Service) MailAccounts(ctx context.Context, principal sessionauth.Principal) (MailAccountsResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return MailAccountsResult{}, err
	}
	if service == nil || service.accounts == nil {
		return MailAccountsResult{}, serviceProblem(ProblemUnavailable)
	}
	rows, err := service.accounts.LoadMailAccounts(ctx, principal.AccountID)
	if err != nil {
		return MailAccountsResult{}, mapGoogleSetupError(err)
	}
	// Only a Node-wide outage (the runtime not serving) degrades every
	// account. One account's blocked or failing mailbox is that account's
	// own state below, never its siblings'.
	runtimeServing := false
	serving := service.serving
	if serving == nil && service.status != nil {
		serving = service.status
	}
	if serving != nil {
		servingErr := serving.Ready(ctx)
		if errors.Is(servingErr, context.Canceled) || errors.Is(servingErr, context.DeadlineExceeded) {
			return MailAccountsResult{}, serviceProblem(ProblemUnavailable)
		}
		runtimeServing = servingErr == nil
	}
	result := MailAccountsResult{Accounts: make([]MailAccount, 0, len(rows)), PrimaryState: MailPrimaryNone}
	primaries := 0
	for _, row := range rows {
		if row.Primary {
			primaries++
			result.PrimaryState = MailPrimaryUnavailable
		}
		account, ok := mapMailAccount(row, runtimeServing)
		if !ok {
			result.Unavailable = append(result.Unavailable, row.LogicalMailboxID)
			continue
		}
		if account.Primary {
			result.PrimaryState = MailPrimaryAvailable
		}
		result.Accounts = append(result.Accounts, account)
	}
	if len(rows) != 0 && primaries != 1 {
		return MailAccountsResult{}, serviceProblem(ProblemConflict)
	}
	if names, ok := service.accounts.(mailAccountNameReader); ok {
		named, err := names.LoadMailAccountNames(ctx, principal.AccountID)
		if err != nil {
			return MailAccountsResult{}, mapGoogleSetupError(err)
		}
		result.Unavailable = append(result.Unavailable, named.Unconfigured...)
		result.Removed = named.Removed
	}
	result.Unavailable, result.Removed = nameMailAccounts(result)
	if err := result.validate(); err != nil {
		return MailAccountsResult{}, serviceProblem(ProblemConflict)
	}
	return result, nil
}

// nameMailAccounts puts the catalog's Unavailable and Removed in wire order (sorted by logical mailbox bytes) and
// keeps every logical mailbox named once: a described account is in neither, and one the Node holds is not removed
// (the two reads are not one snapshot; an account added again between them is held).
func nameMailAccounts(result MailAccountsResult) (unavailable, removed []identity.LogicalMailboxID) {
	named := make(map[identity.LogicalMailboxID]struct{}, len(result.Accounts)+len(result.Unavailable)+len(result.Removed))
	for _, account := range result.Accounts {
		named[account.LogicalMailboxID] = struct{}{}
	}
	keep := func(list []identity.LogicalMailboxID) []identity.LogicalMailboxID {
		var kept []identity.LogicalMailboxID
		for _, logical := range list {
			if _, is := named[logical]; is || logical == (identity.LogicalMailboxID{}) {
				continue
			}
			named[logical] = struct{}{}
			kept = append(kept, logical)
		}
		slices.SortFunc(kept, func(a, b identity.LogicalMailboxID) int { return bytes.Compare(a[:], b[:]) })
		if len(kept) > int(MaxPageSize) {
			kept = kept[:MaxPageSize]
		}
		return kept
	}
	// Held accounts first: a logical mailbox the Node holds is never also listed as removed.
	unavailable = keep(result.Unavailable)
	removed = keep(result.Removed)
	return unavailable, removed
}

// transientFailureThreshold is how many consecutive failed sync attempts of
// a retried-soon kind (the server unreachable, rate limiting, a dropped
// connection) degrade an account: one blip stays ready, a server that stays
// unreachable is reported within about two minutes. A failure that is not
// retried soon degrades the account at once.
const transientFailureThreshold = 2

// mapMailAccount reports false for a row the mail-accounts family cannot
// represent; the caller decides whether that omits the row or fails the list.
func mapMailAccount(row postgres.MailAccountRow, runtimeServing bool) (MailAccount, bool) {
	state, reason := MailAccountReady, ProblemReason("")
	switch {
	case row.CredentialSubjectLeft:
		// The Node parked the credential itself: no provider refused it.
		state, reason = MailAccountAuthenticationRequired, ReasonCredentialSubjectLeft
	case row.BlockedErrorTag == vocabulary.ErrorAuthentication:
		state, reason = MailAccountAuthenticationRequired, ReasonProviderAuthentication
	case row.BlockedErrorTag != "":
		state, reason = MailAccountDegraded, errorTagReason(row.BlockedErrorTag)
	case accountFailing(row):
		state, reason = MailAccountDegraded, errorTagReason(row.FailingErrorTag)
	case !runtimeServing:
		state = MailAccountDegraded
	}
	account := MailAccount{
		Reason:           reason,
		Assignments:      make([]DiscoveredMailbox, 0, len(row.Assignments)),
		LogicalMailboxID: row.LogicalMailboxID,
		ProviderIdentity: row.ProviderIdentity,
		Primary:          row.Primary,
		ProviderKind:     string(row.ProviderKind),
		State:            state,
	}
	for _, assignment := range row.Assignments {
		if assignment.LogicalMailboxID != row.LogicalMailboxID {
			return MailAccount{}, false
		}
		mapped, ok := mapMailboxAssignment(assignment)
		if !ok {
			return MailAccount{}, false
		}
		account.Assignments = append(account.Assignments, mapped)
	}
	return account, account.validate() == nil
}

func accountFailing(row postgres.MailAccountRow) bool {
	switch row.FailingErrorTag {
	case vocabulary.ErrorUnavailable, vocabulary.ErrorRateLimited, vocabulary.ErrorClosed, vocabulary.ErrorNotFound, vocabulary.ErrorConflict:
		return row.FailureCount >= transientFailureThreshold
	}
	return row.FailureCount >= 1
}

// errorTagReason is the account reason a durable mailbox error tag supports.
// The durable tag doesn't keep why a connection failed, so an unavailable
// server is reported as unreachable.
func errorTagReason(tag vocabulary.ErrorTag) ProblemReason {
	switch tag {
	case vocabulary.ErrorAuthentication:
		return ReasonProviderAuthentication
	case vocabulary.ErrorTLS:
		return ReasonProviderTLS
	case vocabulary.ErrorProtocol:
		return ReasonProviderProtocol
	case vocabulary.ErrorRateLimited:
		return ReasonProviderRateLimited
	case vocabulary.ErrorUnavailable, vocabulary.ErrorClosed:
		return ReasonProviderUnreachable
	}
	return ""
}

// AccountSnapshot pages one provider account. The logical mailbox must belong
// to the principal's Plainpost account; a foreign or unknown one is
// unauthorized. The cursor is bound to that provider account.
func (service *Service) AccountSnapshot(ctx context.Context, principal sessionauth.Principal, request AccountSnapshotRequest) (SnapshotPage, error) {
	if err := validatePrincipal(principal); err != nil {
		return SnapshotPage{}, err
	}
	if service == nil || service.store == nil || request.validate() != nil {
		return SnapshotPage{}, serviceProblem(ProblemInvalidRequest)
	}
	logical := request.LogicalMailboxID
	page, err := service.snapshot(ctx, principal, SnapshotRequest{After: request.After, Limit: request.Limit}, []identity.LogicalMailboxID{logical}, &logical)
	if errors.Is(err, errForeignLogicalMailbox) {
		return SnapshotPage{}, serviceProblem(ProblemUnauthorized)
	}
	return page, err
}

// AllAccountDeltas is the delta feed of every provider account; each change
// already names its logical mailbox.
// Accounts whose first import is incomplete never stall the other accounts:
// they are reported as waiting and contribute no change.
// With WaitMilliseconds, an empty page after a cursor is held until a mail
// projection change of the principal's account commits (then re-read), the
// wait elapses, the request is cancelled or the Node shuts down.
func (service *Service) AllAccountDeltas(ctx context.Context, principal sessionauth.Principal, request DeltaRequest) (MailDeltaPage, error) {
	if err := validatePrincipal(principal); err != nil {
		return MailDeltaPage{}, err
	}
	if service == nil || service.store == nil || request.validate() != nil || request.CalendarFlags && service.calendarMail == nil {
		return MailDeltaPage{}, serviceProblem(ProblemInvalidRequest)
	}
	// A bootstrap (empty after) never waits: the caller needs its cursor.
	wait := request.WaitMilliseconds != 0 && request.After != "" && service.changes != nil
	var changed, trust <-chan struct{}
	if wait {
		// Taken before the read, so a commit between the read and the
		// hold still wakes it.
		changed = service.changes.Changed(principal.AccountID)
		trust = service.trustHead.channel()
	}
	result, err := service.allAccountDeltaPage(ctx, principal, request)
	// An account to snapshot again answers a held read as a change does: the device acts on it now (#84).
	if err != nil || !wait || len(result.Changes) != 0 || len(result.ResetAccounts) != 0 {
		return result, err
	}
	// A wake that brought nothing this read may return (a change of an account still waiting for its first
	// import, another reader's page) does not answer it: the read holds on for what is left of its wait. Answering
	// each such wake with an empty page made the device re-arm at once, a full signed request every time (NA-10).
	deadline := time.Now().Add(time.Duration(request.WaitMilliseconds) * time.Millisecond)
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return result, nil
		}
		switch service.holdForProjectionChange(ctx, principal.ClientID, changed, trust, remaining) {
		case holdChanged:
			// Taken before the read again, so a commit during it still wakes the next hold.
			changed = service.changes.Changed(principal.AccountID)
			result, err = service.allAccountDeltaPage(ctx, principal, request)
			if err != nil || len(result.Changes) != 0 || len(result.ResetAccounts) != 0 {
				return result, err
			}
		case holdTrustHeadChanged:
			result.TrustHeadChanged = true
			return result, nil
		default:
			return result, nil
		}
	}
}

func (service *Service) allAccountDeltaPage(ctx context.Context, principal sessionauth.Principal, request DeltaRequest) (MailDeltaPage, error) {
	page, waiting, reset, err := service.deltas(ctx, principal, request, nil, true)
	if err != nil {
		return MailDeltaPage{}, err
	}
	if request.CalendarFlags {
		if err := service.markCalendarParts(ctx, principal.AccountID, page.Changes); err != nil {
			return MailDeltaPage{}, mapProjectionError(err)
		}
	}
	result := MailDeltaPage{Changes: page.Changes, NextCursor: page.NextCursor, Revision: page.Revision, WaitingAccounts: append([]identity.LogicalMailboxID{}, waiting...), ResetAccounts: reset}
	if err := result.validate(); err != nil {
		return MailDeltaPage{}, serviceProblem(ProblemConflict)
	}
	return result, nil
}

// ProviderImporter is the assembled provider credential import lifecycle
// (*provider.ProviderImport). Nil leaves every provider route unavailable.
type ProviderImporter interface {
	ImportGoogleToken(context.Context, identity.AccountID, provider.GoogleTokenImport) (provider.ImportOutcome, error)
	ImportGoogleAuthorization(context.Context, identity.AccountID, provider.GoogleAuthorizationImport) (provider.ImportOutcome, error)
	ImportIMAP(context.Context, identity.AccountID, provider.IMAPImport) (provider.ImportOutcome, error)
	ImportGmailAppPassword(context.Context, identity.AccountID, provider.GmailPasswordImport) (provider.ImportOutcome, error)
	Remove(context.Context, identity.AccountID, identity.LogicalMailboxID, string) (bool, error)
	GoogleImportConfigured() bool
	GoogleAuthorizeConfigured() bool
	ImportMicrosoftAuthorization(context.Context, identity.AccountID, provider.MicrosoftAuthorizationImport) (provider.ImportOutcome, error)
	MicrosoftAuthorizeConfigured() bool
	MicrosoftClientID() string
}

var _ ProviderImporter = (*provider.ProviderImport)(nil)

// credentialImportContext names who imports a credential for its metadata
// row (0120): the verified device. The person joins when the Node's trust
// chain names persons.
func credentialImportContext(ctx context.Context, principal sessionauth.Principal) context.Context {
	return provider.WithCredentialImporter(ctx, provider.CredentialImporter{DeviceID: principal.ClientID})
}

// ImportGoogleToken imports a Google refresh token issued to the Desktop-app
// client for one logical mailbox of the principal's account. The token is
// copied once into the importer's request, which wipes it.
func (service *Service) ImportGoogleToken(ctx context.Context, principal sessionauth.Principal, request GoogleTokenImportRequest) (ProviderImportResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return ProviderImportResult{}, err
	}
	if service == nil || service.providerImport == nil {
		return ProviderImportResult{}, serviceProblem(ProblemUnavailable)
	}
	if request.validate() != nil {
		return ProviderImportResult{}, serviceProblem(ProblemInvalidRequest)
	}
	outcome, err := service.providerImport.ImportGoogleToken(credentialImportContext(ctx, principal), principal.AccountID, provider.GoogleTokenImport{
		Logical: request.LogicalMailboxID, ExpectedIdentity: request.ExpectedProviderIdentity, RefreshToken: []byte(request.RefreshToken),
	})
	if err != nil {
		return ProviderImportResult{}, mapGoogleImportError(err, service.providerImport.GoogleImportConfigured())
	}
	return providerImportResult(request.LogicalMailboxID, request.ExpectedProviderIdentity, outcome)
}

// mapGoogleImportError is mapGoogleSetupError for the Google import routes: an
// unavailable answer from a Node without its Google OAuth client says so.
func mapGoogleImportError(err error, configured bool) error {
	mapped := mapGoogleSetupError(err)
	if !configured && ProblemCategory(mapped) == ProblemUnavailable && ProblemReasonOf(mapped) == "" {
		return serviceProblemBecause(ProblemUnavailable, ReasonNodeMisconfigured)
	}
	return mapped
}

// GoogleProviderCapabilities reports whether this Node can redeem a Google
// authorization code itself: its Desktop-app OAuth client and that client's
// readable secret are configured, exactly the condition under which the
// calendar Google availability advertises that client's ID.
func (service *Service) GoogleProviderCapabilities(_ context.Context, principal sessionauth.Principal) (GoogleProviderCapabilities, error) {
	if err := validatePrincipal(principal); err != nil {
		return GoogleProviderCapabilities{}, err
	}
	if service == nil {
		return GoogleProviderCapabilities{}, serviceProblem(ProblemUnavailable)
	}
	return GoogleProviderCapabilities{GoogleAuthorize: service.providerImport != nil && service.providerImport.GoogleAuthorizeConfigured()}, nil
}

// AuthorizeGoogleProvider moves a Gmail account to the Node with the Node's
// own Google authorization: the importer redeems the client's authorization
// code with the Node's Desktop-app client secret and imports the account like
// ImportGoogleToken. The code and verifier are copied once into the
// importer's request, which wipes them; the refresh token never leaves the
// Node.
func (service *Service) AuthorizeGoogleProvider(ctx context.Context, principal sessionauth.Principal, request GoogleAuthorizeRequest) (ProviderImportResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return ProviderImportResult{}, err
	}
	if service == nil || service.providerImport == nil {
		return ProviderImportResult{}, serviceProblem(ProblemUnavailable)
	}
	if request.validate() != nil {
		return ProviderImportResult{}, serviceProblem(ProblemInvalidRequest)
	}
	outcome, err := service.providerImport.ImportGoogleAuthorization(credentialImportContext(ctx, principal), principal.AccountID, provider.GoogleAuthorizationImport{
		Logical: request.LogicalMailboxID, ExpectedIdentity: request.ExpectedProviderIdentity,
		Code: []byte(request.AuthorizationCode), Verifier: []byte(request.CodeVerifier), RedirectURI: request.RedirectURI,
	})
	if err != nil {
		return ProviderImportResult{}, mapGoogleImportError(err, service.providerImport.GoogleAuthorizeConfigured())
	}
	return providerImportResult(request.LogicalMailboxID, request.ExpectedProviderIdentity, outcome)
}

// MicrosoftProviderCapabilities reports whether this Node can take an Outlook
// account, and the client an app signs in against. A Node without its own
// Microsoft client answers off, never an error.
func (service *Service) MicrosoftProviderCapabilities(_ context.Context, principal sessionauth.Principal) (MicrosoftProviderCapabilities, error) {
	if err := validatePrincipal(principal); err != nil {
		return MicrosoftProviderCapabilities{}, err
	}
	if service == nil {
		return MicrosoftProviderCapabilities{}, serviceProblem(ProblemUnavailable)
	}
	capabilities := MicrosoftProviderCapabilities{Scopes: provider.MicrosoftConsentScopes()}
	if service.providerImport != nil && service.providerImport.MicrosoftAuthorizeConfigured() {
		capabilities.Authorize, capabilities.ClientID = true, service.providerImport.MicrosoftClientID()
	}
	return capabilities, nil
}

// AuthorizeMicrosoftProvider moves an Outlook.com or Microsoft 365 account to the
// Node: the importer redeems the code with the Node's own client. The code and
// verifier are copied once into the importer's request, which wipes them; no
// token ever leaves the Node.
func (service *Service) AuthorizeMicrosoftProvider(ctx context.Context, principal sessionauth.Principal, request MicrosoftAuthorizeRequest) (ProviderImportResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return ProviderImportResult{}, err
	}
	if service == nil || service.providerImport == nil {
		return ProviderImportResult{}, serviceProblem(ProblemUnavailable)
	}
	if request.validate() != nil {
		return ProviderImportResult{}, serviceProblem(ProblemInvalidRequest)
	}
	outcome, err := service.providerImport.ImportMicrosoftAuthorization(credentialImportContext(ctx, principal), principal.AccountID, provider.MicrosoftAuthorizationImport{
		Logical: request.LogicalMailboxID, ExpectedIdentity: request.ExpectedProviderIdentity,
		Code: []byte(request.AuthorizationCode), Verifier: []byte(request.CodeVerifier), RedirectURI: request.RedirectURI,
		Policy: service.hosted.Credentials,
	})
	if err != nil {
		return ProviderImportResult{}, mapGoogleImportError(err, service.providerImport.MicrosoftAuthorizeConfigured())
	}
	return providerImportResult(request.LogicalMailboxID, request.ExpectedProviderIdentity, outcome)
}

// ImportIMAPProvider imports a generic IMAP/SMTP password account. The Node
// sends through SMTP and appends to the Sent role, and composes as the
// expected identity; the role paths become the Sent/Trash overrides.
func (service *Service) ImportIMAPProvider(ctx context.Context, principal sessionauth.Principal, request IMAPProviderImportRequest) (ProviderImportResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return ProviderImportResult{}, err
	}
	if service == nil || service.providerImport == nil {
		return ProviderImportResult{}, serviceProblem(ProblemUnavailable)
	}
	if request.validate() != nil {
		return ProviderImportResult{}, serviceProblem(ProblemInvalidRequest)
	}
	roles := map[provider.SpecialUse]string{
		provider.SpecialUseInbox: request.Roles.Inbox, provider.SpecialUseSent: request.Roles.Sent,
		provider.SpecialUseDrafts: request.Roles.Drafts, provider.SpecialUseTrash: request.Roles.Trash,
	}
	if request.Roles.Archive != nil {
		roles[provider.SpecialUseArchive] = *request.Roles.Archive
	}
	outcome, err := service.providerImport.ImportIMAP(credentialImportContext(ctx, principal), principal.AccountID, provider.IMAPImport{
		Logical:          request.LogicalMailboxID,
		ExpectedIdentity: request.ExpectedProviderIdentity,
		Profile: provider.GenericProfile{
			IMAP:             provider.Endpoint{Host: request.IMAP.Host, Port: request.IMAP.Port, Security: provider.TransportSecurity(request.IMAP.Security)},
			SMTP:             provider.Endpoint{Host: request.SMTP.Host, Port: request.SMTP.Port, Security: provider.TransportSecurity(request.SMTP.Security)},
			Authentication:   provider.AuthenticationPassword,
			SentPolicy:       provider.SentAppendRequired,
			Overrides:        provider.MailboxOverrides{SentID: request.Roles.Sent, TrashID: request.Roles.Trash},
			ProviderIdentity: request.ExpectedProviderIdentity,
		},
		Username: request.Username,
		Password: []byte(request.Password),
		Roles:    roles,
	})
	if err != nil {
		return ProviderImportResult{}, mapGoogleSetupError(err)
	}
	return providerImportResult(request.LogicalMailboxID, request.ExpectedProviderIdentity, outcome)
}

// ImportGmailAppPassword moves a Gmail account to the Node with a Google app
// password. It needs no Google OAuth client, so it is served on every Node,
// a hosted one with Gmail OAuth off included. The password is copied once into
// the importer's request, which strips its spaces, seals it in the tenant
// secret store and wipes it. Google refusing the password is
// provider_authentication.
func (service *Service) ImportGmailAppPassword(ctx context.Context, principal sessionauth.Principal, request GmailPasswordImportRequest) (ProviderImportResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return ProviderImportResult{}, err
	}
	if service == nil || service.providerImport == nil {
		return ProviderImportResult{}, serviceProblem(ProblemUnavailable)
	}
	if request.validate() != nil {
		return ProviderImportResult{}, serviceProblem(ProblemInvalidRequest)
	}
	roles := map[provider.SpecialUse]string{
		provider.SpecialUseInbox: request.Roles.Inbox, provider.SpecialUseSent: request.Roles.Sent,
		provider.SpecialUseDrafts: request.Roles.Drafts, provider.SpecialUseTrash: request.Roles.Trash,
	}
	if request.Roles.Archive != nil {
		roles[provider.SpecialUseArchive] = *request.Roles.Archive
	}
	outcome, err := service.providerImport.ImportGmailAppPassword(credentialImportContext(ctx, principal), principal.AccountID, provider.GmailPasswordImport{
		Logical: request.LogicalMailboxID, ExpectedIdentity: request.ExpectedProviderIdentity, Password: []byte(request.Password), Roles: roles,
	})
	if err != nil {
		return ProviderImportResult{}, mapGoogleSetupError(err)
	}
	return providerImportResult(request.LogicalMailboxID, request.ExpectedProviderIdentity, outcome)
}

// RemoveProvider removes one provider account after verifying its identity.
// An unknown logical mailbox is absent; a different identity is unauthorized.
func (service *Service) RemoveProvider(ctx context.Context, principal sessionauth.Principal, request ProviderRemoveRequest) (ProviderRemoveResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return ProviderRemoveResult{}, err
	}
	if service == nil || service.providerImport == nil {
		return ProviderRemoveResult{}, serviceProblem(ProblemUnavailable)
	}
	if request.validate() != nil {
		return ProviderRemoveResult{}, serviceProblem(ProblemInvalidRequest)
	}
	removed, err := service.providerImport.Remove(ctx, principal.AccountID, request.LogicalMailboxID, request.ExpectedProviderIdentity)
	if err != nil {
		// Removal never talks to the provider: its refusals carry no reason.
		return ProviderRemoveResult{}, serviceProblem(ProblemCategory(mapGoogleSetupError(err)))
	}
	result := ProviderRemoveResult{LogicalMailboxID: request.LogicalMailboxID, State: "absent"}
	if removed {
		result.State = "removed"
	}
	return result, nil
}

func providerImportResult(logical identity.LogicalMailboxID, providerIdentity string, outcome provider.ImportOutcome) (ProviderImportResult, error) {
	if outcome.ProviderIdentity != providerIdentity {
		return ProviderImportResult{}, serviceProblem(ProblemConflict)
	}
	result := ProviderImportResult{Assignments: make([]DiscoveredMailbox, 0, len(outcome.Mailboxes)), LogicalMailboxID: logical, ProviderIdentity: outcome.ProviderIdentity, State: ProviderImportState(outcome.State)}
	for _, mailbox := range outcome.Mailboxes {
		mapped, ok := mapDiscoveredMailbox(mailbox.DisplayName, mailbox.Handle, mailbox.Role, &logical)
		if !ok {
			return ProviderImportResult{}, serviceProblem(ProblemConflict)
		}
		result.Assignments = append(result.Assignments, mapped)
	}
	if err := result.validate(); err != nil {
		return ProviderImportResult{}, serviceProblem(ProblemConflict)
	}
	return result, nil
}

// MirrorCoordinates returns provider coordinates (mailbox path, UIDVALIDITY,
// UID, flags) and the RFC Message-ID of projected messages to an
// authenticated, trusted device of the principal's own Plainpost account, so
// a native local store can key its rows exactly like direct IMAP sync (spec
// Amendment 3). The account comes only from the principal: an unknown or
// foreign message ID is omitted exactly like a message without an addressable
// membership, never an error. A result over the canonical family cap is a
// conflict; the client retries with a smaller batch.
func (service *Service) MirrorCoordinates(ctx context.Context, principal sessionauth.Principal, request MirrorCoordinatesRequest) (MirrorCoordinatesResult, error) {
	if err := validatePrincipal(principal); err != nil {
		return MirrorCoordinatesResult{}, err
	}
	if service == nil || service.coordinates == nil {
		return MirrorCoordinatesResult{}, serviceProblem(ProblemUnavailable)
	}
	if request.validate() != nil {
		return MirrorCoordinatesResult{}, serviceProblem(ProblemInvalidRequest)
	}
	ids := make([]mail.MessageID, 0, len(request.MessageIDs))
	for _, value := range request.MessageIDs {
		// A wire identifier that is not a storable message ID names no message.
		if id := mail.MessageID(value); id.Validate() == nil {
			ids = append(ids, id)
		}
	}
	result := MirrorCoordinatesResult{Records: []MirrorCoordinate{}}
	if len(ids) == 0 {
		return result, nil
	}
	rows, err := service.coordinates.MirrorCoordinates(ctx, principal.AccountID, ids)
	if err != nil {
		if errors.Is(err, mail.ErrConflict) {
			return MirrorCoordinatesResult{}, serviceProblem(ProblemConflict)
		}
		return MirrorCoordinatesResult{}, serviceProblem(ProblemUnavailable)
	}
	requested := make(map[mail.MessageID]struct{}, len(ids))
	for _, id := range ids {
		requested[id] = struct{}{}
	}
	for _, row := range rows {
		if _, ok := requested[row.MessageID]; !ok {
			return MirrorCoordinatesResult{}, serviceProblem(ProblemConflict)
		}
		record := MirrorCoordinate{Memberships: make([]MirrorMembership, 0, len(row.Memberships)), MessageID: string(row.MessageID)}
		if row.RFCMessageID != "" {
			rfcMessageID := row.RFCMessageID
			record.RFCMessageID = &rfcMessageID
		}
		for _, membership := range row.Memberships {
			record.Memberships = append(record.Memberships, MirrorMembership{
				Flags:            mapFlags(membership.Flags),
				LogicalMailboxID: membership.LogicalMailbox,
				MailboxPath:      membership.MailboxPath,
				UID:              membership.UID,
				UIDValidity:      membership.UIDValidity,
			})
		}
		result.Records = append(result.Records, record)
	}
	// validate also refuses two memberships at one (logical mailbox, path),
	// which the closed family cannot represent.
	if err := result.validate(); err != nil {
		return MirrorCoordinatesResult{}, serviceProblem(ProblemConflict)
	}
	if encoded, err := EncodeMirrorCoordinatesResultV1(result); err != nil || len(encoded) > maxCanonicalFamilyBytes {
		return MirrorCoordinatesResult{}, serviceProblem(ProblemConflict)
	}
	return result, nil
}

// errForeignLogicalMailbox keeps a logical mailbox outside the principal's
// account distinct from projection conflicts until the per-account route
// maps it to unauthorized.
var errForeignLogicalMailbox = errors.New("logical mailbox does not belong to the account")

// GmailAppPasswordCapability is listed in GET /v1/capabilities by every Node
// that serves POST /v1/mail/providers/gmail/password-import (all of them,
// hosted or self-hosted). An app offers the Gmail app password only when it is
// listed.
const GmailAppPasswordCapability = "gmail_app_password.v1"

// MicrosoftOAuthCapability is listed in GET /v1/capabilities by every Node, which
// all serve /v1/mail/providers/microsoft/*. Whether a Node's own Microsoft client
// is configured is that route's answer, not this string's.
const MicrosoftOAuthCapability = "microsoft_oauth.v1"
