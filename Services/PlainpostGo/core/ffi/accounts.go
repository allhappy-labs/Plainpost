package ffi

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/nosigpipe"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The account requests (phase 4 plan decision 12, P4-b): the device's accounts are core/engine/accounts', which a
// writer keeps in its store's core_accounts (CR-3, accounts_registry.go) and loads at open. AddAccount, UpdateAccount
// and DeleteAccount change them (CR-5, accounts_calls.go); RegisterAccount and RemoveAccount stay until the apps move
// to those (CR-6). VerifyIMAP is account setup's
// IMAP check, and SendSMTP, SendGraph and OAuthRefresh with an accountID resolve the account's credentials
// through the SecretStore host port (secretGet/secretPut/secretDelete) instead of carrying them. The
// inline-credential forms of those three stay until the apps switch (P4-f) and go in P4-g.

// newAccounts is a core's account engine: its secrets through the host, its HTTP through the core's provider
// client, and its state changes as AccountState events.
func (c *core) newAccounts() *accounts.Engine {
	allowTest := c.config.AllowTestAnchors != nil && *c.config.AllowTestAnchors
	var registry accounts.Registry
	if c.config.Role == api.CoreRoleWriter {
		registry = storeRegistry{c: c} // CR-3: core_accounts; a reader core keeps its registrations in memory
	}
	clients := map[accounts.AuthKind]accounts.OAuthClient{}
	if configured := c.config.OauthClients; configured != nil {
		// CR-5: the build's clients come with the open config, so an account loaded from the store refreshes at once.
		for kind, client := range map[accounts.AuthKind]*api.OAuthClient{
			accounts.AuthOAuthGoogle: configured.Google, accounts.AuthOAuthMicrosoft: configured.Microsoft} {
			if client != nil {
				clients[kind] = accounts.OAuthClient{ID: client.ClientID, Secret: optionalBytes(client.ClientSecret)}
			}
		}
	}
	return accounts.New(accounts.Deps{
		Registry:     registry,
		OAuthClients: clients,
		Log:          func(message string) { c.log(api.LogEventLevelWarning, message, "") },
		Secrets:      hostSecrets{c: c},
		HTTP:         c.provider.http,
		DialContext:  nosigpipe.Dialer(net.Dialer{Timeout: 30 * time.Second}).DialContext,
		OnState: func(accountID string, state accounts.State, detail string) {
			event := &api.AccountState{AccountID: accountID, State: api.AccountStateState(state)}
			if detail != "" {
				detail = truncate(detail, api.AccountStateDetailMaxLength)
				event.Detail = &detail
			}
			c.emit(api.CoreEvent{AccountState: event})
		},
		// Test builds' fixtures run on 127.0.0.1; a release core sends a bearer token only to its provider.
		AllowAnyOAuthServer: allowTest,
	})
}

// hostSecrets is core/host.SecretStore (and RevisionedSecretStore) over the secretGet, secretPut and
// secretDelete host requests (spec A4): the apps answer them from the credential vault, on the Mac in the
// service. Each waits at most the host timeout, and ends early when the request's context does.
type hostSecrets struct{ c *core }

var secretKinds = map[host.SecretKind]api.SecretKind{
	host.SecretKindIMAPPassword:               api.SecretKindIMAPPassword,
	host.SecretKindSMTPPassword:               api.SecretKindSMTPPassword,
	host.SecretKindGoogleRefreshToken:         api.SecretKindGoogleRefreshToken,
	host.SecretKindMicrosoftRefreshToken:      api.SecretKindMicrosoftRefreshToken,
	host.SecretKindCalendarPassword:           api.SecretKindCalendarPassword,
	host.SecretKindGoogleCalendarRefreshToken: api.SecretKindGoogleCalendarRefreshToken,
}

func apiSecretRef(ref host.SecretRef) (api.SecretRef, error) {
	kind, ok := secretKinds[ref.Kind()]
	if !ref.IsDevice() || !ok {
		return api.SecretRef{}, host.ErrSecretInvalid
	}
	out := api.SecretRef{AccountID: ref.DeviceAccount(), Kind: kind}
	if scope := ref.Calendar(); scope != "" {
		connection := string(scope)
		out.CalendarConnectionID = &connection
	}
	return out, nil
}

