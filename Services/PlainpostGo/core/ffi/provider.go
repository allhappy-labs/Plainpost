package ffi

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/core/provider/nosigpipe"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/autoconfig"
	providerfailure "github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/provider/systemdns"
)

// The provider requests (Spec A phase 3, docs/plans/2026-11-07-core-phase3-provider-plan.md): SMTP
// submission, Graph sendMail, the OAuth token/profile/verify calls and provider detection, each a
// stateless core/provider entry point that carries its own credential. They're network requests:
// submit only (pp_core_call never does network I/O), each bounded by its timeoutSeconds, cancelled
// by CancelSubmit or Close.

// readerNetworkAllowList is the role allow-list (plan, "Changes to the spec" #4): the network
// requests a reader core may submit. The Mac app's reader core does provider detection and the
// Google sign-in's code exchange and identity check in-process; every other network request (a
// send, a refresh, Microsoft's verify) runs in a writer core. A test pins the list.
var readerNetworkAllowList = map[string]bool{
	api.DetectProviderKind: true,
	api.OAuthExchangeKind:  true,
	api.GoogleProfileKind:  true,
}

// Each network request's timeout when it names none.
var defaultNetworkTimeouts = map[string]time.Duration{
	api.SendSMTPKind:        30 * time.Minute,
	api.SendGraphKind:       5 * time.Minute,
	api.OAuthExchangeKind:   40 * time.Second,
	api.OAuthRefreshKind:    40 * time.Second,
	api.GoogleProfileKind:   40 * time.Second,
	api.MicrosoftVerifyKind: 40 * time.Second,
	api.DetectProviderKind:  15 * time.Second,
	api.VerifyIMAPKind:      60 * time.Second,
}

const (
	// TmpDirName is the directory under Config.dataDir where the host puts message files over
	// inlineMessageMaximum (`<role>-<uuid>.eml`). The Mac app and service share the data
	// directory, so the role prefixes the name.
	TmpDirName = "tmp"
	// tmpFileMaximumAge: at open, the core deletes its role's leftover tmp files older than this.
	tmpFileMaximumAge = time.Hour
	// inlineMessageMaximum is the most bytes MessageBytes.inlineBase64 carries.
	inlineMessageMaximum = 64 << 10
	// messageFileMaximum is the most bytes a MessageBytes.path file may hold.
	messageFileMaximum = 64 << 20
)

// providerDeps is what the provider requests talk to. One core owns one transport: the OAuth,
// Graph and detection clients share it (detection's client only adds its HTTPS-only redirects and
// stage time box), so no request reaches net/http's environment-reading defaults.
type providerDeps struct {
	transport *http.Transport
	http      *http.Client
	detect    autoconfig.Deps
	// dial reaches an SMTP server; nil is a net.Dialer.
	dial func(ctx context.Context, network, address string) (net.Conn, error)
}

