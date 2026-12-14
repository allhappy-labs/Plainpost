package provider

import (
	"crypto/tls"
	"crypto/x509"
	"sync"
	"sync/atomic"
)

// Test seams for fakes outside this package (providertest). Production never
// calls them: the fixed endpoints stay imap.gmail.com/smtp.gmail.com,
// imap.mail.me.com/smtp.mail.me.com and outlook.office365.com/smtp.office365.com,
// and TLS trusts the system roots.

type fixedEndpoints struct{ imap, smtp Endpoint }

var fixedEndpointOverrides = struct {
	sync.RWMutex
	byKind map[ProviderKind]fixedEndpoints
}{byKind: map[ProviderKind]fixedEndpoints{}}

func fixedEndpointOverride(kind ProviderKind) (fixedEndpoints, bool) {
	fixedEndpointOverrides.RLock()
	defer fixedEndpointOverrides.RUnlock()
	endpoints, ok := fixedEndpointOverrides.byKind[kind]
	return endpoints, ok
}

// WithFixedEndpointsForTest points a fixed-profile provider kind (gmail,
// icloud) at other endpoints, such as a providertest.Server on loopback, until
// restore runs. Every other profile fact (authentication, Sent policy, secret
// kind) is unchanged. It panics for a kind without a fixed profile.
func WithFixedEndpointsForTest(kind ProviderKind, imap, smtp Endpoint) (restore func()) {
	if _, ok := productionFixedProfile(kind); !ok {
		panic("provider: " + string(kind) + " has no fixed endpoints")
	}
	fixedEndpointOverrides.Lock()
	previous, had := fixedEndpointOverrides.byKind[kind]
	fixedEndpointOverrides.byKind[kind] = fixedEndpoints{imap: imap, smtp: smtp}
	fixedEndpointOverrides.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			fixedEndpointOverrides.Lock()
			defer fixedEndpointOverrides.Unlock()
			if had {
				fixedEndpointOverrides.byKind[kind] = previous
			} else {
				delete(fixedEndpointOverrides.byKind, kind)
			}
		})
	}
}

// microsoftEndpointKey stores the Microsoft endpoint override beside the fixed
// kinds. It is no provider kind: a Microsoft account is generic.
const microsoftEndpointKey ProviderKind = "microsoft"

// WithMicrosoftEndpointsForTest points the Microsoft profile's fixed endpoints
// at other ones, such as a providertest.Server on loopback, until restore runs.
func WithMicrosoftEndpointsForTest(imap, smtp Endpoint) (restore func()) {
	fixedEndpointOverrides.Lock()
	previous, had := fixedEndpointOverrides.byKind[microsoftEndpointKey]
	fixedEndpointOverrides.byKind[microsoftEndpointKey] = fixedEndpoints{imap: imap, smtp: smtp}
	fixedEndpointOverrides.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			fixedEndpointOverrides.Lock()
			defer fixedEndpointOverrides.Unlock()
			if had {
				fixedEndpointOverrides.byKind[microsoftEndpointKey] = previous
			} else {
				delete(fixedEndpointOverrides.byKind, microsoftEndpointKey)
			}
		})
	}
}

// microsoftTokenEndpointOverride replaces the Microsoft token endpoint, for a
// fake outside this package.
var microsoftTokenEndpointOverride atomic.Pointer[string]

// WithMicrosoftTokenEndpointForTest sends Microsoft token calls to endpoint
// until restore runs.
func WithMicrosoftTokenEndpointForTest(endpoint string) (restore func()) {
	previous := microsoftTokenEndpointOverride.Swap(&endpoint)
	var once sync.Once
	return func() { once.Do(func() { microsoftTokenEndpointOverride.Store(previous) }) }
}

// microsoftGraphEndpointOverride replaces https://graph.microsoft.com, for a
// fake outside this package.
var microsoftGraphEndpointOverride atomic.Pointer[string]

// WithMicrosoftGraphEndpointForTest sends Microsoft Graph calls (/v1.0/me and
// /v1.0/me/sendMail) to endpoint, a base URL without a trailing slash, until
// restore runs.
func WithMicrosoftGraphEndpointForTest(endpoint string) (restore func()) {
	previous := microsoftGraphEndpointOverride.Swap(&endpoint)
	var once sync.Once
	return func() { once.Do(func() { microsoftGraphEndpointOverride.Store(previous) }) }
}

// testCertificates are extra trust anchors a fake provider in another package
// adds (TrustCertificateForTest). It is an immutable slice swapped atomically,
// so a session dialing concurrently never races with a fake starting.
var testCertificates atomic.Pointer[[]*x509.Certificate]

// TrustCertificateForTest makes provider IMAP and SMTP connections also trust
// certificate (a fake's certificate authority), on top of whatever roots they
// trust already, for the rest of the process. Adding the same certificate
// again is a no-op. The handshake is still verified against the endpoint host
// name. providertest calls it once per process.
func TrustCertificateForTest(certificate *x509.Certificate) {
	for {
		current := testCertificates.Load()
		var existing []*x509.Certificate
		if current != nil {
			existing = *current
		}
		for _, known := range existing {
			if known.Equal(certificate) {
				return
			}
		}
		next := append(append([]*x509.Certificate(nil), existing...), certificate)
		if testCertificates.CompareAndSwap(current, &next) {
			return
		}
	}
}

// TLSConfig is the TLS configuration of a provider connection to host outside this package (account setup's
// IMAP check, the core's provider HTTP): providerTLSConfig. In production it is the system roots; RootCAs is nil
// unless a test added a certificate (TrustCertificateForTest, the core's DebugTrustCertificate).
func TLSConfig(host string) *tls.Config { return providerTLSConfig(host) }

// providerTLSConfig is the TLS configuration every provider connection uses:
// runtimeTLSConfig (the system roots in production), plus any certificate a
// test fake added. Without one it is runtimeTLSConfig's answer unchanged.
func providerTLSConfig(host string) *tls.Config {
	config := runtimeTLSConfig(host)
	extra := testCertificates.Load()
	if config == nil || extra == nil || len(*extra) == 0 {
		return config
	}
	config = config.Clone()
	roots := config.RootCAs
	if roots == nil {
		system, err := x509.SystemCertPool()
		if err != nil || system == nil {
			system = x509.NewCertPool()
		}
		roots = system
	} else {
		roots = roots.Clone()
	}
	for _, certificate := range *extra {
		roots.AddCert(certificate)
	}
	config.RootCAs = roots
	return config
}