func hostSecretRef(ref api.SecretRef) (host.SecretRef, error) {
	for kind, value := range secretKinds {
		if value == ref.Kind {
			if kind == host.SecretKindCalendarPassword {
				if ref.CalendarConnectionID == nil {
					return host.SecretRef{}, host.ErrSecretInvalid
				}
				return host.NewDeviceCalendarSecretRef(ref.AccountID, host.CalendarScope(*ref.CalendarConnectionID), kind)
			}
			if ref.CalendarConnectionID != nil {
				return host.SecretRef{}, host.ErrSecretInvalid
			}
			return host.NewDeviceSecretRef(ref.AccountID, kind)
		}
	}
	return host.SecretRef{}, host.ErrSecretInvalid
}

func (s hostSecrets) GetRevision(ctx context.Context, ref host.SecretRef) ([]byte, uint64, error) {
	wire, err := apiSecretRef(ref)
	if err != nil {
		return nil, 0, err
	}
	response, err := s.c.askHostContext(ctx, api.HostRequest{HostSecretGet: &api.HostSecretGet{Ref: wire}})
	if err != nil {
		return nil, 0, err
	}
	var answer *api.HostSecretGetResult
	if response.Result != nil {
		answer = response.Result.HostSecretGetResult
	}
	if answer == nil {
		return nil, 0, coreErr{api.CoreErrorCodeHostFailed, "the host answered SecretGet without a SecretGetResult"}
	}
	if !answer.Found {
		return nil, 0, host.ErrSecretNotFound
	}
	if answer.Value == nil || answer.Revision == nil {
		return nil, 0, coreErr{api.CoreErrorCodeHostFailed, "the host's SecretGetResult found a secret without its value or revision"}
	}
	return []byte(*answer.Value), uint64(*answer.Revision), nil
}

func (s hostSecrets) Get(ctx context.Context, ref host.SecretRef) ([]byte, error) {
	value, _, err := s.GetRevision(ctx, ref)
	return value, err
}

func (s hostSecrets) put(ctx context.Context, ref host.SecretRef, value []byte, revision *int64) error {
	wire, err := apiSecretRef(ref)
	if err != nil {
		return err
	}
	if len(value) == 0 || len([]rune(string(value))) > api.HostSecretPutValueMaxLength {
		return host.ErrSecretInvalid
	}
	response, err := s.c.askHostContext(ctx, api.HostRequest{HostSecretPut: &api.HostSecretPut{Ref: wire, Value: string(value), Revision: revision}})
	if err != nil {
		return err
	}
	var answer *api.HostSecretPutResult
	if response.Result != nil {
		answer = response.Result.HostSecretPutResult
	}
	if answer == nil {
		return coreErr{api.CoreErrorCodeHostFailed, "the host answered SecretPut without a SecretPutResult"}
	}
	if !answer.Written {
		return host.ErrSecretConflict
	}
	return nil
}

func (s hostSecrets) Put(ctx context.Context, ref host.SecretRef, value []byte) error {
	return s.put(ctx, ref, value, nil)
}

func (s hostSecrets) PutIfRevision(ctx context.Context, ref host.SecretRef, value []byte, revision uint64) error {
	if revision > api.HostSecretPutRevisionMaximum {
		return host.ErrSecretConflict
	}
	wire := int64(revision)
	return s.put(ctx, ref, value, &wire)
}

func (s hostSecrets) Delete(ctx context.Context, ref host.SecretRef) error {
	wire, err := apiSecretRef(ref)
	if err != nil {
		return err
	}
	response, err := s.c.askHostContext(ctx, api.HostRequest{HostSecretDelete: &api.HostSecretDelete{Ref: wire}})
	if err != nil {
		return err
	}
	if response.Result == nil || response.Result.HostSecretDeleteResult == nil {
		return coreErr{api.CoreErrorCodeHostFailed, "the host answered SecretDelete without a SecretDeleteResult"}
	}
	return nil
}

