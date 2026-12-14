package ffi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
	"github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/transport"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The registry calls (core-account-registry design §2.4, CR-5): Accounts, AddAccount, UpdateAccount and
// DeleteAccount, the AccountsChanged event and the SecretProbe host request. The core keeps the device's accounts
// (core_accounts, CR-3) and adds, signs in and deletes them itself; the host keeps only the vault and the sign-in UI.
//
// Credentials cross core-api once, in AddAccount and UpdateAccount, and go straight to the vault (SecretPut). They are
// never stored, logged, put in an event or an error message: every message below is built from codes, IDs and the
// provider's own refusal, never from a request's secret (accounts_calls_test.go pins it).

const defaultAccountCheckTimeout = 60 * time.Second

// inboxSpecialUse is the setup INBOX's special use, as Swift's setup cached it.
var inboxSpecialUse = `\Inbox`

// mailSecretKinds are every device secret an account's mail can hold, which a deletion deletes (the store records
// them with a deletion a PurgeAccountMail began, too).
var mailSecretKinds = sqlite.MailSecretKinds

func init() {
	registerRead(readSpec{Kind: api.AccountsKind, Has: func(r api.Request) bool { return r.Accounts != nil },
		Direct: func(c *core, ctx context.Context, _ api.Request, submitted bool) api.ResponseEnvelope {
			return c.accountsRead(ctx, submitted)
		}})
	registerSubmit(submitSpec{Kind: api.AddAccountKind, Has: func(r api.Request) bool { return r.AddAccount != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused, ok := c.registryRefusal("AddAccount", submitted); ok {
				return refused
			}
			return c.addAccount(ctx, *request.AddAccount)
		}})
	registerSubmit(submitSpec{Kind: api.UpdateAccountKind, Has: func(r api.Request) bool { return r.UpdateAccount != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused, ok := c.registryRefusal("UpdateAccount", submitted); ok {
				return refused
			}
			return c.updateAccount(ctx, *request.UpdateAccount)
		}})
	registerSubmit(submitSpec{Kind: api.DeleteAccountKind, Has: func(r api.Request) bool { return r.DeleteAccount != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			if refused, ok := c.registryRefusal("DeleteAccount", submitted); ok {
				return refused
			}
			purge, err := c.deleteRegistryAccount(ctx, request.DeleteAccount.AccountID, nil, true)
			if err != nil {
				return registryErrorResponse("DeleteAccount", err)
			}
			return okResponse(api.Result{AccountDeleted: &api.AccountDeleted{AccountID: request.DeleteAccount.AccountID, Purge: purge}})
		}})
	registerHostRequest(hostRequestSpec{Kind: api.HostSecretProbeKind,
		Has:       func(r api.HostRequest) bool { return r.HostSecretProbe != nil },
		HasResult: func(r api.HostResult) bool { return r.HostSecretProbeResult != nil },
	})
}

// registryRefusal answers a registry write that isn't a writer's submit.
func (c *core) registryRefusal(kind string, submitted bool) (api.ResponseEnvelope, bool) {
	if !submitted {
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, kind+" waits on the host's vault: submit only"), true
	}
	if c.config.Role != api.CoreRoleWriter {
		return errorResponse(api.CoreErrorCodeForbidden, "the account registry is the writer core's"), true
	}
	return api.ResponseEnvelope{}, false
}

// registryError is a registry call's failure with its code; its message never holds a credential.
type registryError struct {
	code    api.CoreErrorCode
	message string
}

func (e *registryError) Error() string { return e.message }

func registryFail(code api.CoreErrorCode, message string) error {
	return &registryError{code: code, message: message}
}

// registryErrorResponse maps a registry call's error: its own code, a provider's refusal, the account engine's and
// the store's errors.
func registryErrorResponse(kind string, err error) api.ResponseEnvelope {
	var known *registryError
	var refused *accounts.ProviderError
	switch {
	case errors.As(err, &known):
		return errorResponse(known.code, kind+": "+known.message)
	case errors.As(err, &refused):
		return providerFailureResponse(refused.Failure)
	case errors.Is(err, host.ErrSecretConflict), errors.Is(err, host.ErrSecretInvalid):
		return errorResponse(api.CoreErrorCodeHostFailed, kind+": the vault didn't take the credentials")
	}
	if _, ok := sqlite.AsRefusal(err); ok {
		return nodeStoreError(err)
	}
	var core coreErr
	if errors.As(err, &core) {
		return errorResponse(core.code, kind+": "+core.message)
	}
	return accountErrorResponse(err)
}

