package provider

import (
	"time"

	"github.com/google/uuid"
)

// Microsoft accounts (Outlook.com and Microsoft 365) are generic IMAP accounts
// that sign in with a token. The Node redeems and refreshes with its own
// Microsoft app registration, so no token ever reaches a device.

const (
	microsoftCredentialIssuer = "microsoft"
	microsoftIMAPScope        = "https://outlook.office.com/IMAP.AccessAsUser.All"
	microsoftSMTPScope        = "https://outlook.office.com/SMTP.Send"
	// The Graph scopes: User.Read reads /me (the signed-in identity), Mail.Send
	// sends through Graph, which works where SMTP AUTH is turned off.
	microsoftGraphUserReadScope = "https://graph.microsoft.com/User.Read"
	microsoftGraphMailSendScope = "https://graph.microsoft.com/Mail.Send"
)

// microsoftCredentialScopes are the two exact scopes a stored Microsoft
// credential holds: its access token is always an Exchange one. A Graph token
// is asked for from the same refresh token and never stored. A fresh copy; the
// caller may keep it.
func microsoftCredentialScopes() []string {
	return []string{microsoftIMAPScope, microsoftSMTPScope}
}

// MicrosoftOAuthRuntimeConfig is process-local, like GoogleOAuthRuntimeConfig.
// A nil ClientSecretLoader is a public client.
type MicrosoftOAuthRuntimeConfig struct {
	ClientID           string
	ClientSecretLoader GoogleClientSecretLoader
}

// ValidMicrosoftClientID accepts an Entra application ID: a canonical UUID.
func ValidMicrosoftClientID(value string) bool {
	if len(value) != 36 {
		return false
	}
	_, err := uuid.Parse(value)
	return err == nil
}

// WithMicrosoftOAuth returns a copy of the opener that can open Microsoft
// sessions with this client. Without one, a Microsoft session is an
// authentication failure, as a Gmail session without its Google client is.
func (opener *Opener) WithMicrosoftOAuth(config MicrosoftOAuthRuntimeConfig) (*Opener, error) {
	if opener == nil || !ValidMicrosoftClientID(config.ClientID) {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	copied := *opener
	copied.microsoft = config
	return &copied, nil
}

// microsoftEndpoints are the fixed endpoints of every Microsoft account, personal
// and work alike.
func microsoftEndpoints() (imap, smtp Endpoint) {
	imap = Endpoint{Host: "outlook.office365.com", Port: 993, Security: TransportImplicitTLS}
	smtp = Endpoint{Host: "smtp.office365.com", Port: 587, Security: TransportSTARTTLS}
	if endpoints, overridden := fixedEndpointOverride(microsoftEndpointKey); overridden {
		return endpoints.imap, endpoints.smtp
	}
	return imap, smtp
}

// MicrosoftGenericProfile is the profile of one Microsoft account, composing as
// providerIdentity, with the Sent and Trash mailboxes the import discovered.
// Exchange files sent mail by itself.
func MicrosoftGenericProfile(providerIdentity, sentID, trashID string) GenericProfile {
	imap, smtp := microsoftEndpoints()
	return GenericProfile{
		IMAP: imap, SMTP: smtp, Authentication: AuthenticationOAuthBearer, SentPolicy: SentProviderManaged,
		Overrides: MailboxOverrides{SentID: sentID, TrashID: trashID}, ProviderIdentity: providerIdentity, OAuth: GenericOAuthMicrosoft,
	}
}

// parseMicrosoftCredential reads the Microsoft credential document v2
// (Protocol/oauth-v1, credential-v2): the tokens, the two Exchange scopes,
// and who signed in (subject), the mailbox it opens and the grant.
func parseMicrosoftCredential(document []byte, now time.Time) (oauthCredential, error) {
	return parseMicrosoftCredentialDocument(document, now)
}

func marshalMicrosoftCredential(credential oauthCredential) ([]byte, error) {
	return marshalMicrosoftCredentialDocument(credential)
}

// MicrosoftEndpoints are the Microsoft profile's fixed IMAP and SMTP endpoints (a Microsoft OAuth generic profile
// must name exactly these).
func MicrosoftEndpoints() (imap, smtp Endpoint) { return microsoftEndpoints() }
