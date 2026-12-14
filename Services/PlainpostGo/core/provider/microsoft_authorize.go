package provider

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/policy/folders"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Microsoft authorization moves an Outlook.com or Microsoft 365 account to the
// Node. The app runs a PKCE sign-in against the Node's own Microsoft client and
// sends the code; the Node redeems it, so tokens and any client secret never
// touch a device. The mailbox identity comes from the app, and two things prove
// it: Graph /me names the signed-in account, and XOAUTH2 names that address, so
// Exchange refuses a token of another user.

// MicrosoftConsentScopes is what a client asks consent for, sorted (the wire
// compares it exactly): the two Graph scopes (Graph send and identity), the two
// mailbox scopes, and offline_access so that the Node gets a refresh token. One
// consent covers both resources; each token call then names one resource only.
func MicrosoftConsentScopes() []string {
	return []string{microsoftGraphMailSendScope, microsoftGraphUserReadScope, microsoftIMAPScope, microsoftSMTPScope, "offline_access"}
}

const microsoftLoopbackPath = "/oauth/mail/microsoft"

// MicrosoftAuthorizationImport is request-local. The importer wipes Code and
// Verifier before it returns; the value never formats or logs.
type MicrosoftAuthorizationImport struct {
	Logical          identity.LogicalMailboxID
	ExpectedIdentity string
	Code             []byte // wiped by the importer before return
	Verifier         []byte // wiped by the importer before return
	RedirectURI      string
	// Policy is the tenant's credential policy (CheckCredentialSubject): the
	// zero value lets the signed-in account open only its own mailbox.
	Policy CredentialPolicy
}

// ValidMicrosoftRedirectURI accepts exactly the two forms the Node's app
// registration lists: the Mac's loopback http://127.0.0.1:<port>/oauth/mail/microsoft
// and the iPhone's msauth.<bundle id>://auth, the form Microsoft documents for
// iOS: the scheme in lower case, at most 128 characters, host auth, no path.
func ValidMicrosoftRedirectURI(uri string) bool {
	if strings.HasPrefix(uri, "http:") {
		return strings.HasPrefix(uri, "http://127.0.0.1:") && strings.HasSuffix(uri, microsoftLoopbackPath) && ValidGoogleLoopbackRedirectURI(uri) &&
			strings.Count(uri, "/") == 5
	}
	scheme, found := strings.CutSuffix(uri, "://auth")
	if !found || len(scheme) > 128 {
		return false
	}
	bundle, found := strings.CutPrefix(scheme, "msauth.")
	if !found || bundle == "" {
		return false
	}
	for index := range len(bundle) {
		character := bundle[index]
		letter := character >= 'a' && character <= 'z'
		if !letter && (index == 0 || !(character >= '0' && character <= '9' || strings.IndexByte("+.-", character) >= 0)) {
			return false
		}
	}
	return true
}

// MicrosoftAuthorizeConfigured reports whether this Node can redeem Microsoft
// codes: its client is configured and, when it has a secret, the secret reads.
// The secret bytes are wiped.
func (importer *ProviderImport) MicrosoftAuthorizeConfigured() bool {
	if importer == nil || importer.microsoft == nil {
		return false
	}
	secret, err := loadGoogleClientSecret(importer.microsoftConfig.ClientSecretLoader)
	wipe(secret)
	return err == nil
}

// MicrosoftClientID is the client a client signs in against, or "".
func (importer *ProviderImport) MicrosoftClientID() string {
	if !importer.MicrosoftAuthorizeConfigured() {
		return ""
	}
	return importer.microsoftConfig.ClientID
}

