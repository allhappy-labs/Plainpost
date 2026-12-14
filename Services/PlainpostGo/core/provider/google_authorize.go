package provider

import (
	"context"
	"crypto/subtle"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Google authorization lets a trusted client move a Gmail account to the Node
// without handing over its own refresh token. The client runs a PKCE sign-in
// against the Node's Desktop-app OAuth client with an RFC 8252 loopback
// redirect and sends the authorization code; the Node redeems it with its own
// client secret, so the refresh token it seals was issued to the Node and is
// never returned to any client.

const (
	// googleAuthorizationReplayWindow covers an authorization code's lifetime
	// at Google: within it, an exact repeat of a request whose code this Node
	// already redeemed answers from memory, or from the redemption stored with
	// the import's commit, instead of spending the code again.
	googleAuthorizationReplayWindow = 10 * time.Minute
	// maxGoogleAuthorizationReplays bounds the remembered redemptions.
	maxGoogleAuthorizationReplays = 4096
	maxLoopbackRedirectURIBytes   = 2048
)

// GoogleAuthorizationImport is request-local. The importer wipes Code and
// Verifier before it returns; the value never formats or logs.
type GoogleAuthorizationImport struct {
	Logical          identity.LogicalMailboxID
	ExpectedIdentity string
	Code             []byte // wiped by the importer before return
	Verifier         []byte // wiped by the importer before return
	RedirectURI      string
}

type googleAuthorizationReplayKey struct {
	account identity.AccountID
	digest  [32]byte
}

type googleAuthorizationReplay struct {
	state            string
	credentialDigest [32]byte
	expires          time.Time
}

// GoogleAuthorizeConfigured reports whether this Node can redeem Desktop-app
// authorization codes: the client is configured and its confidential secret
// is readable. That is the same client and condition under which the calendar
// Google availability advertises the client ID clients sign in with. The
// secret bytes are wiped.
func (importer *ProviderImport) GoogleAuthorizeConfigured() bool {
	if !importer.GoogleImportConfigured() || importer.desktop.ClientSecretLoader == nil || !validGmailClientID(importer.desktop.ClientID) {
		return false
	}
	secret, err := loadGoogleClientSecret(importer.desktop.ClientSecretLoader)
	wipe(secret)
	return err == nil && len(secret) != 0
}

// ImportGoogleAuthorization redeems a Desktop-app authorization code with the
// Node's own client secret and imports the account exactly like
// ImportGoogleToken: it requires the Gmail mail scope and the expected Gmail
// profile identity, discovers the required mailboxes, seals the Node-issued
// refresh token and commits a Desktop-client session.
//
// Conflicts are settled before the code is redeemed, so a refused request does
// not spend it. A code is redeemable once: an exact repeat of a request whose
// redemption succeeded within the replay window answers the same outcome while
// the credential it sealed is still the account's. Any other repeat reaches
// Google, which refuses the spent code; that, a missing scope or offline grant
// and another identity are all authentication failures ("sign in again").
func (importer *ProviderImport) ImportGoogleAuthorization(ctx context.Context, account identity.AccountID, request GoogleAuthorizationImport) (ImportOutcome, error) {
	defer wipe(request.Code)
	defer wipe(request.Verifier)
	if importer == nil || ctx == nil || account.IsZero() || request.Logical == (identity.LogicalMailboxID{}) || !validImportIdentity(request.ExpectedIdentity) ||
		!validGoogleAuthorizationCode(string(request.Code)) || !validPKCEVerifier(string(request.Verifier)) || !ValidGoogleLoopbackRedirectURI(request.RedirectURI) {
		return ImportOutcome{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	if !importer.GoogleAuthorizeConfigured() {
		return ImportOutcome{}, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	operation, cancel := context.WithTimeout(ctx, providerImportOperationTimeout)
	defer cancel()
	release, err := importer.acquire(operation, account)
	if err != nil {
		return ImportOutcome{}, err
	}
	defer release()

	message := googleAuthorizationReplayMessage(request)
	replayDigest, err := importer.digest(operation, account, message)
	wipe(message)
	if err != nil {
		return ImportOutcome{}, importFailure(operation, err)
	}
	key := googleAuthorizationReplayKey{account: account, digest: replayDigest}
	if outcome, replayed, err := importer.replayGoogleAuthorization(operation, key, request.Logical, request.ExpectedIdentity, ProviderGmail); replayed {
		return outcome, err
	}
	operation = withAuthorizationReplay(operation, replayDigest)
	if _, _, err := importer.admitIdentity(operation, account, request.Logical, request.ExpectedIdentity, ProviderGmail, GmailOAuth); err != nil {
		return ImportOutcome{}, err
	}

	// Go strings are immutable, so these copies and the token request form
	// cannot be wiped; only the request bytes are.
	token, err := importer.google.ExchangeLoopback(operation, string(request.Code), string(request.Verifier), request.RedirectURI)
	if err != nil {
		return ImportOutcome{}, googleCallFailure(ctx, err)
	}
	if token.refreshToken == "" {
		// Without an offline grant the Node could not keep the account.
		return ImportOutcome{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	credential, err := importer.verifyGoogleToken(operation, ctx, token, token.refreshToken, request.ExpectedIdentity)
	if err != nil {
		return ImportOutcome{}, err
	}
	refresh := []byte(credential.RefreshToken)
	message = googleImportDigestMessage(request.ExpectedIdentity, refresh)
	digest, err := importer.digest(operation, account, message)
	wipe(message)
	wipe(refresh)
	if err != nil {
		return ImportOutcome{}, importFailure(operation, err)
	}
	existing, outcome, done, err := importer.admit(operation, account, request.Logical, request.ExpectedIdentity, ProviderGmail, GmailOAuth, digest)
	if err != nil {
		return ImportOutcome{}, err
	}
	if !done {
		if outcome, err = importer.commitGoogleCredential(operation, account, request.Logical, request.ExpectedIdentity, credential, digest, existing); err != nil {
			return ImportOutcome{}, err
		}
	}
	importer.rememberGoogleAuthorization(key, outcome.State, digest)
	return outcome, nil
}

// replayGoogleAuthorization answers an exact repeat of a redeemed request.
// replayed is false when the request is not a remembered redemption.
func (importer *ProviderImport) replayGoogleAuthorization(ctx context.Context, key googleAuthorizationReplayKey, logical identity.LogicalMailboxID, expectedIdentity string, kind ProviderKind) (outcome ImportOutcome, replayed bool, err error) {
	importer.replayMu.Lock()
	entry, found := importer.replays[key]
	if found && !importer.clock().Before(entry.expires) {
		delete(importer.replays, key)
		found = false
	}
	importer.replayMu.Unlock()
	if !found {
		// Not remembered here: a redemption from before a restart is in the repository (NL-2).
		durable, ok := importer.repository.(AuthorizationReplayRepository)
		if !ok {
			return ImportOutcome{}, false, nil
		}
		redeemed, hit, err := durable.LoadAuthorizationReplay(ctx, key.account, key.digest, importer.clock().Add(-googleAuthorizationReplayWindow))
		if err != nil {
			return ImportOutcome{}, true, importFailure(ctx, err)
		}
		if !hit || redeemed.Logical != logical {
			return ImportOutcome{}, false, nil
		}
		entry = googleAuthorizationReplay{state: redeemed.State, credentialDigest: redeemed.CredentialDigest}
	}
	stored, ok, err := importer.repository.LoadProviderImport(ctx, key.account, logical)
	if err != nil {
		return ImportOutcome{}, true, importFailure(ctx, err)
	}
	if !ok || stored.ProviderIdentity != expectedIdentity || stored.ProviderKind != kind || subtle.ConstantTimeCompare(stored.Digest[:], entry.credentialDigest[:]) != 1 {
		// The account was removed or another credential replaced the one this
		// code produced. The code is spent, so the client signs in again.
		importer.replayMu.Lock()
		delete(importer.replays, key)
		importer.replayMu.Unlock()
		return ImportOutcome{}, true, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	return ImportOutcome{State: entry.state, ProviderIdentity: stored.ProviderIdentity, Mailboxes: append([]GoogleDiscoveredMailbox(nil), stored.Mailboxes...)}, true, nil
}

func (importer *ProviderImport) rememberGoogleAuthorization(key googleAuthorizationReplayKey, state string, credentialDigest [32]byte) {
	importer.replayMu.Lock()
	defer importer.replayMu.Unlock()
	now := importer.clock()
	for existing, entry := range importer.replays {
		if !now.Before(entry.expires) {
			delete(importer.replays, existing)
		}
	}
	if len(importer.replays) >= maxGoogleAuthorizationReplays {
		return // a later repeat reaches Google and is "sign in again"
	}
	importer.replays[key] = googleAuthorizationReplay{state: state, credentialDigest: credentialDigest, expires: now.Add(googleAuthorizationReplayWindow)}
}

// googleAuthorizationReplayMessage length-prefixes every request field, so the
// keyed digest names exactly one request and confirms no guessed code.
func googleAuthorizationReplayMessage(request GoogleAuthorizationImport) []byte {
	message := []byte("google-authorize\x00")
	field := func(value []byte) {
		message = binary.BigEndian.AppendUint32(message, uint32(len(value)))
		message = append(message, value...)
	}
	field([]byte(request.ExpectedIdentity))
	field(request.Logical.Bytes())
	field([]byte(request.RedirectURI))
	field(request.Verifier)
	field(request.Code)
	return message
}

// ValidGoogleLoopbackRedirectURI accepts an RFC 8252 loopback redirect:
// exactly http://127.0.0.1:<port>/<path> or http://[::1]:<port>/<path> with a
// canonical decimal port in 1024-65535 and a path of unreserved characters and
// slashes. No other host, scheme, userinfo, query, fragment or escape.
func ValidGoogleLoopbackRedirectURI(uri string) bool {
	if len(uri) > maxLoopbackRedirectURIBytes {
		return false
	}
	var rest string
	switch {
	case strings.HasPrefix(uri, "http://127.0.0.1:"):
		rest = uri[len("http://127.0.0.1:"):]
	case strings.HasPrefix(uri, "http://[::1]:"):
		rest = uri[len("http://[::1]:"):]
	default:
		return false
	}
	port, path, found := strings.Cut(rest, "/")
	if !found || len(port) < 4 || len(port) > 5 || port[0] == '0' {
		return false
	}
	number := 0
	for index := range len(port) {
		if port[index] < '0' || port[index] > '9' {
			return false
		}
		number = number*10 + int(port[index]-'0')
	}
	if number < 1024 || number > 65535 {
		return false
	}
	for index := range len(path) {
		character := path[index]
		if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || strings.IndexByte("-._~/", character) >= 0) {
			return false
		}
	}
	return true
}

// ExchangeLoopback redeems a Desktop-app authorization code. The client ID is
// always the configured one and the confidential secret is loaded at its point
// of use; Google itself checks the code against the verifier and redirect.
func (adapter *googleHTTPAdapter) ExchangeLoopback(ctx context.Context, code, verifier, redirectURI string) (googleToken, error) {
	if adapter == nil || !validGoogleAuthorizationCode(code) || !validPKCEVerifier(verifier) || !ValidGoogleLoopbackRedirectURI(redirectURI) {
		return googleToken{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	return adapter.postToken(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"client_id":     {adapter.clientID},
		"redirect_uri":  {redirectURI},
		"code_verifier": {verifier},
	})
}

const redactedGoogleAuthorizationImport = "provider.GoogleAuthorizationImport{redacted}"

// String, GoString, Format and LogValue return one fixed form, so no fmt verb
// or slog handler can reveal an identity, code, verifier or redirect.
func (GoogleAuthorizationImport) String() string   { return redactedGoogleAuthorizationImport }
func (GoogleAuthorizationImport) GoString() string { return redactedGoogleAuthorizationImport }
func (GoogleAuthorizationImport) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, redactedGoogleAuthorizationImport)
}
func (GoogleAuthorizationImport) LogValue() slog.Value {
	return slog.StringValue(redactedGoogleAuthorizationImport)
}

var (
	_ fmt.Formatter  = GoogleAuthorizationImport{}
	_ slog.LogValuer = GoogleAuthorizationImport{}
)