// MARK: Accounts

// accountsRead answers Accounts on the read-only connections, so a reader core answers it too. A store it can't read
// yet (no file, a reset, another schema) is loaded false with no accounts: never "no accounts".
func (c *core) accountsRead(ctx context.Context, submitted bool) api.ResponseEnvelope {
	response := c.answerOnReadStore(ctx, submitted, func(ctx context.Context, db *sqlite.DB) (api.Result, error) {
		list, err := registryAccounts(ctx, db)
		if err != nil {
			return api.Result{}, err
		}
		return api.Result{AccountsResult: &api.AccountsResult{Loaded: true, Accounts: list}}, nil
	})
	if !response.Ok && response.Error != nil && response.Error.Code == api.CoreErrorCodeStoreUnavailable {
		return okResponse(api.Result{AccountsResult: &api.AccountsResult{Loaded: false, Accounts: []api.RegistryAccount{}}})
	}
	return response
}

// registryAccounts is the registry with each account's mail source, without the accounts being deleted.
func registryAccounts(ctx context.Context, db *sqlite.DB) ([]api.RegistryAccount, error) {
	rows, err := db.RegistryAccounts(ctx)
	if err != nil {
		return nil, err
	}
	sources, err := db.MailSources(ctx)
	if err != nil {
		return nil, err
	}
	deletions, err := db.AccountDeletions(ctx)
	if err != nil {
		return nil, err
	}
	deleting := map[string]bool{}
	for _, deletion := range deletions {
		deleting[deletion.AccountID] = true
	}
	bySource := map[string]api.MailSourceRow{}
	for _, s := range sources {
		bySource[s.AccountID] = api.MailSourceRow{AccountID: s.AccountID, Source: s.Kind, Mode: s.Mode, NodeID: s.NodeID,
			LogicalMailboxID: s.LogicalMailboxID, ProviderIdentity: s.ProviderIdentity, Generation: s.Generation}
	}
	list := make([]api.RegistryAccount, 0, len(rows))
	for _, row := range rows {
		if deleting[row.ID] {
			continue
		}
		account := api.RegistryAccount{AccountID: row.ID, Scope: row.Scope, Email: row.Email, DisplayName: row.DisplayName,
			Username: row.Username, AuthKind: api.AccountAuthKind(row.AuthKind), AuthState: api.RegistryAccountAuthState(row.AuthState),
			Origin: api.RegistryAccountOrigin(row.Origin), CreatedAt: unixSeconds(row.CreatedAt), UpdatedAt: unixSeconds(row.UpdatedAt)}
		if row.SentMailbox != nil && *row.SentMailbox != "" {
			sent := *row.SentMailbox
			account.SentMailbox = &sent
		}
		if row.HasServers() {
			account.Servers = &api.AccountServers{
				IMAP: api.ProviderEndpoint{Host: row.IMAP.Host, Port: int64(row.IMAP.Port), Security: api.SocketSecurity(row.IMAP.Security)},
				SMTP: api.SubmitEndpoint{Host: row.SMTP.Host, Port: int64(row.SMTP.Port), Security: api.SubmitSecurity(row.SMTP.Security)},
			}
		}
		if source, ok := bySource[row.ID]; ok {
			account.Source = &source
		}
		list = append(list, account)
	}
	return list, nil
}

// MARK: Profiles and credentials

// accountLogin is a request's credentials as the checks and the vault take them. Its secrets never leave this file
// except through SecretPut and the servers' own logins.
type accountLogin struct {
	auth accounts.AuthKind
	// imapSecret and smtpSecret are the passwords, or the same access token for XOAUTH2.
	imapSecret, smtpSecret string
	xoauth2                bool
	// secrets are what goes into the vault, by kind.
	secrets map[host.SecretKind]string
}