// registerAccount answers RegisterAccount.
func (c *core) registerAccount(r api.RegisterAccount) api.ResponseEnvelope {
	account := accounts.Account{
		ID: r.AccountID, Email: r.Email, Username: r.Username, Auth: accounts.AuthKind(r.AuthKind),
		IMAP: accounts.Endpoint{Host: r.Servers.IMAP.Host, Port: uint16(r.Servers.IMAP.Port), Security: string(r.Servers.IMAP.Security)},
		SMTP: accounts.Endpoint{Host: r.Servers.SMTP.Host, Port: uint16(r.Servers.SMTP.Port), Security: string(r.Servers.SMTP.Security)},
	}
	for _, slot := range []struct {
		wire *api.SecretRef
		into *host.SecretRef
	}{{r.SecretRefs.IMAPPassword, &account.IMAPPassword}, {r.SecretRefs.SMTPPassword, &account.SMTPPassword}, {r.SecretRefs.RefreshToken, &account.RefreshToken}} {
		if slot.wire == nil {
			continue
		}
		ref, err := hostSecretRef(*slot.wire)
		if err != nil {
			return errorResponse(api.CoreErrorCodeInvalidRequest, "a secretRef names no device secret")
		}
		*slot.into = ref
	}
	if r.OauthClient != nil {
		account.ClientID = r.OauthClient.ClientID
		account.ClientSecret = optionalBytes(r.OauthClient.ClientSecret)
	}
	if err := c.accounts.Register(account); err != nil {
		if !errors.Is(err, accounts.ErrInvalidAccount) && !errors.Is(err, sqlite.ErrInvalidRegistryAccount) {
			// The registry didn't take it (CR-3): the store is closed or being swapped; the host retries.
			return errorResponse(api.CoreErrorCodeStoreUnavailable, "RegisterAccount: "+err.Error())
		}
		return errorResponse(api.CoreErrorCodeInvalidRequest, "RegisterAccount: "+err.Error()+" (secretRefs must fit authKind and name this account; OAuth needs oauthClient or Config.oauthClients and, in a release build, its provider's servers)")
	}
	if runner := c.jobs.runner.Load(); runner != nil {
		runner.AccountRegistered(r.AccountID) // a send that came due before the registration runs now
	}
	return okResponse(api.Result{Accepted: &api.Accepted{}})
}

// removeNodeBackedRefusal answers RemoveAccount for an account the switcher holds as Node-backed.
var removeNodeBackedRefusal = errorResponse(api.CoreErrorCodeStoreRefused,
	"RemoveAccount: the account is Node-backed; DeleteAccount deletes it, a release returns it to Direct")

// removeAccount answers RemoveAccount; deleteSecrets waits on the host, so it is submit only.
func (c *core) removeAccount(ctx context.Context, r api.RemoveAccount, submitted bool) api.ResponseEnvelope {
	deleteSecrets := r.DeleteSecrets != nil && *r.DeleteSecrets
	if deleteSecrets && !submitted {
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, "RemoveAccount with deleteSecrets waits on the host: submit only")
	}
	// CR-6's guard: a Node-backed account keeps its registry row (and its secrets) until its deletion is recorded;
	// the release reads a missing row as not signed in here and deletes the account with its mail.
	if c.config.Role == api.CoreRoleWriter {
		var nodeBacked bool
		if err := c.withWriterStore(func(db *sqlite.DB) error {
			sources, err := db.MailSources(ctx)
			for _, source := range sources {
				nodeBacked = nodeBacked || source.AccountID == r.AccountID && source.Kind == "node_backed"
			}
			return err
		}); err != nil {
			return errorResponse(api.CoreErrorCodeStoreUnavailable, "RemoveAccount: "+err.Error())
		}
		if nodeBacked {
			return removeNodeBackedRefusal
		}
	}
	if deleteSecrets {
		// P7-e1: a deleted account's calendar goes with it (both of core-calendar.sqlite's groups and its CalDAV
		// passwords); the Google grant is mail's to revoke.
		if err := c.directCalendarRemoveAccount(ctx, r.AccountID); err != nil {
			return errorResponse(api.CoreErrorCodeHostFailed, "RemoveAccount: calendar cleanup did not finish; retry removal")
		}
	}
	if deleteSecrets {
		// The secrets go before the registry entry, from refs derived from the ID: a failed delete leaves the
		// account registered, and the host's retry (or a removal after the entry is gone) still deletes them, so a
		// removal that answers Accepted never leaves credentials behind (ENG-2).
		if err := c.accounts.DeleteAccountSecrets(ctx, r.AccountID); err != nil {
			return accountErrorResponse(err)
		}
	}
	if _, _, err := c.accounts.Remove(ctx, r.AccountID); err != nil {
		if errors.Is(err, sqlite.ErrNodeBackedRegistryAccount) {
			return removeNodeBackedRefusal
		}
		// The registry row is still there (CR-3): the account stays registered, so the next open doesn't bring
		// back an account the host believes removed; the host retries.
		return errorResponse(api.CoreErrorCodeStoreUnavailable, "RemoveAccount: "+err.Error())
	}
	// Its sync health goes with it: removed, or moved to its Sync Node (the host forgets an account it no longer syncs
	// itself).
	c.forgetSyncHealth(r.AccountID)
	return okResponse(api.Result{Accepted: &api.Accepted{}})
}

