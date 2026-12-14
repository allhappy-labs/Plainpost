package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	netmail "net/mail"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Google scopes a Gmail credential may hold (Protocol/oauth-v1,
// credential-v1): the full mail scope IMAP and SMTP need, and the two narrow
// calendar scopes the account's calendar runs on (the Node's own Google
// Calendar asks for the same two; never auth/calendar). The Swift twins are
// GoogleOAuthScopes in Sources/PlainpostAccounts/GoogleOAuth.swift.
const (
	gmailMailScope            = "https://mail.google.com/"
	googleCalendarListScope   = "https://www.googleapis.com/auth/calendar.calendarlist.readonly"
	googleCalendarEventsScope = "https://www.googleapis.com/auth/calendar.events"
)

// gmailCredentialScopes is every scope a Gmail credential may hold, sorted.
var gmailCredentialScopes = []string{gmailMailScope, googleCalendarListScope, googleCalendarEventsScope}

// validGmailCredentialScopes reports whether scopes is a Gmail credential's
// scope list: sorted, unique, each a known Google scope, the mail scope among
// them. A credential holding calendar scopes is still the mail account's.
func validGmailCredentialScopes(scopes []string) bool {
	if len(scopes) == 0 || len(scopes) > len(gmailCredentialScopes) || !slices.Contains(scopes, gmailMailScope) {
		return false
	}
	for i, scope := range scopes {
		if !slices.Contains(gmailCredentialScopes, scope) || (i > 0 && scopes[i-1] >= scope) {
			return false
		}
	}
	return true
}

// oauthCredential is one provider's token set, Google's or Microsoft's. Which
// one is fixed by the session config, and each parser refuses the other's
// document. It is deliberately package-private: callers exchange only the
// mailbox-scoped Task 3 secret document, never OAuth token mechanics.
type oauthCredential struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    time.Time
	// Scopes are a Gmail credential's granted scopes, as read; a refresh keeps
	// them, so it never drops the calendar scopes. Nil writes the mail scope
	// alone (a new Node credential). Microsoft credentials leave it nil: their
	// two scopes are fixed.
	Scopes []string
	// Subject, Mailbox and Grant are a Microsoft credential's (document v2,
	// Protocol/oauth-v1 credential-v2): who signed in, the mailbox the
	// credential opens, and how access was granted. A refresh keeps them. A
	// Gmail credential (v1) leaves them zero: Gmail mail signs in with an app
	// password (issue #50), so no Gmail document gains a subject.
	Subject CredentialSubject
	Mailbox string
	Grant   CredentialGrant
}

// CredentialSubject is who signed in to a delegated credential: the issuer
// (microsoft), the issuer's stable ID for the person (the Graph user ID: the
// object ID of a work account, the account ID of a personal one) and the
// address they signed in as. Team-foundations design §2.6.
type CredentialSubject struct {
	Issuer  string `json:"issuer"`
	ID      string `json:"id"`
	Address string `json:"address"`
}

// CredentialGrant is how a credential was granted (design §2.6).
type CredentialGrant string

const (
	// GrantDelegated: the subject signed in and consented; the credential
	// acts as them.
	GrantDelegated CredentialGrant = "delegated"
	// GrantAdminConsented: app-only access an organisation's admin consented
	// to. Reserved in the model and not built (Q5 b): it needs a confidential
	// client. Every reader refuses it.
	GrantAdminConsented CredentialGrant = "admin_consented"
	// GrantPassword: an app or IMAP password, stored as a password secret, never
	// as an OAuth document. Its subject is the mailbox.
	GrantPassword CredentialGrant = "password"
)

// CredentialProvider names a mailbox credential's provider for the subject
// policy and the credential metadata row: a Gmail account (OAuth or app
// password), a Microsoft account (OAuth) or a generic IMAP account (password).
type CredentialProvider string

const (
	CredentialProviderGmail     CredentialProvider = "gmail"
	CredentialProviderMicrosoft CredentialProvider = "microsoft"
	CredentialProviderIMAP      CredentialProvider = "imap"
)

// SharedMailboxCapability is shared_mailbox.v1 (design §2.6, Q5 a): a team
// tenant lets a member's delegated Microsoft grant open a shared mailbox they
// hold Full Access to. No Node turns it on yet: a Node learns its tenant's
// audience from Sync Control in a later slice.
const SharedMailboxCapability = "shared_mailbox.v1"