// loginOf reads a request's credentials. A Microsoft one without an access token is refreshed once with the build's
// client (a rotated refresh token is stored in place of the one handed in).
func (c *core) loginOf(ctx context.Context, credentials api.AccountCredentials) (accountLogin, error) {
	switch {
	case credentials.PasswordCredentials != nil:
		p := credentials.PasswordCredentials
		smtp := p.IMAPPassword
		if p.SMTPPassword != nil {
			smtp = *p.SMTPPassword
		}
		return accountLogin{auth: accounts.AuthPassword, imapSecret: p.IMAPPassword, smtpSecret: smtp,
			secrets: map[host.SecretKind]string{host.SecretKindIMAPPassword: p.IMAPPassword, host.SecretKindSMTPPassword: smtp}}, nil
	case credentials.MicrosoftOAuthCredentials != nil:
		m := credentials.MicrosoftOAuthCredentials
		refresh, access := m.RefreshToken, ""
		if m.AccessToken != nil {
			access = *m.AccessToken
		} else {
			got, rotated, err := c.accounts.SetupAccessToken(ctx, accounts.AuthOAuthMicrosoft, refresh)
			if err != nil {
				if errors.Is(err, accounts.ErrNoOAuthClient) {
					return accountLogin{}, registryFail(api.CoreErrorCodeCredentialUnavailable,
						"the build names no Microsoft OAuth client (Config.oauthClients.microsoft), so the access token can't be refreshed")
				}
				return accountLogin{}, err
			}
			access = got
			if rotated != "" {
				refresh = rotated
			}
		}
		return accountLogin{auth: accounts.AuthOAuthMicrosoft, imapSecret: access, smtpSecret: access, xoauth2: true,
			secrets: map[host.SecretKind]string{host.SecretKindMicrosoftRefreshToken: refresh}}, nil
	}
	return accountLogin{}, registryFail(api.CoreErrorCodeInvalidRequest, "credentials name no sign-in")
}

// profileServers works out each server's protection from host and port (core/policy/transport), or takes the
// request's own, which only a test build may give (Config.allowTestAnchors: the DEBUG mail fixture's TLS on loopback
// ports).
func (c *core) profileServers(servers api.AccountProfileServers) (imap, smtp sqlite.RegistryEndpoint, err error) {
	allowTest := c.config.AllowTestAnchors != nil && *c.config.AllowTestAnchors
	if (servers.IMAP.Security != nil || servers.SMTP.Security != nil) && !allowTest {
		return imap, smtp, registryFail(api.CoreErrorCodeForbidden,
			"a server's security needs Config.allowTestAnchors (test builds only); the core works it out from host and port")
	}
	imap = sqlite.RegistryEndpoint{Host: transport.NormalizedHost(servers.IMAP.Host), Port: int(servers.IMAP.Port),
		Security: string(transport.IMAP(servers.IMAP.Host, int(servers.IMAP.Port)))}
	if s := servers.IMAP.Security; s != nil {
		imap.Security = string(*s)
	}
	security, _ := transport.SMTP(servers.SMTP.Host, int(servers.SMTP.Port))
	smtp = sqlite.RegistryEndpoint{Host: transport.NormalizedHost(servers.SMTP.Host), Port: int(servers.SMTP.Port), Security: string(security)}
	if s := servers.SMTP.Security; s != nil {
		smtp.Security = string(*s)
	}
	if imap.Host == "" || smtp.Host == "" {
		return imap, smtp, registryFail(api.CoreErrorCodeInvalidRequest, "a server's host is empty")
	}
	return imap, smtp, nil
}

// registration is the account engine's view of a registry row (refs derived from its ID and auth kind).
func registration(row sqlite.RegistryAccount) (accounts.Account, error) {
	return accounts.AccountOf(recordOfRow(row))
}

// checkLogin is setup's check of the servers with a login: IMAP (VerifyIMAP's), then an SMTP login (no message).
func (c *core) checkLogin(ctx context.Context, row sqlite.RegistryAccount, login accountLogin, anchors [][]byte, timeout *int64) error {
	window := defaultAccountCheckTimeout
	if timeout != nil {
		window = time.Duration(*timeout) * time.Second
	}
	imapCtx, cancel := context.WithTimeout(ctx, window)
	_, f := accounts.VerifyIMAP(imapCtx, accounts.Endpoint{Host: row.IMAP.Host, Port: uint16(row.IMAP.Port), Security: row.IMAP.Security},
		row.Username, login.imapSecret, login.xoauth2, c.accountsDial(), accounts.VerifyOptions{TrustAnchorsDER: anchors})
	cancel()
	if f != nil {
		return &accounts.ProviderError{Failure: f}
	}
	mechanism := provider.SMTPAuthPlain
	if login.xoauth2 {
		mechanism = provider.SMTPAuthXOAUTH2
	}
	smtpCtx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	if f := provider.ProbeSMTP(smtpCtx, provider.SMTPSubmitRequest{Host: row.SMTP.Host, Port: uint16(row.SMTP.Port),
		Security: provider.SMTPSecurity(row.SMTP.Security), Mechanism: mechanism, Username: row.Username, Secret: login.smtpSecret,
		TrustAnchorsDER: anchors, DialContext: c.accountsDial()}); f != nil {
		return &accounts.ProviderError{Failure: f}
	}
	return nil
}

