package accounts

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
	"github.com/allhappy-labs/plainpost/services/core/provider/netfailure"
)

// IMAP security values (core-api-v1 socketSecurity).
const (
	IMAPSecuritySSL       = "ssl"
	IMAPSecuritySTARTTLS  = "startTLS"
	IMAPSecurityOnThisMac = "onThisMac"
)

// VerifyResult is a server that took the login: how many mailboxes LIST named, and INBOX's highest UID
// (0 when INBOX is empty).
type VerifyResult struct {
	MailboxCount int
	BaselineUID  uint32
}

// VerifyOptions are a verification's knobs.
type VerifyOptions struct {
	// TrustAnchorsDER: a test server's roots (Config.allowTestAnchors only).
	TrustAnchorsDER [][]byte
}

// VerifyAccount is account setup's IMAP check for a registered account (core-api-v1 VerifyIMAP with
// accountID): its credential through the SecretStore, with the token retry.
func (e *Engine) VerifyAccount(ctx context.Context, accountID string, options VerifyOptions) (VerifyResult, error) {
	entry := e.lookup(accountID)
	if entry == nil {
		return VerifyResult{}, ErrUnknownAccount
	}
	var result VerifyResult
	err := e.withCredential(ctx, entry, purposeIMAP, func(login credential) *failure.ProviderFailure {
		got, f := VerifyIMAP(ctx, entry.account.IMAP, entry.account.Username, login.secret, login.xoauth2, e.deps.DialContext, options)
		result = got
		return f
	})
	return result, err
}

// VerifyIMAP logs in, lists the mailboxes, selects INBOX and reads its highest UID: what account setup's
// Swift check did (AccountSetupService.verifyIMAP), with an inline credential.
func VerifyIMAP(ctx context.Context, endpoint Endpoint, username, secret string, xoauth2 bool, dial func(context.Context, string, string) (net.Conn, error), options VerifyOptions) (VerifyResult, *failure.ProviderFailure) {
	if dial == nil {
		dialer := net.Dialer{Timeout: 30 * time.Second}
		dial = dialer.DialContext
	}
	var roots *x509.CertPool
	if len(options.TrustAnchorsDER) > 0 {
		roots = x509.NewCertPool()
		for _, der := range options.TrustAnchorsDER {
			certificate, err := x509.ParseCertificate(der)
			if err != nil {
				return VerifyResult{}, &failure.ProviderFailure{Kind: failure.TLS, Phase: failure.PhaseTLS}
			}
			roots.AddCert(certificate)
		}
	}
	var (
		client *wire.Client
		err    error
	)
	switch endpoint.Security {
	case IMAPSecuritySSL, IMAPSecuritySTARTTLS:
		client, err = wire.DialAndAuthenticate(ctx, wire.Endpoint{Host: endpoint.Host, Port: endpoint.Port}, username, secret, xoauth2, wire.Options{
			DialContext: dial,
			TLSConfig:   verifyTLSConfig(roots),
			StartTLS:    endpoint.Security == IMAPSecuritySTARTTLS,
		})
	case IMAPSecurityOnThisMac:
		// Plaintext only to a loopback host and peer (Proton Mail Bridge), as SMTP's onThisMac.
		if !loopbackHost(endpoint.Host) {
			return VerifyResult{}, &failure.ProviderFailure{Kind: failure.TLS, Phase: failure.PhaseConnect, Message: "onThisMac needs a loopback host"}
		}
		connectCtx, cancel := context.WithTimeout(ctx, wire.ConnectWindow)
		defer cancel()
		connection, dialErr := dial(connectCtx, "tcp", net.JoinHostPort(endpoint.Host, strconv.Itoa(int(endpoint.Port))))
		if dialErr != nil {
			return VerifyResult{}, imapFailure(ctx, &netfailure.Error{Kind: netfailure.Of(dialErr), Unavailable: wire.ErrUnavailable}, failure.PhaseConnect)
		}
		if peer, ok := connection.RemoteAddr().(*net.TCPAddr); !ok || !peer.IP.IsLoopback() {
			_ = connection.Close()
			return VerifyResult{}, &failure.ProviderFailure{Kind: failure.TLS, Phase: failure.PhaseConnect, Message: "onThisMac needs a loopback peer"}
		}
		client, err = wire.Authenticate(ctx, connection, username, secret, xoauth2)
		if err != nil {
			_ = connection.Close()
		}
	default:
		return VerifyResult{}, &failure.ProviderFailure{Kind: failure.Rejected, Phase: failure.PhaseConnect, Message: "invalid_request"}
	}
	if err != nil {
		return VerifyResult{}, imapFailure(ctx, err, failure.PhaseAuth)
	}
	defer client.Close()
	lines, err := client.Command(ctx, `LIST "" "*"`)
	if err != nil {
		return VerifyResult{}, imapFailure(ctx, err, failure.PhaseData)
	}
	result := VerifyResult{}
	for _, line := range lines {
		if strings.HasPrefix(strings.ToUpper(line), "* LIST ") {
			result.MailboxCount++
		}
	}
	if _, err := client.Command(ctx, "SELECT INBOX"); err != nil {
		return VerifyResult{}, imapFailure(ctx, err, failure.PhaseData)
	}
	uids, err := client.UIDSearch(ctx, "ALL")
	if err != nil {
		return VerifyResult{}, imapFailure(ctx, err, failure.PhaseData)
	}
	for _, uid := range uids {
		result.BaselineUID = max(result.BaselineUID, uid)
	}
	return result, nil
}

