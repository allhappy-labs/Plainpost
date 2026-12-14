package device

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/policy/transport"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// errUnsupportedAccount: an account whose server security Swift wouldn't connect with either (plaintext to a host
// that isn't this machine, or an unknown security value).
var errUnsupportedAccount = errors.New("device sync: this account's server security isn't supported by the core's sync")

// openSession is the default SessionOpener.
func openSession(ctx context.Context, account accounts.Account, credential string, _ bool) (provider.ProviderSession, error) {
	config, err := sessionConfig(account)
	if err != nil {
		return nil, err
	}
	return provider.OpenWithCredential(ctx, config, credential)
}

// sessionConfig is a device account as a provider session: Gmail (OAuth, or an app password on Gmail's servers)
// is the gmail kind; a Microsoft OAuth account is generic with the Microsoft profile; every other account is
// generic with its own servers. The provider's account and logical mailbox IDs are derived from the account ID:
// the device has one session per account and keeps no Node identities.
func sessionConfig(account accounts.Account) (provider.SessionConfig, error) {
	digest := sha256.Sum256([]byte("plainpost-device-account\x00" + account.ID))
	accountID, _ := AccountIdentity(account.ID)
	logical, err := identity.NewLogicalMailboxID(digest[:])
	if err != nil {
		return provider.SessionConfig{}, err
	}
	// A device session may sign in without TLS to a server on this machine (Proton Mail Bridge, as Swift's
	// PlaintextIMAPClient), and reads a page's attachments on the page's own connection.
	config := provider.SessionConfig{Account: accountID, Logical: logical, IMAPUsername: account.Username, SMTPUsername: account.Username,
		AllowLoopbackPlaintext: true, PartsOnSyncConnection: true}
	gmailHost := strings.EqualFold(account.IMAP.Host, "imap.gmail.com")
	switch {
	case account.Auth == accounts.AuthOAuthGoogle:
		config.Provider = provider.ProviderGmail
		return config, nil
	case account.Auth == accounts.AuthPassword && gmailHost:
		config.Provider = provider.ProviderGmail
		config.GmailAuthentication = provider.GmailAppPassword
		return config, nil
	}
	imap, err := endpoint(account.IMAP)
	if err != nil {
		return provider.SessionConfig{}, err
	}
	smtp, err := endpoint(account.SMTP)
	if err != nil {
		smtp = imap // the sync never sends; a profile still needs a valid SMTP endpoint
	}
	profile := &provider.GenericProfile{IMAP: imap, SMTP: smtp, Authentication: provider.AuthenticationPassword,
		SentPolicy: provider.SentAppendRequired}
	if account.Auth == accounts.AuthOAuthMicrosoft {
		profile.Authentication = provider.AuthenticationOAuthBearer
		profile.OAuth = provider.GenericOAuthMicrosoft
		profile.IMAP, profile.SMTP = provider.MicrosoftEndpoints()
	}
	config.Provider = provider.ProviderGeneric
	config.Generic = profile
	return config, nil
}

// endpoint is an account server as the provider takes it: implicit TLS (ssl), STARTTLS, or plaintext to this
// machine (onThisMac, which Swift picks for a loopback host: MailTransportClientFactory.imapClient). onThisMac to
// any other host is refused, as Swift never sends a credential in the clear off the machine.
func endpoint(e accounts.Endpoint) (provider.Endpoint, error) {
	host := transport.NormalizedHost(e.Host)
	var security provider.TransportSecurity
	switch e.Security {
	case accounts.IMAPSecuritySSL, "implicitTLS":
		security = provider.TransportImplicitTLS
	case accounts.IMAPSecuritySTARTTLS:
		security = provider.TransportSTARTTLS
	case accounts.IMAPSecurityOnThisMac:
		if !provider.LoopbackHost(host) {
			return provider.Endpoint{}, errUnsupportedAccount
		}
		security = provider.TransportOnThisMac
	default:
		return provider.Endpoint{}, errUnsupportedAccount
	}
	return provider.Endpoint{Host: host, Port: e.Port, Security: security}, nil
}