// verifyIMAP answers VerifyIMAP: a registered account's check, or setup's inline one.
func (c *core) verifyIMAP(ctx context.Context, r api.VerifyIMAP) api.ResponseEnvelope {
	anchors, response := c.testAnchors(r.TrustAnchorsDER)
	if response != nil {
		return *response
	}
	options := accounts.VerifyOptions{TrustAnchorsDER: anchors}
	var (
		result accounts.VerifyResult
		err    error
	)
	switch {
	case r.AccountID != nil && r.Endpoint == nil && r.Auth == nil:
		result, err = c.accounts.VerifyAccount(ctx, *r.AccountID, options)
	case r.AccountID == nil && r.Endpoint != nil && r.Auth != nil:
		endpoint := accounts.Endpoint{Host: r.Endpoint.Host, Port: uint16(r.Endpoint.Port), Security: string(r.Endpoint.Security)}
		var username, secret string
		xoauth2 := false
		switch {
		case r.Auth.SubmitAuthPlain != nil:
			username, secret = r.Auth.SubmitAuthPlain.Username, r.Auth.SubmitAuthPlain.Password
		case r.Auth.SubmitAuthXOAuth2 != nil:
			username, secret, xoauth2 = r.Auth.SubmitAuthXOAuth2.Username, r.Auth.SubmitAuthXOAuth2.AccessToken, true
		default:
			return errorResponse(api.CoreErrorCodeInvalidRequest, "auth names no mechanism")
		}
		got, f := accounts.VerifyIMAP(ctx, endpoint, username, secret, xoauth2, c.accountsDial(), options)
		if f != nil {
			return providerFailureResponse(f)
		}
		result = got
	default:
		return errorResponse(api.CoreErrorCodeInvalidRequest, "VerifyIMAP names either accountID or endpoint and auth")
	}
	if err != nil {
		return accountErrorResponse(err)
	}
	answer := &api.VerifyIMAPResult{MailboxCount: int64(result.MailboxCount)}
	if result.BaselineUID > 0 {
		uid := int64(result.BaselineUID)
		answer.BaselineUID = &uid
	}
	return okResponse(api.Result{VerifyIMAPResult: answer})
}

func (c *core) accountsDial() func(context.Context, string, string) (net.Conn, error) {
	if c.provider.dial != nil {
		return c.provider.dial
	}
	return nosigpipe.Dialer(net.Dialer{Timeout: 30 * time.Second}).DialContext
}