// imapFailure is one IMAP error as a ProviderFailure. A refused login is AuthFailed (phase auth), so the
// token retry and needsSignIn apply to IMAP as to SMTP.
func imapFailure(ctx context.Context, err error, phase failure.Phase) *failure.ProviderFailure {
	switch {
	case errors.Is(err, context.Canceled) && ctx.Err() != nil:
		return &failure.ProviderFailure{Kind: failure.Cancelled, Phase: phase}
	case errors.Is(err, wire.ErrAuthentication):
		return &failure.ProviderFailure{Kind: failure.AuthFailed, Phase: failure.PhaseAuth}
	case errors.Is(err, wire.ErrUnsupported):
		return &failure.ProviderFailure{Kind: failure.MechanismUnavailable, Phase: failure.PhaseAuth}
	case errors.Is(err, wire.ErrTLS):
		return &failure.ProviderFailure{Kind: failure.TLS, Phase: failure.PhaseTLS}
	case errors.Is(err, wire.ErrResourceLimit):
		return &failure.ProviderFailure{Kind: failure.ResourceLimit, Phase: phase}
	case errors.Is(err, context.DeadlineExceeded) || netfailure.KindOf(err) == netfailure.Timeout:
		return &failure.ProviderFailure{Kind: failure.Timeout, Phase: phase}
	case errors.Is(err, wire.ErrUnavailable):
		return &failure.ProviderFailure{Kind: failure.Unavailable, Phase: phase}
	}
	failed := &failure.ProviderFailure{Kind: failure.Rejected, Phase: phase}
	if code := wire.ResponseCode(err); code != "" {
		failed.Message = code
	}
	return failed
}

func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	address, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && address.IsLoopback()
}

// WithIMAPCredential runs attempt with a registered account's IMAP credential (a password, or an OAuth access token
// with xoauth2 true), with the token retry of every other mailbox request: a token the server refused (attempt
// returns failure.AuthFailed) is dropped, refreshed and tried once more, and a refreshed token refused again marks
// the account needsSignIn. The device sync engine (core/engine/device) signs its sessions in with it. attempt's
// failure comes back as a *ProviderError; an unknown account is ErrUnknownAccount.
func (e *Engine) WithIMAPCredential(ctx context.Context, accountID string, attempt func(secret string, xoauth2 bool) *failure.ProviderFailure) error {
	entry := e.lookup(accountID)
	if entry == nil {
		return ErrUnknownAccount
	}
	return e.withCredential(ctx, entry, purposeIMAP, func(login credential) *failure.ProviderFailure {
		return attempt(login.secret, login.xoauth2)
	})
}

// verifyTLSConfig trusts only roots when the request carried anchors, else the provider connections' roots: the
// system's, and a test's certificates (provider.TLSConfig, the core's DebugTrustCertificate).
func verifyTLSConfig(roots *x509.CertPool) func(string) *tls.Config {
	if roots == nil {
		return provider.TLSConfig
	}
	return func(string) *tls.Config { return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots} }
}