// CredentialPolicy is what a tenant lets a credential open. The zero value is
// every tenant's today: a credential opens only its subject's own mailbox.
type CredentialPolicy struct {
	// SharedMailbox is SharedMailboxCapability.
	SharedMailbox bool
}

// CheckCredentialSubject is the one subject policy check
// (Protocol/oauth-v1, credential-subject-v1): a credential whose subject
// signed in as subjectAddress may open mailbox when the two are the same
// address (case-insensitively), or, under policy.SharedMailbox, when it is a
// delegated Microsoft grant (Full Access). shared reports an allowed
// credential that opens another mailbox: it never sends through Graph
// /me/sendMail, which sends as the subject. A grant the provider never uses,
// and admin_consented (reserved, not built), are invalid; another subject is
// a sign-in mismatch.
func CheckCredentialSubject(policy CredentialPolicy, provider CredentialProvider, grant CredentialGrant, subjectAddress, mailbox string) (shared bool, err error) {
	switch {
	case grant == GrantDelegated && (provider == CredentialProviderMicrosoft || provider == CredentialProviderGmail):
	case grant == GrantPassword && (provider == CredentialProviderGmail || provider == CredentialProviderIMAP):
	default:
		return false, NewError(TagInvalid, RetryNever, 0, nil)
	}
	if strings.EqualFold(subjectAddress, mailbox) {
		return false, nil
	}
	if policy.SharedMailbox && provider == CredentialProviderMicrosoft && grant == GrantDelegated {
		return true, nil
	}
	return false, NewError(TagConflict, RetryNever, 0, nil).withDetail(DetailSignInMismatch)
}

// CredentialMetadata is the non-secret record a Node keeps per mailbox
// credential (design §2.6; node_mailbox_credential_meta): the provider, who
// signed in (a password's subject is the mailbox), the grant, and who
// imported it. Ownership follows the tenant: a personal tenant's credential is
// the person's, a team tenant's the organisation's. When the importing person
// leaves a team tenant, the mailbox goes authentication_required with reason
// credential_subject_left.
type CredentialMetadata struct {
	Provider   CredentialProvider
	Subject    CredentialSubject
	Grant      CredentialGrant
	ImportedBy CredentialImporter
}

// CredentialImporter is who imported a credential: the person (zero until the
// Node's trust chain names persons, TF-9) and the device that sent it.
type CredentialImporter struct {
	PersonID [16]byte
	DeviceID identity.DeviceID
}

type credentialImporterKey struct{}

// WithCredentialImporter tells the importer who sends the credential; the
// Node's client API sets it from the verified request, never from the body.
func WithCredentialImporter(ctx context.Context, importer CredentialImporter) context.Context {
	return context.WithValue(ctx, credentialImporterKey{}, importer)
}

// CredentialImporterFrom is the importer WithCredentialImporter set, or zero.
func CredentialImporterFrom(ctx context.Context) CredentialImporter {
	importer, _ := ctx.Value(credentialImporterKey{}).(CredentialImporter)
	return importer
}

// SubjectDigest names the subject without its ID: SHA-256 over a domain tag,
// the issuer and the ID.
func (subject CredentialSubject) SubjectDigest() [32]byte {
	hash := sha256.New()
	hash.Write([]byte("plainpost.credential.subject.v1\x00"))
	hash.Write([]byte(subject.Issuer))
	hash.Write([]byte{0})
	hash.Write([]byte(subject.ID))
	var digest [32]byte
	copy(digest[:], hash.Sum(nil))
	return digest
}