func newProviderDeps() providerDeps {
	transport := &http.Transport{
		Proxy:                 nil, // never the environment's
		DialContext:           nosigpipe.Dialer(net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   15 * time.Second,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return providerDeps{
		transport: transport,
		http:      &http.Client{Transport: transport},
		detect:    autoconfig.Deps{DNS: systemdns.Resolver{}, HTTP: autoconfig.NewHTTPClient(transport)},
	}
}

func (d providerDeps) close() {
	if d.transport != nil {
		d.transport.CloseIdleConnections()
	}
}

func init() {
	registerSubmit(submitSpec{Kind: api.SendSMTPKind, Has: func(r api.Request) bool { return r.SendSMTP != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchNetwork(ctx, request, api.SendSMTPKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.SendGraphKind, Has: func(r api.Request) bool { return r.SendGraph != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchNetwork(ctx, request, api.SendGraphKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.OAuthExchangeKind, Has: func(r api.Request) bool { return r.OAuthExchange != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchNetwork(ctx, request, api.OAuthExchangeKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.OAuthRefreshKind, Has: func(r api.Request) bool { return r.OAuthRefresh != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchNetwork(ctx, request, api.OAuthRefreshKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.GoogleProfileKind, Has: func(r api.Request) bool { return r.GoogleProfile != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchNetwork(ctx, request, api.GoogleProfileKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.MicrosoftVerifyKind, Has: func(r api.Request) bool { return r.MicrosoftVerify != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchNetwork(ctx, request, api.MicrosoftVerifyKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.DetectProviderKind, Has: func(r api.Request) bool { return r.DetectProvider != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchNetwork(ctx, request, api.DetectProviderKind, submitted)
		},
	})
	registerSubmit(submitSpec{Kind: api.VerifyIMAPKind, Has: func(r api.Request) bool { return r.VerifyIMAP != nil },
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			return c.dispatchNetwork(ctx, request, api.VerifyIMAPKind, submitted)
		},
	})
}

func requestTimeout(request api.Request, kind string) time.Duration {
	var seconds *int64
	switch {
	case request.SendSMTP != nil:
		seconds = request.SendSMTP.TimeoutSeconds
	case request.SendGraph != nil:
		seconds = request.SendGraph.TimeoutSeconds
	case request.OAuthExchange != nil:
		seconds = request.OAuthExchange.TimeoutSeconds
	case request.OAuthRefresh != nil:
		seconds = request.OAuthRefresh.TimeoutSeconds
	case request.GoogleProfile != nil:
		seconds = request.GoogleProfile.TimeoutSeconds
	case request.MicrosoftVerify != nil:
		seconds = request.MicrosoftVerify.TimeoutSeconds
	case request.DetectProvider != nil:
		seconds = request.DetectProvider.TimeoutSeconds
	case request.VerifyIMAP != nil:
		seconds = request.VerifyIMAP.TimeoutSeconds
	}
	if seconds != nil {
		return time.Duration(*seconds) * time.Second
	}
	return defaultNetworkTimeouts[kind]
}

// dispatchNetwork answers one network request: refused on call and, outside the allow-list, on a
// reader; otherwise run under ctx (the submit's, cancelled by CancelSubmit and Close) and the
// request's timeout.
func (c *core) dispatchNetwork(ctx context.Context, request api.Request, kind string, submitted bool) api.ResponseEnvelope {
	if !submitted {
		return errorResponse(api.CoreErrorCodeUnsupportedRequest, kind+" does network I/O: it's submit only, pp_core_call never does")
	}
	if c.config.Role == api.CoreRoleReader && !readerNetworkAllowList[kind] {
		return errorResponse(api.CoreErrorCodeForbidden, "a reader core doesn't submit "+kind+": it runs in the writer core")
	}
	if ctx == nil {
		ctx = c.ctx
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout(request, kind))
	defer cancel()
	switch {
	case request.VerifyIMAP != nil:
		return c.verifyIMAP(ctx, *request.VerifyIMAP)
	// The account forms (decision 12): credentials through the SecretStore. The inline forms below stay until
	// the apps switch (P4-f) and go in P4-g.
	case request.SendSMTP != nil && request.SendSMTP.AccountID != nil:
		return c.sendAccountSMTP(ctx, *request.SendSMTP)
	case request.SendGraph != nil && request.SendGraph.AccountID != nil:
		return c.sendAccountGraph(ctx, *request.SendGraph)
	case request.OAuthRefresh != nil && request.OAuthRefresh.AccountID != nil:
		return c.refreshAccount(ctx, *request.OAuthRefresh)
	case request.SendSMTP != nil:
		return c.sendSMTP(ctx, *request.SendSMTP)
	case request.SendGraph != nil:
		return c.sendGraph(ctx, *request.SendGraph)
	case request.OAuthExchange != nil:
		r := request.OAuthExchange
		tokens, f := provider.OAuthExchange(ctx, c.provider.http, provider.OAuthExchangeRequest{
			Provider: provider.OAuthProvider(r.Provider), Code: r.Code, Verifier: r.Verifier, RedirectURI: r.RedirectURI,
			ClientID: r.ClientID, ClientSecret: optionalBytes(r.ClientSecret), Scope: deref(r.Scope),
		})
		return tokensResponse(tokens, f)
	case request.OAuthRefresh != nil:
		r := request.OAuthRefresh
		resource := provider.MicrosoftResource("")
		if r.Resource != nil {
			resource = provider.MicrosoftResource(*r.Resource)
		}
		tokens, f := provider.OAuthRefresh(ctx, c.provider.http, provider.OAuthRefreshRequest{
			Provider: provider.OAuthProvider(r.Provider), RefreshToken: deref(r.RefreshToken), ClientID: deref(r.ClientID),
			ClientSecret: optionalBytes(r.ClientSecret), Scope: deref(r.Scope), Resource: resource,
		})
		return tokensResponse(tokens, f)
	case request.GoogleProfile != nil:
		address, f := provider.GoogleProfile(ctx, c.provider.http, request.GoogleProfile.AccessToken)
		if f != nil {
			return providerFailureResponse(f)
		}
		return okResponse(api.Result{GoogleProfileResult: &api.GoogleProfileResult{EmailAddress: address}})
	case request.MicrosoftVerify != nil:
		address, f := provider.MicrosoftVerify(ctx, c.provider.http, request.MicrosoftVerify.AccessToken)
		if f != nil {
			return providerFailureResponse(f)
		}
		return okResponse(api.Result{MicrosoftVerifyResult: &api.MicrosoftVerifyResult{EmailAddress: address}})
	case request.DetectProvider != nil:
		return c.detectProvider(ctx, *request.DetectProvider)
	}
	return errorResponse(api.CoreErrorCodeInvalidRequest, "the request names no kind this core handles")
}

func (c *core) sendSMTP(ctx context.Context, r api.SendSMTP) api.ResponseEnvelope {
	anchors, refused := c.testAnchors(r.TrustAnchorsDER)
	if refused != nil {
		return *refused
	}
	message, err := c.messageBytes(r.Message)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
	}
	defer clear(message)
	request := provider.SMTPSubmitRequest{
		Host: r.Endpoint.Host, Port: uint16(r.Endpoint.Port), Security: provider.SMTPSecurity(r.Endpoint.Security), // validated present
		From: r.Envelope.From, To: r.Envelope.To, Message: message,
		SMTPUTF8Required: r.SMTPUTF8Required != nil && *r.SMTPUTF8Required,
		TrustAnchorsDER:  anchors, DialContext: c.provider.dial,
	}
	switch {
	case r.Auth == nil:
		return errorResponse(api.CoreErrorCodeInvalidRequest, "auth names no mechanism")
	case r.Auth.SubmitAuthPlain != nil:
		request.Mechanism, request.Username, request.Secret = provider.SMTPAuthPlain, r.Auth.SubmitAuthPlain.Username, r.Auth.SubmitAuthPlain.Password
	case r.Auth.SubmitAuthXOAuth2 != nil:
		request.Mechanism, request.Username, request.Secret = provider.SMTPAuthXOAUTH2, r.Auth.SubmitAuthXOAuth2.Username, r.Auth.SubmitAuthXOAuth2.AccessToken
	default:
		return errorResponse(api.CoreErrorCodeInvalidRequest, "auth names no mechanism")
	}
	if t := r.Timeouts; t != nil {
		if t.CommandSeconds != nil {
			request.CommandTimeout = time.Duration(*t.CommandSeconds) * time.Second
		}
		if t.FinalReplySeconds != nil {
			request.FinalReplyTimeout = time.Duration(*t.FinalReplySeconds) * time.Second
		}
	}
	if request.DialContext == nil {
		connect := 30 * time.Second
		if request.CommandTimeout > 0 && request.CommandTimeout < connect {
			connect = request.CommandTimeout
		}
		request.DialContext = nosigpipe.Dialer(net.Dialer{Timeout: connect}).DialContext
	}
	result, f := provider.SubmitSMTP(ctx, request)
	if f != nil {
		return providerFailureResponse(f)
	}
	return okResponse(api.Result{SendSMTPResult: &api.SendSMTPResult{
		FinalReply: truncate(result.FinalReply, api.SendSMTPResultFinalReplyMaxLength), SMTPUTF8: result.SMTPUTF8,
	}})
}

func (c *core) sendGraph(ctx context.Context, r api.SendGraph) api.ResponseEnvelope {
	message, err := c.messageBytes(r.Message)
	if err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, err.Error())
	}
	defer clear(message)
	result, f := provider.SendGraph(ctx, c.provider.http, provider.GraphSendRequest{
		AccessToken: deref(r.AccessToken), Message: message, SaveToSentItems: r.SaveToSentItems,
	})
	if f != nil {
		return providerFailureResponse(f)
	}
	return graphResultResponse(result)
}

func graphResultResponse(result provider.GraphSendResult) api.ResponseEnvelope {
	answer := &api.SendGraphResult{Status: int64(result.Status), RequestWritten: result.RequestWritten}
	if result.RetryAfterSeconds > 0 {
		seconds := min(result.RetryAfterSeconds, api.SendGraphResultRetryAfterSecondsMaximum)
		answer.RetryAfterSeconds = &seconds
	}
	return okResponse(api.Result{SendGraphResult: answer})
}

func (c *core) detectProvider(ctx context.Context, r api.DetectProvider) api.ResponseEnvelope {
	profile, found, err := autoconfig.Detect(ctx, r.Email, c.provider.detect)
	if err != nil {
		kind := providerfailure.Timeout
		if errors.Is(err, context.Canceled) {
			kind = providerfailure.Cancelled
		}
		return providerFailureResponse(&providerfailure.ProviderFailure{Kind: kind})
	}
	return okResponse(api.Result{DetectProviderResult: &api.DetectProviderResult{Found: found, Profile: apiProfile(profile)}})
}

// detectProviderScripted is DetectProvider against a Protocol/autoconfig-v1 detection.json case's
// scripted world (DebugDetectProviderScripted, debugHooks only): nothing reaches the network.
func (c *core) detectProviderScripted(ctx context.Context, r api.DebugDetectProviderScripted) api.ResponseEnvelope {
	input, err := autoconfig.ParseScriptedCase([]byte(r.CaseJSON))
	if err != nil {
		return errorResponse(api.CoreErrorCodeInvalidRequest, "caseJSON: "+err.Error())
	}
	result, err := autoconfig.DetectScripted(ctx, input)
	if err != nil {
		return providerFailureResponse(&providerfailure.ProviderFailure{Kind: providerfailure.Cancelled})
	}
	return okResponse(api.Result{DebugDetectProviderScriptedResult: &api.DebugDetectProviderScriptedResult{
		Found: result.Found, Profile: apiProfile(result.Profile),
		DnsQueries: result.DNSQueries, HTTPRequests: result.HTTPRequests,
	}})
}

func apiProfile(p autoconfig.Profile) api.ProviderProfile {
	out := api.ProviderProfile{
		Route: api.SetupRoute(p.Route),
		Settings: api.ProviderSettings{
			IMAP:     apiEndpoint(p.Settings.IMAP),
			SMTP:     apiEndpoint(p.Settings.SMTP),
			Username: api.UsernameTemplate(p.Settings.Username),
		},
	}
	if p.Provider != "" {
		value := api.CatalogProvider(p.Provider)
		out.Provider = &value
	}
	out.Workspace = optionalTrue(p.Workspace)
	out.Business = optionalTrue(p.Business)
	out.AsksForICloudAddress = optionalTrue(p.AsksForICloudAddress)
	if p.ProviderName != "" {
		name := truncate(p.ProviderName, api.ProviderProfileProviderNameMaxLength)
		out.ProviderName = &name
	}
	if p.SentMailbox != "" {
		mailbox := truncate(p.SentMailbox, api.ProviderProfileSentMailboxMaxLength)
		out.SentMailbox = &mailbox
	}
	return out
}

func apiEndpoint(e autoconfig.Endpoint) api.ProviderEndpoint {
	return api.ProviderEndpoint{Host: e.Host, Port: int64(e.Port), Security: api.SocketSecurity(e.Security)}
}

func tokensResponse(tokens provider.OAuthTokens, f *providerfailure.ProviderFailure) api.ResponseEnvelope {
	if f != nil {
		return providerFailureResponse(f)
	}
	scopes := tokens.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	answer := &api.OAuthTokens{AccessToken: tokens.AccessToken, TokenType: tokens.TokenType, ExpiresAtUnixSeconds: max(tokens.ExpiresAt.Unix(), 0), Scopes: scopes}
	if tokens.RefreshToken != "" {
		refresh := tokens.RefreshToken
		answer.RefreshToken = &refresh
	}
	return okResponse(api.Result{OAuthTokens: answer})
}

// providerFailureResponse is a provider's refusal: a provider_failure error carrying the facts.
func providerFailureResponse(f *providerfailure.ProviderFailure) api.ResponseEnvelope {
	response := errorResponse(api.CoreErrorCodeProviderFailure, f.Error())
	response.Error.ProviderFailure = apiFailure(f)
	return response
}

// apiFailure is f within the schema's bounds: a zero fact is absent, the reply text is cut to
// its maximum.
func apiFailure(f *providerfailure.ProviderFailure) *api.ProviderFailure {
	out := &api.ProviderFailure{Kind: api.ProviderFailureKind(f.Kind)}
	if f.Phase != "" {
		phase := api.ProviderFailurePhase(f.Phase)
		out.Phase = &phase
	}
	if f.SMTPCode >= api.ProviderFailureSMTPCodeMinimum && f.SMTPCode <= api.ProviderFailureSMTPCodeMaximum {
		code := int64(f.SMTPCode)
		out.SMTPCode = &code
	}
	if f.EnhancedCode != "" && len(f.EnhancedCode) <= api.ProviderFailureEnhancedCodeMaxLength {
		enhanced := f.EnhancedCode
		out.EnhancedCode = &enhanced
	}
	if f.Address != "" && utf8.RuneCountInString(f.Address) <= api.ProviderFailureAddressMaxLength {
		address := f.Address
		out.Address = &address
	}
	if f.HTTPStatus >= api.ProviderFailureHTTPStatusMinimum && f.HTTPStatus <= api.ProviderFailureHTTPStatusMaximum {
		status := int64(f.HTTPStatus)
		out.HTTPStatus = &status
	}
	if f.RequestWritten {
		written := true
		out.RequestWritten = &written
	}
	if f.RetryAfterSeconds > 0 {
		seconds := min(f.RetryAfterSeconds, api.ProviderFailureRetryAfterSecondsMaximum)
		out.RetryAfterSeconds = &seconds
	}
	if f.Message != "" {
		message := truncate(f.Message, api.ProviderFailureMessageMaxLength)
		out.Message = &message
	}
	return out
}

// messageBytes reads a request's message: inline, or from the host's file in <dataDir>/tmp/.
func (c *core) messageBytes(m api.MessageBytes) ([]byte, error) {
	if (m.InlineBase64 == nil) == (m.Path == nil) {
		return nil, errors.New("message carries exactly one of inlineBase64 and path")
	}
	if m.InlineBase64 != nil {
		message, err := base64.StdEncoding.DecodeString(*m.InlineBase64)
		if err != nil {
			return nil, errors.New("message.inlineBase64 isn't base64")
		}
		if len(message) == 0 || len(message) > inlineMessageMaximum {
			return nil, fmt.Errorf("an inline message is 1…%d bytes; a larger one goes through a tmp file", inlineMessageMaximum)
		}
		return message, nil
	}
	return c.readMessageFile(*m.Path)
}

// readMessageFile reads a message file the host put in <dataDir>/tmp/. Anything else is refused:
// a path elsewhere (.. included), a file in a subdirectory, a name without this core's role
// prefix, a symlink (the file, or tmp itself), anything but a regular file, and a file swapped
// between the check and the open.
func (c *core) readMessageFile(path string) ([]byte, error) {
	refused := errors.New("message.path must name a regular file directly inside <dataDir>/tmp/, named <role>-…")
	tmp := filepath.Join(filepath.Clean(c.config.DataDir), TmpDirName)
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Dir(path) != tmp ||
		!strings.HasPrefix(filepath.Base(path), string(c.config.Role)+"-") {
		return nil, refused
	}
	if info, err := os.Lstat(tmp); err != nil || !info.IsDir() {
		return nil, refused
	}
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() {
		return nil, refused
	}
	if before.Size() > messageFileMaximum {
		return nil, fmt.Errorf("a message file is at most %d bytes", messageFileMaximum)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, refused
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return nil, refused
	}
	message, err := io.ReadAll(io.LimitReader(file, messageFileMaximum+1))
	if err != nil {
		return nil, errors.New("reading the message file failed")
	}
	if len(message) == 0 || len(message) > messageFileMaximum {
		return nil, fmt.Errorf("a message file is 1…%d bytes", messageFileMaximum)
	}
	return message, nil
}

// prepareTmpDir makes <dataDir>/tmp (when it's missing) and deletes this role's files there that
// are older than an hour: leftovers of a host that died mid-call. Only regular files named
// <role>-… are touched; failures are ignored (the directory is the host's too).
func prepareTmpDir(dataDir string, role api.CoreRole, now time.Time) {
	tmp := filepath.Join(dataDir, TmpDirName)
	if err := os.Mkdir(tmp, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return
	}
	if info, err := os.Lstat(tmp); err != nil || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return
	}
	prefix := string(role) + "-"
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), prefix) || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err == nil && now.Sub(info.ModTime()) > tmpFileMaximumAge {
			_ = os.Remove(filepath.Join(tmp, entry.Name()))
		}
	}
}

// validateNetworkRequest enforces the provider requests' schema bounds the generated decoder
// doesn't check.
func validateNetworkRequest(request api.Request) error {
	var problems []error
	text := func(name, value string, minimum, maximum int) {
		if n := utf8.RuneCountInString(value); n < minimum || n > maximum {
			problems = append(problems, fmt.Errorf("%s is %d characters, outside %d…%d", name, n, minimum, maximum))
		}
	}
	optionalText := func(name string, value *string, minimum, maximum int) {
		if value != nil {
			text(name, *value, minimum, maximum)
		}
	}
	number := func(name string, value *int64, minimum, maximum int64) {
		if value != nil && (*value < minimum || *value > maximum) {
			problems = append(problems, fmt.Errorf("%s %d is outside %d…%d", name, *value, minimum, maximum))
		}
	}
	known := func(name string, ok bool) {
		if !ok {
			problems = append(problems, fmt.Errorf("%s isn't a value this core knows", name))
		}
	}
	message := func(m api.MessageBytes) {
		optionalText("message.inlineBase64", m.InlineBase64, 0, api.MessageBytesInlineBase64MaxLength)
		optionalText("message.path", m.Path, api.MessageBytesPathMinLength, api.MessageBytesPathMaxLength)
	}
	switch {
	case request.CancelSubmit != nil:
		callID := request.CancelSubmit.CallID
		number("callID", &callID, api.CancelSubmitCallIDMinimum, api.CancelSubmitCallIDMaximum)
	case request.SendSMTP != nil:
		r := request.SendSMTP
		// Exactly one form: inline (endpoint and auth) or accountID.
		switch {
		case r.AccountID != nil && r.Endpoint == nil && r.Auth == nil:
			optionalText("accountID", r.AccountID, api.SendSMTPAccountIDMinLength, api.SendSMTPAccountIDMaxLength)
		case r.AccountID == nil && r.Endpoint != nil && r.Auth != nil:
			text("endpoint.host", r.Endpoint.Host, api.SubmitEndpointHostMinLength, api.SubmitEndpointHostMaxLength)
			port := r.Endpoint.Port
			number("endpoint.port", &port, api.SubmitEndpointPortMinimum, api.SubmitEndpointPortMaximum)
			known("endpoint.security", r.Endpoint.Security.Known())
		default:
			problems = append(problems, errors.New("SendSMTP names either endpoint and auth or accountID"))
		}
		switch {
		case r.Auth == nil:
		case r.Auth.SubmitAuthPlain != nil:
			text("auth.username", r.Auth.SubmitAuthPlain.Username, api.SubmitAuthPlainUsernameMinLength, api.SubmitAuthPlainUsernameMaxLength)
			text("auth.password", r.Auth.SubmitAuthPlain.Password, api.SubmitAuthPlainPasswordMinLength, api.SubmitAuthPlainPasswordMaxLength)
		case r.Auth.SubmitAuthXOAuth2 != nil:
			text("auth.username", r.Auth.SubmitAuthXOAuth2.Username, api.SubmitAuthXOAuth2UsernameMinLength, api.SubmitAuthXOAuth2UsernameMaxLength)
			text("auth.accessToken", r.Auth.SubmitAuthXOAuth2.AccessToken, api.SubmitAuthXOAuth2AccessTokenMinLength, api.SubmitAuthXOAuth2AccessTokenMaxLength)
		}
		text("envelope.from", r.Envelope.From, api.SubmitEnvelopeFromMinLength, api.SubmitEnvelopeFromMaxLength)
		if n := len(r.Envelope.To); n < api.SubmitEnvelopeToMinItems || n > api.SubmitEnvelopeToMaxItems {
			problems = append(problems, fmt.Errorf("envelope.to has %d recipients, outside %d…%d", n, api.SubmitEnvelopeToMinItems, api.SubmitEnvelopeToMaxItems))
		}
		for _, to := range r.Envelope.To {
			text("envelope.to[]", to, api.SubmitEnvelopeToItemMinLength, api.SubmitEnvelopeToItemMaxLength)
		}
		message(r.Message)
		if t := r.Timeouts; t != nil {
			number("timeouts.commandSeconds", t.CommandSeconds, api.SubmitTimeoutsCommandSecondsMinimum, api.SubmitTimeoutsCommandSecondsMaximum)
			number("timeouts.finalReplySeconds", t.FinalReplySeconds, api.SubmitTimeoutsFinalReplySecondsMinimum, api.SubmitTimeoutsFinalReplySecondsMaximum)
		}
		if n := len(r.TrustAnchorsDER); n > api.SendSMTPTrustAnchorsDERMaxItems {
			problems = append(problems, fmt.Errorf("trustAnchorsDER has %d certificates, over %d", n, api.SendSMTPTrustAnchorsDERMaxItems))
		}
		for _, anchor := range r.TrustAnchorsDER {
			text("trustAnchorsDER[]", anchor, api.SendSMTPTrustAnchorsDERItemMinLength, api.SendSMTPTrustAnchorsDERItemMaxLength)
		}
		number("timeoutSeconds", r.TimeoutSeconds, api.SendSMTPTimeoutSecondsMinimum, api.SendSMTPTimeoutSecondsMaximum)
	case request.SendGraph != nil:
		r := request.SendGraph
		if (r.AccessToken == nil) == (r.AccountID == nil) {
			problems = append(problems, errors.New("SendGraph names either accessToken or accountID"))
		}
		optionalText("accessToken", r.AccessToken, api.SendGraphAccessTokenMinLength, api.SendGraphAccessTokenMaxLength)
		optionalText("accountID", r.AccountID, api.SendGraphAccountIDMinLength, api.SendGraphAccountIDMaxLength)
		message(r.Message)
		number("timeoutSeconds", r.TimeoutSeconds, api.SendGraphTimeoutSecondsMinimum, api.SendGraphTimeoutSecondsMaximum)
	case request.OAuthExchange != nil:
		r := request.OAuthExchange
		known("provider", r.Provider.Known())
		text("code", r.Code, api.OAuthExchangeCodeMinLength, api.OAuthExchangeCodeMaxLength)
		text("verifier", r.Verifier, api.OAuthExchangeVerifierMinLength, api.OAuthExchangeVerifierMaxLength)
		text("redirectURI", r.RedirectURI, api.OAuthExchangeRedirectURIMinLength, api.OAuthExchangeRedirectURIMaxLength)
		text("clientID", r.ClientID, api.OAuthExchangeClientIDMinLength, api.OAuthExchangeClientIDMaxLength)
		optionalText("clientSecret", r.ClientSecret, api.OAuthExchangeClientSecretMinLength, api.OAuthExchangeClientSecretMaxLength)
		optionalText("scope", r.Scope, api.OAuthExchangeScopeMinLength, api.OAuthExchangeScopeMaxLength)
		number("timeoutSeconds", r.TimeoutSeconds, api.OAuthExchangeTimeoutSecondsMinimum, api.OAuthExchangeTimeoutSecondsMaximum)
	case request.OAuthRefresh != nil:
		r := request.OAuthRefresh
		known("provider", r.Provider.Known())
		if r.Resource != nil {
			known("resource", r.Resource.Known())
		}
		switch {
		case r.AccountID != nil && r.RefreshToken == nil && r.ClientID == nil && r.ClientSecret == nil && r.Scope == nil:
			optionalText("accountID", r.AccountID, api.OAuthRefreshAccountIDMinLength, api.OAuthRefreshAccountIDMaxLength)
		case r.AccountID == nil && r.RefreshToken != nil && r.ClientID != nil:
		default:
			problems = append(problems, errors.New("OAuthRefresh names either refreshToken and clientID or accountID (with no client or scope of its own)"))
		}
		optionalText("refreshToken", r.RefreshToken, api.OAuthRefreshRefreshTokenMinLength, api.OAuthRefreshRefreshTokenMaxLength)
		optionalText("clientID", r.ClientID, api.OAuthRefreshClientIDMinLength, api.OAuthRefreshClientIDMaxLength)
		optionalText("clientSecret", r.ClientSecret, api.OAuthRefreshClientSecretMinLength, api.OAuthRefreshClientSecretMaxLength)
		optionalText("scope", r.Scope, api.OAuthRefreshScopeMinLength, api.OAuthRefreshScopeMaxLength)
		number("timeoutSeconds", r.TimeoutSeconds, api.OAuthRefreshTimeoutSecondsMinimum, api.OAuthRefreshTimeoutSecondsMaximum)
	case request.GoogleProfile != nil:
		r := request.GoogleProfile
		text("accessToken", r.AccessToken, api.GoogleProfileAccessTokenMinLength, api.GoogleProfileAccessTokenMaxLength)
		number("timeoutSeconds", r.TimeoutSeconds, api.GoogleProfileTimeoutSecondsMinimum, api.GoogleProfileTimeoutSecondsMaximum)
	case request.MicrosoftVerify != nil:
		r := request.MicrosoftVerify
		text("accessToken", r.AccessToken, api.MicrosoftVerifyAccessTokenMinLength, api.MicrosoftVerifyAccessTokenMaxLength)
		number("timeoutSeconds", r.TimeoutSeconds, api.MicrosoftVerifyTimeoutSecondsMinimum, api.MicrosoftVerifyTimeoutSecondsMaximum)
	case request.DebugStartSMTPFixture != nil:
		r := request.DebugStartSMTPFixture
		text("username", r.Username, api.DebugStartSMTPFixtureUsernameMinLength, api.DebugStartSMTPFixtureUsernameMaxLength)
		text("secret", r.Secret, api.DebugStartSMTPFixtureSecretMinLength, api.DebugStartSMTPFixtureSecretMaxLength)
	case request.DebugSMTPFixtureReport != nil:
		fixtureID := request.DebugSMTPFixtureReport.FixtureID
		number("fixtureID", &fixtureID, api.DebugSMTPFixtureReportFixtureIDMinimum, api.DebugSMTPFixtureReportFixtureIDMaximum)
	case request.DebugDetectProviderScripted != nil:
		r := request.DebugDetectProviderScripted
		text("caseJSON", r.CaseJSON, api.DebugDetectProviderScriptedCaseJSONMinLength, api.DebugDetectProviderScriptedCaseJSONMaxLength)
	case request.RegisterAccount != nil:
		r := request.RegisterAccount
		text("accountID", r.AccountID, api.RegisterAccountAccountIDMinLength, api.RegisterAccountAccountIDMaxLength)
		text("email", r.Email, api.RegisterAccountEmailMinLength, api.RegisterAccountEmailMaxLength)
		text("username", r.Username, api.RegisterAccountUsernameMinLength, api.RegisterAccountUsernameMaxLength)
		known("authKind", r.AuthKind.Known())
		text("servers.imap.host", r.Servers.IMAP.Host, api.ProviderEndpointHostMinLength, api.ProviderEndpointHostMaxLength)
		imapPort := r.Servers.IMAP.Port
		number("servers.imap.port", &imapPort, api.ProviderEndpointPortMinimum, api.ProviderEndpointPortMaximum)
		known("servers.imap.security", r.Servers.IMAP.Security.Known())
		text("servers.smtp.host", r.Servers.SMTP.Host, api.SubmitEndpointHostMinLength, api.SubmitEndpointHostMaxLength)
		smtpPort := r.Servers.SMTP.Port
		number("servers.smtp.port", &smtpPort, api.SubmitEndpointPortMinimum, api.SubmitEndpointPortMaximum)
		known("servers.smtp.security", r.Servers.SMTP.Security.Known())
		for _, ref := range []*api.SecretRef{r.SecretRefs.IMAPPassword, r.SecretRefs.SMTPPassword, r.SecretRefs.RefreshToken} {
			if ref != nil {
				text("secretRefs[].accountID", ref.AccountID, api.SecretRefAccountIDMinLength, api.SecretRefAccountIDMaxLength)
				known("secretRefs[].kind", ref.Kind.Known())
			}
		}
		if o := r.OauthClient; o != nil {
			text("oauthClient.clientID", o.ClientID, api.OAuthClientClientIDMinLength, api.OAuthClientClientIDMaxLength)
			optionalText("oauthClient.clientSecret", o.ClientSecret, api.OAuthClientClientSecretMinLength, api.OAuthClientClientSecretMaxLength)
		}
	case request.RemoveAccount != nil:
		r := request.RemoveAccount
		text("accountID", r.AccountID, api.RemoveAccountAccountIDMinLength, api.RemoveAccountAccountIDMaxLength)
	case request.VerifyIMAP != nil:
		r := request.VerifyIMAP
		optionalText("accountID", r.AccountID, api.VerifyIMAPAccountIDMinLength, api.VerifyIMAPAccountIDMaxLength)
		if e := r.Endpoint; e != nil {
			text("endpoint.host", e.Host, api.ProviderEndpointHostMinLength, api.ProviderEndpointHostMaxLength)
			port := e.Port
			number("endpoint.port", &port, api.ProviderEndpointPortMinimum, api.ProviderEndpointPortMaximum)
			known("endpoint.security", e.Security.Known())
		}
		if a := r.Auth; a != nil {
			switch {
			case a.SubmitAuthPlain != nil:
				text("auth.username", a.SubmitAuthPlain.Username, api.SubmitAuthPlainUsernameMinLength, api.SubmitAuthPlainUsernameMaxLength)
				text("auth.password", a.SubmitAuthPlain.Password, api.SubmitAuthPlainPasswordMinLength, api.SubmitAuthPlainPasswordMaxLength)
			case a.SubmitAuthXOAuth2 != nil:
				text("auth.username", a.SubmitAuthXOAuth2.Username, api.SubmitAuthXOAuth2UsernameMinLength, api.SubmitAuthXOAuth2UsernameMaxLength)
				text("auth.accessToken", a.SubmitAuthXOAuth2.AccessToken, api.SubmitAuthXOAuth2AccessTokenMinLength, api.SubmitAuthXOAuth2AccessTokenMaxLength)
			}
		}
		if n := len(r.TrustAnchorsDER); n > api.VerifyIMAPTrustAnchorsDERMaxItems {
			problems = append(problems, fmt.Errorf("trustAnchorsDER has %d certificates, over %d", n, api.VerifyIMAPTrustAnchorsDERMaxItems))
		}
		number("timeoutSeconds", r.TimeoutSeconds, api.VerifyIMAPTimeoutSecondsMinimum, api.VerifyIMAPTimeoutSecondsMaximum)
	case request.DebugHTTPFixtureReport != nil:
		fixtureID := request.DebugHTTPFixtureReport.FixtureID
		number("fixtureID", &fixtureID, api.DebugHTTPFixtureReportFixtureIDMinimum, api.DebugHTTPFixtureReportFixtureIDMaximum)
	case request.DetectProvider != nil:
		r := request.DetectProvider
		text("email", r.Email, api.DetectProviderEmailMinLength, api.DetectProviderEmailMaxLength)
		number("timeoutSeconds", r.TimeoutSeconds, api.DetectProviderTimeoutSecondsMinimum, api.DetectProviderTimeoutSecondsMaximum)
	}
	return errors.Join(problems...)
}

func optionalBytes(value *string) []byte {
	if value == nil {
		return nil
	}
	return []byte(*value)
}

func optionalTrue(value bool) *bool {
	if !value {
		return nil
	}
	return &value
}

// truncate cuts value to at most maximum characters.
func truncate(value string, maximum int) string {
	if utf8.RuneCountInString(value) <= maximum {
		return value
	}
	return string([]rune(value)[:maximum])
}