// testAnchors decodes a request's trust anchors; they need Config.allowTestAnchors.
func (c *core) testAnchors(encoded []string) ([][]byte, *api.ResponseEnvelope) {
	anchors := make([][]byte, 0, len(encoded))
	for _, value := range encoded {
		der, err := base64.StdEncoding.DecodeString(value)
		if err != nil || len(der) == 0 {
			response := errorResponse(api.CoreErrorCodeInvalidRequest, "a trust anchor isn't base64 DER")
			return nil, &response
		}
		anchors = append(anchors, der)
	}
	if len(anchors) > 0 && (c.config.AllowTestAnchors == nil || !*c.config.AllowTestAnchors) {
		response := errorResponse(api.CoreErrorCodeForbidden, "trustAnchorsDER needs Config.allowTestAnchors (test builds only)")
		return nil, &response
	}
	return anchors, nil
}

// sendAccountSMTP is SendSMTP with accountID: the account send (Graph first for Microsoft OAuth).
func (c *core) sendAccountSMTP(ctx context.Context, r api.SendSMTP) api.ResponseEnvelope {
	anchors, response := c.testAnchors(r.TrustAnchorsDER)
	if response != nil {
		return *response
	}
	message, err := c.messageBytes(r.Message)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
	}
	defer clear(message)
	options := accounts.SendOptions{SMTPUTF8Required: r.SMTPUTF8Required != nil && *r.SMTPUTF8Required, TrustAnchorsDER: anchors}
	if t := r.Timeouts; t != nil {
		if t.CommandSeconds != nil {
			options.CommandTimeout = time.Duration(*t.CommandSeconds) * time.Second
		}
		if t.FinalReplySeconds != nil {
			options.FinalReplyTimeout = time.Duration(*t.FinalReplySeconds) * time.Second
		}
	}
	result, err := c.accounts.Send(ctx, *r.AccountID, r.Envelope.From, r.Envelope.To, message, options)
	if err != nil {
		return accountErrorResponse(err)
	}
	via := api.SendSMTPResultDeliveredViaSMTP
	if result.ViaGraph {
		via = api.SendSMTPResultDeliveredViaGraph
	}
	return okResponse(api.Result{SendSMTPResult: &api.SendSMTPResult{
		FinalReply: truncate(result.FinalReply, api.SendSMTPResultFinalReplyMaxLength), SMTPUTF8: result.SMTPUTF8, DeliveredVia: &via,
	}})
}

// sendAccountGraph is SendGraph with accountID.
func (c *core) sendAccountGraph(ctx context.Context, r api.SendGraph) api.ResponseEnvelope {
	message, err := c.messageBytes(r.Message)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
	}
	defer clear(message)
	result, err := c.accounts.SendGraph(ctx, *r.AccountID, message)
	if err != nil {
		return accountErrorResponse(err)
	}
	return graphResultResponse(result)
}

// refreshAccount is OAuthRefresh with accountID.
func (c *core) refreshAccount(ctx context.Context, r api.OAuthRefresh) api.ResponseEnvelope {
	graph := r.Resource != nil && *r.Resource == api.MicrosoftResourceGraph
	tokens, err := c.accounts.Refresh(ctx, *r.AccountID, provider.OAuthProvider(r.Provider), graph)
	if err != nil {
		return accountErrorResponse(err)
	}
	return tokensResponse(tokens, nil)
}

// accountErrorResponse maps the account engine's errors onto core-api-v1 errors.
func accountErrorResponse(err error) api.ResponseEnvelope {
	var refused *accounts.ProviderError
	var known coreErr
	switch {
	case errors.As(err, &refused):
		return providerFailureResponse(refused.Failure)
	case errors.Is(err, accounts.ErrNoOAuthClient):
		return errorResponse(api.CoreErrorCodeCredentialUnavailable, err.Error())
	case errors.Is(err, accounts.ErrUnknownAccount):
		return errorResponse(api.CoreErrorCodeUnknownAccount, err.Error())
	case errors.Is(err, accounts.ErrWrongAuth), errors.Is(err, accounts.ErrInvalidAccount):
		return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
	case errors.Is(err, host.ErrSecretNotFound):
		return errorResponse(api.CoreErrorCodeCredentialUnavailable, err.Error())
	case errors.As(err, &known):
		return errorResponse(known.code, fmt.Sprintf("%s (%s)", known.message, "the credential vault"))
	}
	return errorResponse(api.CoreErrorCodeInternal, err.Error())
}