// ImportMicrosoftAuthorization redeems the code with the Node's client, proves
// the identity (Graph /me), the IMAP login and the sending path (Graph
// Mail.Send, else the SMTP login), and only then seals the credential and
// commits a generic account with the Microsoft profile. Conflicts are settled
// before the code is spent. A login Exchange refuses right after a fresh sign-in
// means the user signed in as someone other than the address expected.
func (importer *ProviderImport) ImportMicrosoftAuthorization(ctx context.Context, account identity.AccountID, request MicrosoftAuthorizationImport) (ImportOutcome, error) {
	defer wipe(request.Code)
	defer wipe(request.Verifier)
	if importer == nil || ctx == nil || account.IsZero() || request.Logical == (identity.LogicalMailboxID{}) || !validImportIdentity(request.ExpectedIdentity) ||
		!validGoogleAuthorizationCode(string(request.Code)) || !validPKCEVerifier(string(request.Verifier)) || !ValidMicrosoftRedirectURI(request.RedirectURI) {
		return ImportOutcome{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	if !importer.MicrosoftAuthorizeConfigured() {
		return ImportOutcome{}, NewError(TagUnavailable, RetryNever, 0, nil)
	}
	operation, cancel := context.WithTimeout(ctx, providerImportOperationTimeout)
	defer cancel()
	release, err := importer.acquire(operation, account)
	if err != nil {
		return ImportOutcome{}, err
	}
	defer release()

	message := microsoftAuthorizationReplayMessage(request)
	replayDigest, err := importer.digest(operation, account, message)
	wipe(message)
	if err != nil {
		return ImportOutcome{}, importFailure(operation, err)
	}
	key := googleAuthorizationReplayKey{account: account, digest: replayDigest}
	if outcome, replayed, err := importer.replayGoogleAuthorization(operation, key, request.Logical, request.ExpectedIdentity, ProviderGeneric); replayed {
		return outcome, err
	}
	operation = withAuthorizationReplay(operation, replayDigest)
	if stored, found, err := importer.admitIdentity(operation, account, request.Logical, request.ExpectedIdentity, ProviderGeneric, GmailOAuth); err != nil {
		return ImportOutcome{}, err
	} else if found && !stored.Session.usesMicrosoftOAuth() {
		return ImportOutcome{}, NewError(TagConflict, RetryNever, 0, nil).withDetail(DetailSignInMismatch)
	}

	// Go strings are immutable, so these copies and the token form cannot be
	// wiped; only the request bytes are.
	token, err := importer.microsoft.Exchange(operation, string(request.Code), string(request.Verifier), request.RedirectURI)
	if err != nil {
		return ImportOutcome{}, googleCallFailure(ctx, err)
	}
	if token.refreshToken == "" {
		// Without an offline grant the Node could not keep the account.
		return ImportOutcome{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	credential, err := verifiedMicrosoftCredential(token, token.refreshToken, time.Now)
	if err != nil {
		return ImportOutcome{}, err
	}
	credential, graphSends, err := importer.verifyMicrosoftGraphIdentity(operation, ctx, credential, request.ExpectedIdentity, request.Policy)
	if err != nil {
		return ImportOutcome{}, err
	}
	refresh := []byte(credential.RefreshToken)
	message = microsoftImportDigestMessage(request.ExpectedIdentity, refresh)
	digest, err := importer.digest(operation, account, message)
	wipe(message)
	wipe(refresh)
	if err != nil {
		return ImportOutcome{}, importFailure(operation, err)
	}
	existing, outcome, done, err := importer.admit(operation, account, request.Logical, request.ExpectedIdentity, ProviderGeneric, GmailOAuth, digest)
	if err != nil {
		return ImportOutcome{}, err
	}
	if !done {
		if outcome, err = importer.commitMicrosoftCredential(operation, account, request.Logical, request.ExpectedIdentity, credential, digest, existing, graphSends); err != nil {
			return ImportOutcome{}, err
		}
	}
	importer.rememberGoogleAuthorization(key, outcome.State, digest)
	return outcome, nil
}

// verifyMicrosoftGraphIdentity asks for a Graph token with the fresh refresh
// token and reads /me: who signed in becomes the credential's subject, the
// expected address its mailbox, and the subject policy decides whether the
// subject may open it (CheckCredentialSubject: the same address,
// case-insensitively, unless policy allows a shared mailbox). That closes the
// delegated or shared mailbox a login of another user could otherwise reach.
// The returned credential carries any refresh token Microsoft rotated in that
// call; nothing is stored yet, so it simply replaces the redeemed one.
// graphSends reports a Graph grant with Mail.Send for the subject's own
// mailbox: sending is then proven without an SMTP login. A shared mailbox
// never sends through Graph /me/sendMail, which sends as the subject.
func (importer *ProviderImport) verifyMicrosoftGraphIdentity(operation, caller context.Context, credential oauthCredential, expected string, policy CredentialPolicy) (oauthCredential, bool, error) {
	token, err := importer.microsoft.Graph(operation, credential.RefreshToken)
	if err != nil {
		return oauthCredential{}, false, googleCallFailure(caller, err)
	}
	if token.refreshToken != "" {
		if !validToken(token.refreshToken) {
			return oauthCredential{}, false, NewError(TagAuthentication, RetryNever, 0, nil)
		}
		credential.RefreshToken = token.refreshToken
	}
	graph, err := verifiedMicrosoftGraphToken(token, time.Now)
	if err != nil {
		return oauthCredential{}, false, err
	}
	if !graph.userRead {
		// Consent always asks for User.Read; without it nobody can be proven.
		return oauthCredential{}, false, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	subject, err := microsoftGraphIdentity(operation, importer.microsoft.adapter.client, graph.accessToken)
	if err != nil {
		return oauthCredential{}, false, googleCallFailure(caller, err)
	}
	shared, err := CheckCredentialSubject(policy, CredentialProviderMicrosoft, GrantDelegated, subject.Address, expected)
	if err != nil {
		return oauthCredential{}, false, err
	}
	credential.Subject, credential.Mailbox, credential.Grant = subject, expected, GrantDelegated
	// Sending is proved only by a grant that names Mail.Send; otherwise the
	// caller proves it over SMTP, as the apps do.
	return credential, !shared && graph.mailSend && graph.scopeNamed, nil
}

func (importer *ProviderImport) commitMicrosoftCredential(operation context.Context, account identity.AccountID, logical identity.LogicalMailboxID, providerIdentity string, credential oauthCredential, digest [32]byte, existing, graphSends bool) (ImportOutcome, error) {
	document, err := marshalMicrosoftCredential(credential)
	if err != nil {
		return ImportOutcome{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	defer wipe(document)
	profile := MicrosoftGenericProfile(providerIdentity, "", "")
	config := SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: providerIdentity, SMTPUsername: providerIdentity, Generic: &profile}
	catalog, err := importer.discoverGeneric(operation, copySessionConfig(config), document)
	if err != nil {
		if errors.Is(err, ErrAuthentication) && operation.Err() == nil {
			return ImportOutcome{}, NewError(TagConflict, RetryNever, 0, nil).withDetail(DetailSignInMismatch)
		}
		return ImportOutcome{}, importDiscoveryFailure(operation, err)
	}
	selected, err := selectGoogleImportCatalog(microsoftRolesFromNames(catalog))
	if err != nil {
		return ImportOutcome{}, err
	}
	for _, mailbox := range selected.Mailboxes {
		switch mailbox.SpecialUse {
		case SpecialUseSent:
			profile.Overrides.SentID = mailbox.ID
		case SpecialUseTrash:
			profile.Overrides.TrashID = mailbox.ID
		}
	}
	if !graphSends {
		// Graph cannot send for this account, so SMTP must: prove it. With
		// Mail.Send the probe is skipped, so an account whose SMTP AUTH is off
		// still moves.
		if err := probeMicrosoftSMTP(operation, config, credential.AccessToken); err != nil {
			return ImportOutcome{}, importSMTPProbeFailure(operation, err)
		}
	}
	if err := ValidateSessionConfig(config); err != nil {
		return ImportOutcome{}, NewError(TagInvalid, RetryNever, 0, nil)
	}
	record := ProviderImportRecord{Account: account, Logical: logical, ProviderIdentity: providerIdentity, ProviderKind: ProviderGeneric, Digest: digest, Session: copySessionConfig(config), Catalog: selected,
		Credential: CredentialMetadata{Provider: CredentialProviderMicrosoft, Subject: credential.Subject, Grant: credential.Grant}}
	return importer.commit(operation, record, existing, host.SecretKindProviderOAuthCredential, document)
}

// probeMicrosoftSMTP signs in to SMTP with the fresh token, then QUITs. No
// message is sent.
func probeMicrosoftSMTP(ctx context.Context, config SessionConfig, accessToken string) error {
	endpoint := profileFor(config).SMTP
	_, err := smtpwire.Probe(ctx, smtpwire.Endpoint{Host: endpoint.Host, Port: endpoint.Port}, config.SMTPUsername, accessToken, true, smtpwire.Options{
		DialContext: runtimeDialContext, TLSConfig: providerTLSConfig, Security: nodeSMTPSecurity(endpoint.Security),
	})
	return err
}

// microsoftRolesFromNames reads Exchange's own folder names for the roles no
// mailbox is flagged with (folders.MicrosoftRolesFromNames).
func microsoftRolesFromNames(catalog MailboxCatalog) MailboxCatalog {
	return MailboxCatalog{Mailboxes: folders.MicrosoftRolesFromNames(catalog.Mailboxes)}
}

func microsoftImportDigestMessage(providerIdentity string, refreshToken []byte) []byte {
	message := make([]byte, 0, len("microsoft")+len(providerIdentity)+len(refreshToken)+2)
	return append(append(append(append(append(message, "microsoft"...), 0), providerIdentity...), 0), refreshToken...)
}

// microsoftAuthorizationReplayMessage length-prefixes every request field, so
// the keyed digest names exactly one request and confirms no guessed code.
func microsoftAuthorizationReplayMessage(request MicrosoftAuthorizationImport) []byte {
	message := []byte("microsoft-authorize\x00")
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

const redactedMicrosoftAuthorizationImport = "provider.MicrosoftAuthorizationImport{redacted}"

// String, GoString, Format and LogValue return one fixed form, so no fmt verb
// or slog handler can reveal an identity, code, verifier or redirect.
func (MicrosoftAuthorizationImport) String() string   { return redactedMicrosoftAuthorizationImport }
func (MicrosoftAuthorizationImport) GoString() string { return redactedMicrosoftAuthorizationImport }
func (MicrosoftAuthorizationImport) Format(state fmt.State, _ rune) {
	_, _ = io.WriteString(state, redactedMicrosoftAuthorizationImport)
}
func (MicrosoftAuthorizationImport) LogValue() slog.Value {
	return slog.StringValue(redactedMicrosoftAuthorizationImport)
}

var (
	_ fmt.Formatter  = MicrosoftAuthorizationImport{}
	_ slog.LogValuer = MicrosoftAuthorizationImport{}
)