// CredentialMetadata is the record's credential metadata: what the import set,
// or, for a record without it, what its session implies (a Gmail OAuth or app
// password, an IMAP password; their subject is the mailbox). A Microsoft
// record without metadata has none: its subject comes only from Graph.
func (record ProviderImportRecord) CredentialMetadata() (CredentialMetadata, bool) {
	if record.Credential.Provider != "" {
		return record.Credential, validCredentialMetadata(record.Credential)
	}
	mailbox := CredentialSubject{ID: strings.ToLower(record.ProviderIdentity), Address: record.ProviderIdentity}
	switch {
	case record.ProviderKind == ProviderGmail && record.Session.GmailAuthentication == GmailAppPassword:
		mailbox.Issuer = string(CredentialProviderGmail)
		return CredentialMetadata{Provider: CredentialProviderGmail, Subject: mailbox, Grant: GrantPassword}, true
	case record.ProviderKind == ProviderGmail:
		mailbox.Issuer = string(CredentialProviderGmail)
		return CredentialMetadata{Provider: CredentialProviderGmail, Subject: mailbox, Grant: GrantDelegated}, true
	case record.ProviderKind == ProviderGeneric && !record.Session.usesMicrosoftOAuth():
		mailbox.Issuer = string(CredentialProviderIMAP)
		return CredentialMetadata{Provider: CredentialProviderIMAP, Subject: mailbox, Grant: GrantPassword}, true
	}
	return CredentialMetadata{}, false
}

func validCredentialMetadata(meta CredentialMetadata) bool {
	if meta.Provider == CredentialProviderMicrosoft {
		return validCredentialSubject(meta.Subject, microsoftCredentialIssuer) && meta.Grant == GrantDelegated
	}
	return (meta.Provider == CredentialProviderGmail || meta.Provider == CredentialProviderIMAP) && meta.Subject.Issuer == string(meta.Provider) &&
		meta.Subject.ID != "" && len(meta.Subject.ID) <= 320 && validBareAddress(meta.Subject.Address) && (meta.Grant == GrantDelegated || meta.Grant == GrantPassword)
}

// credentialSubjectMaxIDBytes bounds a subject ID (a Graph ID is 16 to 36
// characters).
const credentialSubjectMaxIDBytes = 256

func validCredentialSubject(subject CredentialSubject, issuer string) bool {
	if subject.Issuer != issuer || len(subject.ID) == 0 || len(subject.ID) > credentialSubjectMaxIDBytes || !validBareAddress(subject.Address) {
		return false
	}
	for index := range len(subject.ID) {
		if subject.ID[index] < '!' || subject.ID[index] > '~' {
			return false
		}
	}
	return true
}

// validBareAddress is an address without a display name, at most 320 bytes,
// exactly as RFC 5322 reads it back.
func validBareAddress(value string) bool {
	if len(value) < 3 || len(value) > 320 {
		return false
	}
	parsed, err := netmail.ParseAddress(value)
	return err == nil && parsed.Address == value && parsed.Name == ""
}

// opensSharedMailbox reports whether the credential opens a mailbox other
// than its subject's own (delegated Full Access to a shared mailbox, allowed
// only under shared_mailbox.v1). Addresses compare case-insensitively.
func (credential oauthCredential) opensSharedMailbox() bool {
	return credential.Mailbox != "" && !strings.EqualFold(credential.Subject.Address, credential.Mailbox)
}

func parseGmailCredential(document []byte, now time.Time) (oauthCredential, error) {
	return parseOAuthCredentialScopes(document, now, string(ProviderGmail), validGmailCredentialScopes)
}

// parseOAuthCredentialScopes reads the 7-field credential document v1 of one
// issuer (today only Gmail's) with the issuer's own scope rule; the credential
// keeps the scopes read. Another issuer's name or scopes make the document
// corrupt.
func parseOAuthCredentialScopes(document []byte, now time.Time, issuer string, validScopes func([]string) bool) (oauthCredential, error) {
	_ = now // Expired access credentials are eligible for the single refresh path.
	fields, err := oauthDocumentFields(document, oauthField, 7)
	if err != nil {
		return oauthCredential{}, err
	}
	return parseOAuthTokenFields(fields, 1, issuer, validScopes)
}

