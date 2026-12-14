package autoconfig

import (
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// The catalog's domains and MX hosts (MailProviderCatalog). The servers come
// from provider.CatalogProfileFor.
//
// googleDomains and microsoftDomains are also the apps' provider picker's
// (MailProviderCatalog.consumerRoute); both copies are pinned to
// Protocol/autoconfig-v1/fixtures/consumer-domains.json.

func suffixed(suffixes []string, prefix string) []string {
	out := make([]string, len(suffixes))
	for i, suffix := range suffixes {
		out[i] = prefix + "." + suffix
	}
	return out
}

func set(lists ...[]string) map[string]bool {
	out := map[string]bool{}
	for _, list := range lists {
		for _, item := range list {
			out[item] = true
		}
	}
	return out
}

var (
	googleDomains = set([]string{"gmail.com", "googlemail.com"})

	// Microsoft's consumer mail domains (Outlook.com).
	microsoftDomains = set(
		[]string{"outlook.com", "hotmail.com", "live.com", "msn.com", "passport.com", "windowslive.com"},
		suffixed([]string{"at", "be", "cl", "cz", "de", "dk", "es", "fr", "hu", "ie", "in", "it", "jp", "kr", "lv", "my",
			"ph", "pt", "sa", "sg", "sk", "co.id", "co.il", "co.th", "co.uk", "com.ar", "com.au", "com.br",
			"com.gr", "com.tr", "com.vn"}, "outlook"),
		suffixed([]string{"be", "ca", "cl", "cz", "de", "dk", "es", "fi", "fr", "gr", "hu", "it", "lt", "lv", "my", "nl",
			"no", "ph", "rs", "se", "sg", "sk", "co.id", "co.il", "co.in", "co.jp", "co.kr", "co.th", "co.uk",
			"co.za", "com.ar", "com.au", "com.br", "com.hk", "com.tr", "com.tw", "com.vn"}, "hotmail"),
		suffixed([]string{"at", "be", "ca", "cl", "cn", "de", "dk", "fi", "fr", "hk", "ie", "in", "it", "jp", "nl", "no",
			"ru", "se", "co.in", "co.kr", "co.uk", "co.za", "com.ar", "com.au", "com.co", "com.mx", "com.my",
			"com.ph", "com.pt", "com.sg"}, "live"),
	)

	icloudDomains = set([]string{"icloud.com", "me.com", "mac.com"})

	// Yahoo Mail's domains. Yahoo Japan (yahoo.co.jp) is a different service.
	yahooDomains = set(
		[]string{"ymail.com", "rocketmail.com"},
		suffixed([]string{"com", "at", "be", "ca", "ch", "cl", "de", "dk", "es", "fi", "fr", "gr", "ie", "in", "it", "nl",
			"no", "pl", "ro", "se", "co.id", "co.in", "co.nz", "co.th", "co.uk", "co.za", "com.ar", "com.au",
			"com.br", "com.co", "com.hk", "com.mx", "com.my", "com.pe", "com.ph", "com.sg", "com.tr",
			"com.tw", "com.ve", "com.vn"}, "yahoo"),
	)

	aolDomains = set([]string{"aol.com", "aim.com", "aol.co.uk", "aol.de", "aol.fr", "aol.it", "aol.es", "aol.ca",
		"aol.com.au", "verizon.net"})

	fastmailDomains = set([]string{"fastmail.com", "fastmail.fm"})

	protonDomains = set([]string{"proton.me", "protonmail.com", "protonmail.ch", "pm.me"})
)

func security(s provider.TransportSecurity) Security {
	switch s {
	case provider.TransportImplicitTLS:
		return SecuritySSL
	case provider.TransportSTARTTLS:
		return SecuritySTARTTLS
	default:
		return SecurityOnThisMac
	}
}

// catalogProfile is a catalog provider's route with its servers.
func catalogProfile(route Route, id provider.CatalogProvider) Profile {
	entry, _ := provider.CatalogProfileFor(id)
	profile := Profile{
		Route:    route,
		Provider: id,
		Settings: Settings{
			IMAP:     Endpoint{Host: entry.IMAP.Host, Port: int(entry.IMAP.Port), Security: security(entry.IMAP.Security)},
			SMTP:     Endpoint{Host: entry.SMTP.Host, Port: int(entry.SMTP.Port), Security: security(entry.SMTP.Security)},
			Username: UsernameEmailAddress,
		},
		SentMailbox: entry.SentMailbox,
	}
	switch route {
	case RouteAppPassword:
		profile.ProviderName = entry.Name
	case RoutePassword:
		// Purelymail: known servers, a password, no provider tag (the apps' .password route carries none).
		profile.Provider, profile.ProviderName = "", entry.Name
	}
	return profile
}

func appPassword(id provider.CatalogProvider, asksForICloudAddress bool) Profile {
	profile := catalogProfile(RouteAppPassword, id)
	profile.AsksForICloudAddress = asksForICloudAddress
	return profile
}

// catalogByDomain is the route for a well-known domain (MailProviderCatalog.route(forDomain:)).
func catalogByDomain(domain string) (Profile, bool) {
	domain = normalizedHost(domain)
	switch {
	case googleDomains[domain]:
		return catalogProfile(RouteGoogle, provider.CatalogGmail), true
	case microsoftDomains[domain]:
		return catalogProfile(RouteMicrosoft, provider.CatalogMicrosoft), true
	case icloudDomains[domain]:
		return appPassword(provider.CatalogICloud, false), true
	case yahooDomains[domain]:
		return appPassword(provider.CatalogYahoo, false), true
	case aolDomains[domain]:
		return appPassword(provider.CatalogAOL, false), true
	case fastmailDomains[domain]:
		return appPassword(provider.CatalogFastmail, false), true
	case protonDomains[domain]:
		return catalogProfile(RouteServerSettings, provider.CatalogProton), true
	}
	return Profile{}, false
}

func hasHostSuffix(host, suffix string) bool {
	return host == suffix || strings.HasSuffix(host, "."+suffix)
}

// catalogByMX is the route for a domain whose mail a known provider hosts
// (MailProviderCatalog.route(forMXHosts:)); hosts are best first, and the
// first that matches decides.
func catalogByMX(hosts []string) (Profile, bool) {
	for _, raw := range hosts {
		host := normalizedHost(raw)
		switch {
		case hasHostSuffix(host, "google.com") || hasHostSuffix(host, "googlemail.com"):
			p := catalogProfile(RouteGoogle, provider.CatalogGmail)
			p.Workspace = true
			return p, true
		case hasHostSuffix(host, "mail.protection.outlook.com") || hasHostSuffix(host, "mx.microsoft"):
			p := catalogProfile(RouteMicrosoft, provider.CatalogMicrosoft)
			p.Business = true
			return p, true
		case hasHostSuffix(host, "icloud.com"):
			return appPassword(provider.CatalogICloud, true), true
		case hasHostSuffix(host, "messagingengine.com"):
			return appPassword(provider.CatalogFastmail, false), true
		case hasHostSuffix(host, "yahoodns.net"):
			// AOL's mail runs on Yahoo's servers; its MX hosts say so.
			if strings.HasPrefix(host, "mx-aol.") {
				return appPassword(provider.CatalogAOL, false), true
			}
			return appPassword(provider.CatalogYahoo, false), true
		case hasHostSuffix(host, "protonmail.ch"):
			return catalogProfile(RouteServerSettings, provider.CatalogProton), true
		case hasHostSuffix(host, "purelymail.com"):
			return catalogProfile(RoutePassword, provider.CatalogPurelymail), true
		}
	}
	return Profile{}, false
}