// putSecrets puts a login's secrets into the vault, once each.
func (c *core) putSecrets(ctx context.Context, accountID string, login accountLogin) error {
	kinds := make([]host.SecretKind, 0, len(login.secrets))
	for kind := range login.secrets {
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	for _, kind := range kinds {
		ref, err := host.NewDeviceSecretRef(accountID, kind)
		if err != nil {
			return registryFail(api.CoreErrorCodeInvalidRequest, "the account's ID can't name a vault record")
		}
		if err := (hostSecrets{c: c}).Put(ctx, ref, []byte(login.secrets[kind])); err != nil {
			return err
		}
	}
	return nil
}

// withWriterStore runs fn on the writer's store, held for the call (ResetStore waits). Never call it from code that
// already holds the store (useStore): the swap lock isn't reentrant behind a waiting ResetStore.
func (c *core) withWriterStore(fn func(db *sqlite.DB) error) error {
	release := c.useStore()
	defer release()
	if c.sync.store == nil {
		return errNoStore
	}
	return fn(c.sync.store)
}

// announceAccounts tells the host the registry changed: the IDLE watches follow, MailboxChanged at the change log's
// last seq wakes the replay of a source write, and AccountsChanged names the accounts.
func (c *core) announceAccounts(sourceWritten bool, accountIDs ...string) {
	c.accountsChanged()
	if sourceWritten {
		_ = c.withWriterStore(func(db *sqlite.DB) error {
			if seq, err := db.LastChangeSeq(c.ctx); err == nil && seq > 0 {
				for _, id := range accountIDs {
					c.emitMailboxChanged(id, "", seq)
				}
			}
			return nil
		})
	}
	c.emit(api.CoreEvent{AccountsChanged: &api.AccountsChanged{AccountIDs: append([]string{}, accountIDs...)}})
}

// MARK: AddAccount

func (c *core) addAccount(ctx context.Context, r api.AddAccount) api.ResponseEnvelope {
	anchors, refused := c.testAnchors(r.TrustAnchorsDER)
	if refused != nil {
		return *refused
	}
	imap, smtp, err := c.profileServers(r.Profile.Servers)
	if err != nil {
		return registryErrorResponse("AddAccount", err)
	}
	scope := rules.PersonalScope
	if r.Profile.Scope != nil {
		if scope, err = rules.ParseAccountIDScope(*r.Profile.Scope); err != nil {
			return errorResponse(api.CoreErrorCodeInvalidRequest, "AddAccount: scope is personal or a team tenant UUID")
		}
	}
	accountID := rules.StableAccountID(scope, r.Profile.Email)
	auth := accounts.AuthPassword
	if r.Credentials.MicrosoftOAuthCredentials != nil {
		auth = accounts.AuthOAuthMicrosoft
	}
	row := sqlite.RegistryAccount{ID: accountID, Scope: scope.String(), Email: r.Profile.Email, Username: r.Profile.Username,
		AuthKind: string(auth), AuthState: sqlite.RegistryAuthStateOK, IMAP: imap, SMTP: smtp, Origin: sqlite.RegistryOriginDevice,
		SentMailbox: r.Profile.SentMailbox}
	if r.Profile.DisplayName != nil {
		row.DisplayName = *r.Profile.DisplayName
	}
	// The engine's checks first: an OAuth account's servers must be its provider's, and it needs a client.
	account, err := registration(row)
	if err == nil {
		err = c.accounts.CheckRegistration(account)
	}
	if err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest,
			"AddAccount: the profile doesn't fit its sign-in (an OAuth account's servers are its provider's, and the build names its client)")
	}
	// An account already here changes nothing: no check, no secret. A deletion of the same ID still recorded (a
	// failed step) is finished first, so its resume can never take the new account with it.
	var (
		exists   bool
		deletion sqlite.AccountDeletion
		deleting bool
	)
	if err := c.withWriterStore(func(db *sqlite.DB) error {
		var err error
		if deletion, deleting, err = db.AccountDeletion(ctx, accountID); err != nil || deleting {
			return err
		}
		_, exists, err = db.RegistryAccount(ctx, accountID)
		return err
	}); err != nil {
		return registryErrorResponse("AddAccount", err)
	}
	if deleting {
		if _, err := c.finishAccountDeletion(ctx, deletion, nil); err != nil {
			return registryErrorResponse("AddAccount", err)
		}
	}
	if exists {
		return okResponse(api.Result{AccountAdded: &api.AccountAdded{AccountID: accountID, Outcome: api.AccountAddedOutcomeAlreadyOnDevice}})
	}
	login, err := c.loginOf(ctx, r.Credentials)
	if err != nil {
		return registryErrorResponse("AddAccount", err)
	}
	if err := c.checkLogin(ctx, row, login, anchors, r.TimeoutSeconds); err != nil {
		return registryErrorResponse("AddAccount", err)
	}
	// The secrets before the rows: a crash between leaves an orphan secret, which the next add overwrites.
	if err := c.putSecrets(ctx, accountID, login); err != nil {
		return registryErrorResponse("AddAccount", err)
	}
	inbox := sqlite.SetupInbox{ID: identity.MailboxID(accountID, "INBOX"), Name: "INBOX", Path: "INBOX", SpecialUse: &inboxSpecialUse}
	var added bool
	if err := c.withWriterStore(func(db *sqlite.DB) error {
		var err error
		added, err = db.AddRegistryAccount(ctx, row, inbox, time.Now())
		return err
	}); err != nil {
		return registryErrorResponse("AddAccount", err)
	}
	if !added {
		// Another add of the same account won the race: its row stands (and the vault holds this one's secrets,
		// as a re-add would).
		return okResponse(api.Result{AccountAdded: &api.AccountAdded{AccountID: accountID, Outcome: api.AccountAddedOutcomeAlreadyOnDevice}})
	}
	if err := c.accounts.Register(account); err != nil {
		// The row is stored: the next open loads it. Never a credential in the log: the engine's error names none.
		c.log(api.LogEventLevelWarning, "account registry: "+accountID+" added but not served until the next open: "+err.Error(), "")
	}
	if runner := c.jobs.runner.Load(); runner != nil {
		runner.AccountRegistered(accountID) // CR-11: a send job that waited for this account runs now
	}
	c.announceAccounts(true, accountID)
	return okResponse(api.Result{AccountAdded: &api.AccountAdded{AccountID: accountID, Outcome: api.AccountAddedOutcomeAdded}})
}