// parseMicrosoftCredentialDocument reads the Microsoft credential document v2
// (credential-v2): the seven token members at schemaVersion 2, plus subject,
// mailbox and grant. Version 1 is refused: the cutover re-adds every account.
// Whether the subject may open the mailbox is the import's policy check
// (CheckCredentialSubject), not the reader's.
func parseMicrosoftCredentialDocument(document []byte, now time.Time) (oauthCredential, error) {
	_ = now
	fields, err := oauthDocumentFields(document, microsoftCredentialField, 10)
	if err != nil {
		return oauthCredential{}, err
	}
	credential, err := parseOAuthTokenFields(fields, 2, microsoftCredentialIssuer, func(scopes []string) bool { return slices.Equal(scopes, microsoftCredentialScopes()) })
	if err != nil {
		return oauthCredential{}, err
	}
	credential.Scopes = nil
	subjectFields, err := strictJSONObject(fields["subject"], credentialSubjectField)
	if err != nil || len(subjectFields) != 3 {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	var grant string
	if decodeField(subjectFields, "issuer", &credential.Subject.Issuer) != nil ||
		decodeField(subjectFields, "id", &credential.Subject.ID) != nil ||
		decodeField(subjectFields, "address", &credential.Subject.Address) != nil ||
		decodeField(fields, "mailbox", &credential.Mailbox) != nil ||
		decodeField(fields, "grant", &grant) != nil ||
		!validMicrosoftCredentialIdentity(credential.Subject, credential.Mailbox, CredentialGrant(grant)) {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	credential.Grant = CredentialGrant(grant)
	return credential, nil
}

// validMicrosoftCredentialIdentity is the v2 identity rule: a Microsoft
// subject, the mailbox an account's provider identity, and a delegated grant
// (admin_consented is reserved, not built).
func validMicrosoftCredentialIdentity(subject CredentialSubject, mailbox string, grant CredentialGrant) bool {
	return validCredentialSubject(subject, microsoftCredentialIssuer) && validImportIdentity(mailbox) && grant == GrantDelegated
}

// oauthDocumentFields bounds a credential document and reads its top-level
// members: exactly count of them, each one field allows.
func oauthDocumentFields(document []byte, field func(string) bool, count int) (map[string]json.RawMessage, error) {
	if len(document) == 0 || len(document) > 32<<10 || !utf8.Valid(document) {
		return nil, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	fields, err := strictJSONObject(document, field)
	if err != nil || len(fields) != count {
		return nil, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	return fields, nil
}

// parseOAuthTokenFields reads the seven token members every credential
// document holds, at one schema version and issuer.
func parseOAuthTokenFields(fields map[string]json.RawMessage, version int, issuer string, validScopes func([]string) bool) (oauthCredential, error) {
	var schemaVersion int
	var provider, tokenType, accessToken, refreshToken, expiresAt string
	var scopes []string
	if decodeField(fields, "schemaVersion", &schemaVersion) != nil ||
		decodeField(fields, "provider", &provider) != nil ||
		decodeField(fields, "tokenType", &tokenType) != nil ||
		decodeField(fields, "accessToken", &accessToken) != nil ||
		decodeField(fields, "refreshToken", &refreshToken) != nil ||
		decodeField(fields, "expiresAt", &expiresAt) != nil ||
		decodeField(fields, "scopes", &scopes) != nil ||
		schemaVersion != version || provider != issuer || tokenType != "Bearer" ||
		!validToken(accessToken) || !validToken(refreshToken) || !validScopes(scopes) {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	expiry, err := time.Parse(time.RFC3339, expiresAt)
	if err != nil || expiry.Nanosecond() != 0 || expiry.UTC().Format(time.RFC3339) != expiresAt {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	return oauthCredential{AccessToken: accessToken, RefreshToken: refreshToken, ExpiresAt: expiry.UTC(), Scopes: scopes}, nil
}

func strictJSONObject(document []byte, field func(string) bool) (map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(bytes.NewReader(document))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, errInvalidDocument
	}
	result := make(map[string]json.RawMessage, 7)
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return nil, errInvalidDocument
		}
		key, ok := keyToken.(string)
		if !ok || !field(key) {
			return nil, errInvalidDocument
		}
		if _, exists := result[key]; exists {
			return nil, errInvalidDocument
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, errInvalidDocument
		}
		result[key] = value
	}
	if token, err = decoder.Token(); err != nil || token != json.Delim('}') || decoder.More() {
		return nil, errInvalidDocument
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return nil, errInvalidDocument
	}
	return result, nil
}

var errInvalidDocument = &invalidDocumentError{}

type invalidDocumentError struct{}

func (*invalidDocumentError) Error() string { return "invalid OAuth credential document" }

func oauthField(value string) bool {
	switch value {
	case "schemaVersion", "provider", "tokenType", "accessToken", "refreshToken", "expiresAt", "scopes":
		return true
	}
	return false
}

// microsoftCredentialField is a member of the Microsoft document v2.
func microsoftCredentialField(value string) bool {
	return oauthField(value) || value == "subject" || value == "mailbox" || value == "grant"
}

func credentialSubjectField(value string) bool {
	return value == "issuer" || value == "id" || value == "address"
}

func decodeField(fields map[string]json.RawMessage, name string, destination any) error {
	raw, ok := fields[name]
	if !ok {
		return errInvalidDocument
	}
	return json.Unmarshal(raw, destination)
}
func validToken(value string) bool {
	return bounded(value, 16<<10, true) && !strings.ContainsAny(value, "\r\n\x00")
}

// gmailRefreshTimeout bounds one refresh's token call (the persist has its own rotationPersistTimeout). Expiring it
// while the caller is still live is a transient failure, never a cancellation.
var gmailRefreshTimeout = 15 * time.Second

// refreshGmailCredential is the only Gmail refresh path. Its fixed policy
// prevents callers from substituting an endpoint, scope, or client secret.
func refreshGmailCredential(caller context.Context, ref host.SecretRef, store host.SecretStore, current oauthCredential, oauth GoogleOAuthRuntimeConfig, client *http.Client, now func() time.Time) (oauthCredential, error) {
	if store == nil || !validGmailClientID(oauth.ClientID) || !validToken(current.RefreshToken) || client == nil || now == nil {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	ctx, cancel := context.WithTimeout(caller, gmailRefreshTimeout)
	defer cancel()
	adapter, err := newGoogleRefreshHTTPAdapter(client, oauth)
	if err != nil {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	token, err := adapter.refreshWithScope(ctx, current.RefreshToken, gmailRefreshScope(current.Scopes))
	if err != nil {
		return oauthCredential{}, googleCallFailure(caller, err)
	}
	refreshToken := token.refreshToken
	if refreshToken == "" {
		refreshToken = current.RefreshToken
	}
	expiresAt := token.expiresAt.UTC().Truncate(time.Second)
	if token.tokenType != "Bearer" || !validToken(token.accessToken) || !validToken(refreshToken) || token.expiresAt.IsZero() || !expiresAt.After(now().UTC().Truncate(time.Second)) {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	if !hasGmailMailScope(token.scope) {
		return oauthCredential{}, NewError(TagAuthentication, RetryNever, 0, nil)
	}
	// The answer never changes the credential's scopes: only a new consent
	// does (credential-v1). A calendar call Google refuses for scope is the
	// calendar's needsCalendarAccess, never mail's.
	updated := oauthCredential{AccessToken: token.accessToken, RefreshToken: refreshToken, ExpiresAt: expiresAt, Scopes: slices.Clone(current.Scopes)}
	return updated, persistRefreshedCredential(caller, ref, store, current, updated, parseGmailCredential, marshalGmailCredential, now)
}

// gmailRefreshScope is the scope a Gmail refresh names. A mail-only
// credential names the mail scope, as the Node always has (its Desktop client
// is shared with Google Calendar, so its grant may hold more). A credential
// that also holds calendar scopes names none, so the new access token keeps
// the whole grant: mail and calendar share one token and one refresher. It
// names none rather than every stored scope: a scope Google no longer grants
// would fail the refresh with invalid_scope, a re-auth that would take mail
// down with the calendar.
func gmailRefreshScope(scopes []string) string {
	if len(scopes) == 0 || slices.Equal(scopes, []string{gmailMailScope}) {
		return gmailMailScope
	}
	return ""
}

// persistRefreshedCredential stores a refreshed credential, only over the one
// the refresh started from. An import that replaced (or a removal that deleted)
// it wins; the session is being reopened with the stored credential and must
// not use its refresh. On an error, updated must not be used.
//
// The provider has already committed the refresh, so the write outlives the caller (PRV-7, the R4 #7 pattern
// core/engine/accounts fixed): it runs under its own rotationPersistTimeout, detached from the caller's cancellation
// and from the budget the token call shared, so a cancel or a slow token endpoint can't drop a rotated token.
func persistRefreshedCredential(caller context.Context, ref host.SecretRef, store host.SecretStore, current, updated oauthCredential, parse func([]byte, time.Time) (oauthCredential, error), marshal func(oauthCredential) ([]byte, error), now func() time.Time) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(caller), rotationPersistTimeout)
	defer cancel()
	document, err := marshal(updated)
	if err != nil {
		return NewError(TagAuthentication, RetryNever, 0, nil)
	}
	defer wipe(document)
	release, err := acquireCredentialWrite(ctx, ref)
	if err != nil {
		return refreshPersistFailure(caller)
	}
	defer release()
	// The lane only orders this process. Where the store can compare, the write
	// happens only over the revision read here, so a sign-in on another process
	// wins too.
	revisioned, compares := store.(host.RevisionedSecretStore)
	var stored []byte
	var revision uint64
	if compares {
		stored, revision, err = revisioned.GetRevision(ctx, ref)
	} else {
		stored, err = store.Get(ctx, ref)
	}
	persisted, parseErr := parse(stored, now())
	wipe(stored)
	if err != nil || parseErr != nil || subtle.ConstantTimeCompare([]byte(persisted.RefreshToken), []byte(current.RefreshToken)) != 1 {
		// Nothing reached the mail provider; the retry runs on the session the
		// replacement (or removal) reopens.
		return refreshPersistFailure(caller)
	}
	if compares {
		err = revisioned.PutIfRevision(ctx, ref, document, revision)
	} else {
		err = store.Put(ctx, ref, document)
	}
	if err != nil {
		// A failed write proves nothing about the credential.
		return refreshPersistFailure(caller)
	}
	return nil
}

// rotationPersistTimeout bounds the vault write of a refreshed credential, which outlives the caller's context
// (core/engine/accounts' rotationPersistTimeout).
var rotationPersistTimeout = 30 * time.Second

// refreshPersistFailure is a refresh that reached Google but could not safely
// persist its result. Nothing was sent to the mail provider, so it is retried
// unless the caller itself was cancelled or ran out of time; an expired
// refresh deadline alone is transient.
func refreshPersistFailure(caller context.Context) error {
	if err := caller.Err(); err != nil {
		return NewError(TagUnavailable, RetryNever, 0, err)
	}
	return NewError(TagUnavailable, RetrySafe, 0, nil)
}

// credentialWrites serializes, per mailbox credential, an import's seal
// and commit with a runtime refresh's compare-and-persist, so a session opened
// with an older credential can never overwrite a replacement.
var credentialWrites = struct {
	sync.Mutex
	lanes map[credentialLaneKey]chan struct{}
}{lanes: make(map[credentialLaneKey]chan struct{})}

// credentialLaneKey includes the account scope (the Node's tenant), like
// sessionOwnerKey: two tenants may hold the same account ID. The scope comes
// from the writer's context; none keys as the zero scope.
type credentialLaneKey struct {
	scope host.AccountScope
	ref   host.SecretRef
}

func acquireCredentialWrite(ctx context.Context, ref host.SecretRef) (func(), error) {
	scope, _ := host.AccountScopeFrom(ctx)
	key := credentialLaneKey{scope: scope, ref: ref}
	credentialWrites.Lock()
	lane := credentialWrites.lanes[key]
	if lane == nil {
		lane = make(chan struct{}, 1)
		credentialWrites.lanes[key] = lane
	}
	credentialWrites.Unlock()
	select {
	case lane <- struct{}{}:
		return func() { <-lane }, nil
	case <-ctx.Done():
		return nil, NewError(TagUnavailable, RetryNever, 0, ctx.Err())
	}
}

// GmailMailScope is the full Gmail mail scope IMAP and SMTP need.
const GmailMailScope = gmailMailScope

// GoogleCalendarScopes are the two narrow calendar scopes a Google grant may also hold.
func GoogleCalendarScopes() []string {
	return []string{googleCalendarListScope, googleCalendarEventsScope}
}

// GrantHoldsMailScope is the one rule for whether a stored grant is a mail grant (the router's mayFallBack,
// decision 5; the token check's acceptance): a Google grant (provider "google" or "gmail", any case) must hold
// the Gmail mail scope, compared per exact token (each element may be space-delimited), never a prefix; a missing
// calendar scope never matters. Any other provider's stored grant is a mail grant.
func GrantHoldsMailScope(provider string, scopes []string) bool {
	if !strings.EqualFold(provider, "google") && !strings.EqualFold(provider, string(ProviderGmail)) {
		return true
	}
	return slices.ContainsFunc(scopes, hasGmailMailScope)
}

// hasGmailMailScope reports whether a space-delimited OAuth scope grant
// includes the full Gmail mail scope. A shared Desktop client may return merged
// calendar and mail grants, so exact scope-set equality is too strict; the
// comparison is still per exact token, never a prefix.
func hasGmailMailScope(scope string) bool {
	for _, granted := range strings.Fields(scope) {
		if granted == gmailMailScope {
			return true
		}
	}
	return false
}

// hasGoogleCalendarScopes reports whether a space-delimited Google grant
// names both narrow calendar scopes, which the account's calendar needs. Mail
// never depends on it (Protocol/oauth-v1, granted-scopes-v1).
func hasGoogleCalendarScopes(scope string) bool {
	granted := strings.Fields(scope)
	return slices.Contains(granted, googleCalendarListScope) && slices.Contains(granted, googleCalendarEventsScope)
}

// marshalGmailCredential writes every scope the credential holds (the mail
// scope alone when it names none), so a refresh keeps the calendar scopes.
func marshalGmailCredential(credential oauthCredential) ([]byte, error) {
	scopes := credential.Scopes
	if len(scopes) == 0 {
		scopes = []string{gmailMailScope}
	}
	if !validGmailCredentialScopes(scopes) {
		return nil, errInvalidDocument
	}
	return marshalOAuthCredential(credential, string(ProviderGmail), scopes)
}

// marshalMicrosoftCredentialDocument writes the Microsoft document v2. A
// credential without a valid subject, mailbox and delegated grant is never
// written.
func marshalMicrosoftCredentialDocument(credential oauthCredential) ([]byte, error) {
	if !validOAuthTokens(credential) || !validMicrosoftCredentialIdentity(credential.Subject, credential.Mailbox, credential.Grant) {
		return nil, errInvalidDocument
	}
	document := struct {
		SchemaVersion int               `json:"schemaVersion"`
		Provider      string            `json:"provider"`
		TokenType     string            `json:"tokenType"`
		AccessToken   string            `json:"accessToken"`
		RefreshToken  string            `json:"refreshToken"`
		ExpiresAt     string            `json:"expiresAt"`
		Scopes        []string          `json:"scopes"`
		Subject       CredentialSubject `json:"subject"`
		Mailbox       string            `json:"mailbox"`
		Grant         CredentialGrant   `json:"grant"`
	}{
		SchemaVersion: 2,
		Provider:      microsoftCredentialIssuer,
		TokenType:     "Bearer",
		AccessToken:   credential.AccessToken,
		RefreshToken:  credential.RefreshToken,
		ExpiresAt:     credential.ExpiresAt.UTC().Format(time.RFC3339),
		Scopes:        microsoftCredentialScopes(),
		Subject:       credential.Subject,
		Mailbox:       credential.Mailbox,
		Grant:         credential.Grant,
	}
	return json.Marshal(document)
}

func validOAuthTokens(credential oauthCredential) bool {
	return validToken(credential.AccessToken) && validToken(credential.RefreshToken) && !credential.ExpiresAt.IsZero() && credential.ExpiresAt.Nanosecond() == 0
}

func marshalOAuthCredential(credential oauthCredential, issuer string, scopes []string) ([]byte, error) {
	if !validOAuthTokens(credential) {
		return nil, errInvalidDocument
	}
	document := struct {
		SchemaVersion int      `json:"schemaVersion"`
		Provider      string   `json:"provider"`
		TokenType     string   `json:"tokenType"`
		AccessToken   string   `json:"accessToken"`
		RefreshToken  string   `json:"refreshToken"`
		ExpiresAt     string   `json:"expiresAt"`
		Scopes        []string `json:"scopes"`
	}{
		SchemaVersion: 1,
		Provider:      issuer,
		TokenType:     "Bearer",
		AccessToken:   credential.AccessToken,
		RefreshToken:  credential.RefreshToken,
		ExpiresAt:     credential.ExpiresAt.UTC().Format(time.RFC3339),
		Scopes:        scopes,
	}
	return json.Marshal(document)
}

func oauthFailure(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return NewError(TagUnavailable, RetryNever, 0, err)
	}
	return NewError(TagAuthentication, RetryNever, 0, nil)
}

func responseHeaderBytes(header http.Header) int {
	bytes := 0
	for key, values := range header {
		bytes += len(key)
		for _, value := range values {
			bytes += len(value)
		}
	}
	return bytes
}
