package provider

import "github.com/allhappy-labs/plainpost/services/core/host"

// providerProfile is the sole owner of fixed provider endpoint, credential,
// and Sent policy facts. Runtime and session validation consume this model;
// negotiated IMAP extensions are deliberately not represented here.
type providerProfile struct {
	IMAP           Endpoint
	SMTP           Endpoint
	Authentication AuthenticationKind
	SentPolicy     SentPolicy
	SecretKind     host.SecretKind
}

func fixedProfile(kind ProviderKind) (providerProfile, bool) {
	profile, ok := productionFixedProfile(kind)
	if ok {
		if endpoints, overridden := fixedEndpointOverride(kind); overridden {
			profile.IMAP, profile.SMTP = endpoints.imap, endpoints.smtp
		}
	}
	return profile, ok
}

func productionFixedProfile(kind ProviderKind) (providerProfile, bool) {
	switch kind {
	case ProviderGmail:
		return providerProfile{
			IMAP: Endpoint{Host: "imap.gmail.com", Port: 993, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "smtp.gmail.com", Port: 587, Security: TransportSTARTTLS},
			Authentication: AuthenticationOAuthBearer, SentPolicy: SentProviderManaged, SecretKind: host.SecretKindProviderOAuthCredential,
		}, true
	case ProviderICloud:
		return providerProfile{
			IMAP: Endpoint{Host: "imap.mail.me.com", Port: 993, Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "smtp.mail.me.com", Port: 587, Security: TransportSTARTTLS},
			Authentication: AuthenticationAppPassword, SentPolicy: SentAppendRequired, SecretKind: host.SecretKindProviderPassword,
		}, true
	default:
		return providerProfile{}, false
	}
}

func profileFor(config SessionConfig) providerProfile {
	if profile, ok := fixedProfile(config.Provider); ok {
		if config.Provider == ProviderGmail && config.GmailAuthentication == GmailAppPassword {
			// The same Gmail endpoints and Sent policy; LOGIN and AUTH PLAIN
			// with the app password instead of XOAUTH2.
			profile.Authentication, profile.SecretKind = AuthenticationAppPassword, host.SecretKindProviderPassword
		}
		return profile
	}
	kind := host.SecretKindProviderPassword
	if config.usesMicrosoftOAuth() {
		kind = host.SecretKindProviderOAuthCredential
	}
	return providerProfile{IMAP: config.Generic.IMAP, SMTP: config.Generic.SMTP, Authentication: config.Generic.Authentication, SentPolicy: config.Generic.SentPolicy, SecretKind: kind}
}

// CatalogProvider is one provider of the account setup catalog: the providers
// whose servers the apps know without asking the network. Detection
// (core/provider/autoconfig) routes an address to one of them by its domain or
// its MX hosts. It is not a ProviderKind: the Node's sessions know only gmail,
// icloud and generic, and a catalog entry changes none of them.
type CatalogProvider string

const (
	CatalogGmail      CatalogProvider = "gmail"
	CatalogMicrosoft  CatalogProvider = "microsoft"
	CatalogICloud     CatalogProvider = "icloud"
	CatalogYahoo      CatalogProvider = "yahoo"
	CatalogAOL        CatalogProvider = "aol"
	CatalogFastmail   CatalogProvider = "fastmail"
	CatalogProton     CatalogProvider = "proton"
	CatalogPurelymail CatalogProvider = "purelymail"
)

// CatalogProfile is a catalog provider's fixed servers. Gmail's and iCloud's
// are the fixed profiles above, Microsoft's are microsoftEndpoints' (both
// without test overrides). Proton's are Proton Mail Bridge's defaults on this
// device (cleartext over loopback). SentMailbox is empty where the apps fix
// none (Proton, Purelymail).
type CatalogProfile struct {
	Provider    CatalogProvider
	Name        string
	IMAP        Endpoint
	SMTP        Endpoint
	SentMailbox string
}

// CatalogProviders lists the catalog in a fixed order.
func CatalogProviders() []CatalogProvider {
	return []CatalogProvider{CatalogGmail, CatalogMicrosoft, CatalogICloud, CatalogYahoo, CatalogAOL, CatalogFastmail, CatalogProton, CatalogPurelymail}
}

// CatalogProfileFor is the catalog entry of provider.
func CatalogProfileFor(provider CatalogProvider) (CatalogProfile, bool) {
	implicit := func(host string, port uint16) Endpoint {
		return Endpoint{Host: host, Port: port, Security: TransportImplicitTLS}
	}
	starttls := func(host string, port uint16) Endpoint {
		return Endpoint{Host: host, Port: port, Security: TransportSTARTTLS}
	}
	fixed := func(kind ProviderKind, name, sent string) (CatalogProfile, bool) {
		profile, _ := productionFixedProfile(kind)
		return CatalogProfile{Provider: provider, Name: name, IMAP: profile.IMAP, SMTP: profile.SMTP, SentMailbox: sent}, true
	}
	switch provider {
	case CatalogGmail:
		return fixed(ProviderGmail, "Gmail", "[Gmail]/Sent Mail")
	case CatalogICloud:
		return fixed(ProviderICloud, "iCloud", "Sent Messages")
	case CatalogMicrosoft:
		return CatalogProfile{Provider: provider, Name: "Outlook",
			IMAP: implicit("outlook.office365.com", 993), SMTP: starttls("smtp.office365.com", 587), SentMailbox: "Sent Items"}, true
	case CatalogYahoo:
		return CatalogProfile{Provider: provider, Name: "Yahoo",
			IMAP: implicit("imap.mail.yahoo.com", 993), SMTP: implicit("smtp.mail.yahoo.com", 465), SentMailbox: "Sent"}, true
	case CatalogAOL:
		return CatalogProfile{Provider: provider, Name: "AOL",
			IMAP: implicit("imap.aol.com", 993), SMTP: implicit("smtp.aol.com", 465), SentMailbox: "Sent"}, true
	case CatalogFastmail:
		return CatalogProfile{Provider: provider, Name: "Fastmail",
			IMAP: implicit("imap.fastmail.com", 993), SMTP: implicit("smtp.fastmail.com", 465), SentMailbox: "Sent"}, true
	case CatalogProton:
		return CatalogProfile{Provider: provider, Name: "Proton Mail",
			IMAP: Endpoint{Host: "127.0.0.1", Port: 1143, Security: TransportLoopbackFixture},
			SMTP: Endpoint{Host: "127.0.0.1", Port: 1025, Security: TransportLoopbackFixture}}, true
	case CatalogPurelymail:
		return CatalogProfile{Provider: provider, Name: "Purelymail",
			IMAP: implicit("imap.purelymail.com", 993), SMTP: implicit("smtp.purelymail.com", 465)}, true
	default:
		return CatalogProfile{}, false
	}
}