// MARK: UpdateAccount

func (c *core) updateAccount(ctx context.Context, r api.UpdateAccount) api.ResponseEnvelope {
	anchors, refused := c.testAnchors(r.TrustAnchorsDER)
	if refused != nil {
		return *refused
	}
	var (
		stored              sqlite.RegistryAccount
		found, beingDeleted bool
	)
	if err := c.withWriterStore(func(db *sqlite.DB) error {
		var err error
		if stored, found, err = db.RegistryAccount(ctx, r.AccountID); err != nil {
			return err
		}
		_, beingDeleted, err = db.AccountDeletion(ctx, r.AccountID)
		return err
	}); err != nil {
		return registryErrorResponse("UpdateAccount", err)
	}
	if !found || beingDeleted {
		return errorResponse(api.CoreErrorCodeUnknownAccount, "UpdateAccount: the registry has no such account")
	}
	next := stored
	if r.DisplayName != nil {
		next.DisplayName = *r.DisplayName
	}
	if r.SentMailbox != nil {
		next.SentMailbox = nil
		if *r.SentMailbox != "" {
			sent := *r.SentMailbox
			next.SentMailbox = &sent
		}
	}
	if r.Servers != nil {
		imap, smtp, err := c.profileServers(*r.Servers)
		if err != nil {
			return registryErrorResponse("UpdateAccount", err)
		}
		next.IMAP, next.SMTP = imap, smtp
	}
	if !stored.HasServers() && (r.Servers == nil) != (r.Credentials == nil) {
		return errorResponse(api.CoreErrorCodeInvalidRequest,
			"UpdateAccount: an account that came through the Sync Node is signed in here with servers and credentials together")
	}
	signIn := r.Servers != nil || r.Credentials != nil
	var login *accountLogin
	if r.Credentials != nil {
		next.AuthKind = sqlite.RegistryAuthPassword
		if r.Credentials.MicrosoftOAuthCredentials != nil {
			next.AuthKind = sqlite.RegistryAuthOAuthMicrosoft
		}
	} else if r.Servers != nil && stored.AuthKind != sqlite.RegistryAuthPassword {
		return errorResponse(api.CoreErrorCodeInvalidRequest,
			"UpdateAccount: an OAuth account's servers are its provider's; sign in again with credentials instead")
	}
	var account accounts.Account
	if signIn {
		next.AuthState = sqlite.RegistryAuthStateOK
		var err error
		if account, err = registration(next); err == nil {
			err = c.accounts.CheckRegistration(account)
		}
		if err != nil {
			return errorResponse(api.CoreErrorCodeInvalidRequest, "UpdateAccount: the servers don't fit the account's sign-in")
		}
		if r.Credentials != nil {
			got, err := c.loginOf(ctx, *r.Credentials)
			if err != nil {
				return registryErrorResponse("UpdateAccount", err)
			}
			login = &got
		} else {
			got, err := c.storedPasswords(ctx, r.AccountID)
			if err != nil {
				return registryErrorResponse("UpdateAccount", err)
			}
			login = &got
		}
		if err := c.checkLogin(ctx, next, *login, anchors, r.TimeoutSeconds); err != nil {
			return registryErrorResponse("UpdateAccount", err)
		}
		if r.Credentials != nil {
			if err := c.putSecrets(ctx, r.AccountID, *login); err != nil {
				return registryErrorResponse("UpdateAccount", err)
			}
		}
	}
	if err := c.withWriterStore(func(db *sqlite.DB) error { return db.PutRegistryAccount(ctx, next, time.Now()) }); err != nil {
		return registryErrorResponse("UpdateAccount", err)
	}
	if signIn {
		// Serves the new servers or sign-in at once, and clears needsSignIn (AccountState ok).
		if err := c.accounts.Register(account); err != nil {
			c.log(api.LogEventLevelWarning, "account registry: "+r.AccountID+" updated but not served until the next open: "+err.Error(), "")
		} else if runner := c.jobs.runner.Load(); runner != nil {
			runner.AccountRegistered(r.AccountID) // a send that waited for an account Open couldn't serve runs now
		}
		if next.AuthKind != stored.AuthKind {
			// The old sign-in's secrets go once the row names the new one; a failure leaves an unused record.
			c.deleteSecretsExcept(ctx, r.AccountID, login.secrets)
		}
	}
	if next.DisplayName != stored.DisplayName || !sameOptional(next.SentMailbox, stored.SentMailbox) || signIn {
		c.announceAccounts(false, r.AccountID)
	}
	return okResponse(api.Result{Accepted: &api.Accepted{}})
}

