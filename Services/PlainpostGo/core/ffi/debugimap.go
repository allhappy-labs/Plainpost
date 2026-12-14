package ffi

import (
	"crypto/x509"
	"encoding/base64"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

// The DebugStartIMAPFixture server (debugHooks only) and DebugTrustCertificate (debugHooks and allowTestAnchors), the
// one production file that imports providertest: the bridge tests need an IMAP server on macOS and the iOS simulator,
// where a test can't run one of its own, and the Swift fixtures' TLS certificates trusted. It never calls the
// provider's test seams itself (providertest.Serve trusts its own certificate authority, providertest.TrustCertificateDER
// a host's).

// startIMAPFixture is DebugStartIMAPFixture: a providertest server with the spike corpus, trusted by the core's
// provider sessions (providertest.Serve adds its certificate authority).
//
// serveAs (R4-F4) makes it stand in for Gmail's or Microsoft's fixed servers (providertest.Server.StandInFor) until
// the core closes, so the Swift tests can run an OAuth account's sync end to end. It needs Config.allowTestAnchors as
// well as debugHooks: only a DEBUG bridge sets both, so no release build or production config can point a provider's
// servers anywhere else.
func (c *core) startIMAPFixture(r api.DebugStartIMAPFixture) api.ResponseEnvelope {
	if r.MessageCount < 0 || r.MessageCount > api.DebugStartIMAPFixtureMessageCountMaximum {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "messageCount is out of range")
	}
	options := providertest.Options{User: r.Username, Password: r.Password,
		Mailboxes: providertest.SpikeMailboxes(int(r.MessageCount)), DiscardLogs: true, Condstore: true}
	if r.ServeAs != nil {
		if c.config.AllowTestAnchors == nil || !*c.config.AllowTestAnchors {
			return errorResponse(api.CoreErrorCodeForbidden, "serveAs needs Config.allowTestAnchors (test builds only)")
		}
		switch *r.ServeAs {
		case api.DebugStartIMAPFixtureServeAsGmail:
			options.Gmail, options.GmailAllMail, options.XOAuth2 = true, true, true
			options.Mailboxes = providertest.SpikeGmailMailboxes(int(r.MessageCount))
		case api.DebugStartIMAPFixtureServeAsMicrosoft:
			options.XOAuth2 = true
		default:
			return errorResponse(api.CoreErrorCodeInvalidRequest, "serveAs is unknown")
		}
	}
	server, err := providertest.Serve(options, providertest.ServeConfig{IMAPAddress: "127.0.0.1:0", SMTPAddress: "127.0.0.1:0"})
	if err != nil {
		return errorResponse(api.CoreErrorCodeInternal, "fixture: "+err.Error())
	}
	closer := interface{ Close() error }(server)
	if r.ServeAs != nil {
		restore, err := server.StandInFor(string(*r.ServeAs))
		if err != nil {
			_ = server.Close()
			return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
		}
		closer = standIn{server: server, restore: restore}
	}
	c.sync.mu.Lock()
	c.sync.imapFixtures = append(c.sync.imapFixtures, closer)
	c.sync.mu.Unlock()
	imap, smtp := server.Endpoints()
	smtpPort := int64(smtp.Port)
	certificate := base64.StdEncoding.EncodeToString(server.CertificateDER())
	return okResponse(api.Result{DebugIMAPFixtureStarted: &api.DebugIMAPFixtureStarted{Host: imap.Host, Port: int64(imap.Port),
		SMTPPort: &smtpPort, CertificateDER: &certificate}})
}

// trustCertificate is DebugTrustCertificate: the core's provider connections (sync IMAP, account SMTP, account
// setup's IMAP check) trust the certificate for the rest of the process, and this core's provider HTTP (OAuth, Graph)
// from now on. It needs Config.allowTestAnchors as well as debugHooks (dispatch checked that one).
func (c *core) trustCertificate(r api.DebugTrustCertificate) api.ResponseEnvelope {
	if c.config.AllowTestAnchors == nil || !*c.config.AllowTestAnchors {
		return errorResponse(api.CoreErrorCodeForbidden, "DebugTrustCertificate needs Config.allowTestAnchors (test builds only)")
	}
	der, err := base64.StdEncoding.DecodeString(r.CertificateDER)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "certificateDER is not base64")
	}
	if _, err := x509.ParseCertificate(der); err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "certificateDER is not a DER certificate: "+err.Error())
	}
	if err := providertest.TrustCertificateDER(der); err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
	}
	c.http.trustProviderRoots(c.provider.transport)
	return okResponse(api.Result{Accepted: &api.Accepted{}})
}

// standIn is a serveAs fixture: closing it gives the provider its own servers back first.
type standIn struct {
	server  *providertest.Server
	restore func()
}

func (s standIn) Close() error {
	s.restore()
	return s.server.Close()
}