// storedPasswords is a password account's login from the vault (UpdateAccount's new servers with the stored sign-in).
func (c *core) storedPasswords(ctx context.Context, accountID string) (accountLogin, error) {
	read := func(kind host.SecretKind) (string, error) {
		ref, err := host.NewDeviceSecretRef(accountID, kind)
		if err != nil {
			return "", registryFail(api.CoreErrorCodeInvalidRequest, "the account's ID can't name a vault record")
		}
		value, err := (hostSecrets{c: c}).Get(ctx, ref)
		if errors.Is(err, host.ErrSecretNotFound) {
			return "", registryFail(api.CoreErrorCodeCredentialUnavailable, "the account's password isn't in the vault; sign in again")
		}
		return string(value), err
	}
	imap, err := read(host.SecretKindIMAPPassword)
	if err != nil {
		return accountLogin{}, err
	}
	smtp, err := read(host.SecretKindSMTPPassword)
	if err != nil {
		return accountLogin{}, err
	}
	return accountLogin{auth: accounts.AuthPassword, imapSecret: imap, smtpSecret: smtp}, nil
}

// deleteSecretsExcept deletes the account's mail secrets of the kinds keep doesn't name.
func (c *core) deleteSecretsExcept(ctx context.Context, accountID string, keep map[host.SecretKind]string) {
	for _, kind := range mailSecretKinds {
		if _, kept := keep[kind]; kept {
			continue
		}
		ref, err := host.NewDeviceSecretRef(accountID, kind)
		if err != nil {
			return
		}
		if err := (hostSecrets{c: c}).Delete(ctx, ref); err != nil && !errors.Is(err, host.ErrSecretNotFound) {
			c.log(api.LogEventLevelInfo, fmt.Sprintf("account registry: %s: an old %s record stayed in the vault", accountID, kind), "")
		}
	}
}

func sameOptional(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// MARK: DeleteAccount

// deleteRegistryAccount deletes an account from this device, recording the deletion first so a crash or a failed
// step is finished later (the next DeleteAccount, or resumeAccountDeletions at the writer's open). expectedNode
// fences the purge on a Node-backed source at that generation (the switcher's release of a Node-only account).
// requireKnown: an account with neither a registry row nor a deletion under way is unknown_account.
func (c *core) deleteRegistryAccount(ctx context.Context, accountID string, expectedNode *int64, requireKnown bool) (api.PurgeAccountMailResult, error) {
	var deletion sqlite.AccountDeletion
	err := c.withWriterStore(func(db *sqlite.DB) error {
		existing, found, err := db.AccountDeletion(ctx, accountID)
		if err != nil {
			return err
		}
		if found {
			deletion = existing
			return nil
		}
		_, registered, err := db.RegistryAccount(ctx, accountID)
		if err != nil {
			return err
		}
		if !registered && requireKnown {
			return registryFail(api.CoreErrorCodeUnknownAccount, "the registry has no such account")
		}
		deletion = sqlite.AccountDeletion{AccountID: accountID}
		for _, kind := range mailSecretKinds {
			deletion.SecretKinds = append(deletion.SecretKinds, string(kind))
		}
		sources, err := db.MailSources(ctx)
		if err != nil {
			return err
		}
		var source *int64
		fenced := expectedNode == nil
		for _, s := range sources {
			if s.AccountID == accountID {
				generation := s.Generation
				source = &generation
				fenced = fenced || s.Kind == "node_backed" && s.Generation == *expectedNode
			}
		}
		if !fenced {
			// The Node source the switcher decided on moved: nothing is recorded, so no later resume deletes the
			// account unfenced. Once recorded, the deletion holds every source switch (read in their transactions).
			return sqlite.Refuse(sqlite.RefusalGenerationConflict, "the account's mail source changed")
		}
		deletion.SourceGeneration = source
		return db.PutAccountDeletion(ctx, deletion, time.Now())
	})
	if err != nil {
		return api.PurgeAccountMailResult{}, err
	}
	return c.finishAccountDeletion(ctx, deletion, expectedNode)
}

// finishAccountDeletion runs a recorded deletion's remaining steps, each safe to run again: the mail purge (its
// result kept in the deletion's row), the calendar, the secrets, the registry row and source, then the deletion's
// own row and AccountsChanged.
func (c *core) finishAccountDeletion(ctx context.Context, deletion sqlite.AccountDeletion, expectedNode *int64) (api.PurgeAccountMailResult, error) {
	accountID := deletion.AccountID
	purge := api.PurgeAccountMailResult{RemovedMessageIDs: []string{}, PreservedMessageIDs: []string{}, DraftIDs: []string{}, LabelIDs: []string{}}
	if len(deletion.Purge) > 0 && json.Unmarshal(deletion.Purge, &purge) == nil && purge.RemovedMessageIDs != nil {
		// Purged by an earlier run.
	} else {
		op, err := json.Marshal(struct {
			Kind string `json:"kind"`
			sqlite.PurgeAccountMailOp
		}{"PurgeAccountMail", sqlite.PurgeAccountMailOp{AccountID: accountID, ExpectedNodeGeneration: expectedNode}})
		if err != nil {
			return purge, err
		}
		err = c.withWriterStore(func(db *sqlite.DB) error {
			results, err := db.ApplyOps(ctx, sqlite.FamilyJournal, []json.RawMessage{op}, nil)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(results[0], &purge); err != nil {
				return err
			}
			raw, err := json.Marshal(purge)
			if err != nil {
				return err
			}
			deletion.Purge = raw
			if err := db.PutAccountDeletion(ctx, deletion, time.Now()); err != nil {
				return err
			}
			// P7-i1/P7-u3: the purge recorded the calendar's erasure in its transaction; it runs now (and again at
			// the next writer start if it fails), as JournalIntent's purge does.
			c.directCalendarEraseAccount(ctx, db, accountID)
			if seq, err := db.LastChangeSeq(ctx); err == nil && seq > 0 {
				c.emitMailboxChanged(accountID, "", seq)
			}
			return nil
		})
		if err != nil {
			return purge, err
		}
	}
	// P7-e1: the account's calendar goes with it (both groups and their CalDAV passwords), as RemoveAccount's.
	if err := c.directCalendarRemoveAccount(ctx, accountID); err != nil {
		return purge, registryFail(api.CoreErrorCodeHostFailed, "calendar cleanup did not finish; the deletion finishes later")
	}
	if err := c.accounts.DeleteAccountSecrets(ctx, accountID); err != nil {
		return purge, err
	}
	if _, _, err := c.accounts.Remove(ctx, accountID); err != nil {
		return purge, coreErr{api.CoreErrorCodeStoreUnavailable, "the registry row is still there; the deletion finishes later"}
	}
	// Its sync health goes with it, as RemoveAccount's.
	c.forgetSyncHealth(accountID)
	if err := c.withWriterStore(func(db *sqlite.DB) error { return db.FinishAccountDeletion(ctx, accountID) }); err != nil {
		return purge, err
	}
	c.announceAccounts(false, accountID)
	return purge, nil
}

// resumeAccountDeletions finishes, in the background, the deletions a crash or a failed step left at the writer's
// open. A deletion that fails again stays recorded for the next DeleteAccount or open.
func (c *core) resumeAccountDeletions() {
	if c.config.Role != api.CoreRoleWriter {
		return
	}
	var pending []sqlite.AccountDeletion
	if err := c.withWriterStore(func(db *sqlite.DB) error {
		var err error
		pending, err = db.AccountDeletions(c.ctx)
		return err
	}); err != nil || len(pending) == 0 {
		return
	}
	safego.Go("account deletions", c.backgroundFault, func() {
		for _, deletion := range pending {
			if !c.enterWork() {
				return
			}
			_, err := c.finishAccountDeletion(c.ctx, deletion, nil)
			c.inflight.Done()
			if err != nil && c.ctx.Err() == nil {
				c.log(api.LogEventLevelWarning, "account registry: the deletion of "+deletion.AccountID+" is still unfinished: "+err.Error(), "")
			}
		}
	})
}

// MARK: SecretProbe

// SecretPresence is what SecretProbe answered.
type secretPresence string

const (
	secretPresent    secretPresence = "present"
	secretAbsent     secretPresence = "absent"
	secretUnreadable secretPresence = "unreadable"
)

// Probe asks whether a secret is in the vault without moving it. A failed request, or an answer it can't read, is
// unreadable: never absent on a guess (the switcher removes an account that isn't signed in here with its mail).
func (s hostSecrets) Probe(ctx context.Context, ref host.SecretRef) secretPresence {
	wire, err := apiSecretRef(ref)
	if err != nil {
		return secretUnreadable
	}
	response, err := s.c.askHostContext(ctx, api.HostRequest{HostSecretProbe: &api.HostSecretProbe{Ref: wire}})
	if err != nil || response.Result == nil || response.Result.HostSecretProbeResult == nil {
		return secretUnreadable
	}
	switch response.Result.HostSecretProbeResult.State {
	case api.HostSecretProbeResultStatePresent:
		return secretPresent
	case api.HostSecretProbeResultStateAbsent:
		return secretAbsent
	}
	return secretUnreadable
}

// primarySecret is the secret whose presence says an account is signed in here: its IMAP password, or its refresh
// token (Swift MailProviderSignIn.wasSignedInHere).
func primarySecret(authKind string) (host.SecretKind, bool) {
	switch authKind {
	case sqlite.RegistryAuthPassword:
		return host.SecretKindIMAPPassword, true
	case sqlite.RegistryAuthOAuthGoogle:
		return host.SecretKindGoogleRefreshToken, true
	case sqlite.RegistryAuthOAuthMicrosoft:
		return host.SecretKindMicrosoftRefreshToken, true
	}
	return "", false
}

// signInHere is whether this device holds an account's sign-in, for the switcher's release (S1): not signed in only
// from an answer that said so: a row with no server (it was never signed in here), or a probe that found no secret.
func (c *core) signInHere(ctx context.Context, row sqlite.RegistryAccount) (signedIn, definite bool) {
	if !row.HasServers() {
		return false, true
	}
	kind, ok := primarySecret(row.AuthKind)
	if !ok {
		return false, false
	}
	ref, err := host.NewDeviceSecretRef(row.ID, kind)
	if err != nil {
		return false, false
	}
	switch (hostSecrets{c: c}).Probe(ctx, ref) {
	case secretPresent:
		return true, true
	case secretAbsent:
		return false, true
	}
	return false, false
}
