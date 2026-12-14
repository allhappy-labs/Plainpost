// Package autoconfig turns an email address into a setup route: the built-in
// catalog (no network), then the domain's MX hosts, then Thunderbird's ISPDB,
// the domain's own autoconfig.<domain> and .well-known files, ISPDB for the MX
// host's provider, and RFC 6186 SRV records. Both apps call it as the core's
// DetectProvider (Spec A phase 3). It is the port of their former Swift
// MailProviderDetector, MailAutoconfigClient and MailAutoconfigXML (the Swift
// names in this package's comments are theirs), pinned by
// Protocol/autoconfig-v1: the same stages, order, budgets (8 s overall, 3 s
// per stage) and results. Only the domain (and the MX provider's domain) ever
// leaves the device.
package autoconfig

import "github.com/allhappy-labs/plainpost/services/core/provider"

// Security is how a connection is protected, as the apps name it
// (MailSocketSecurity). OnThisMac is plain text to a server on this device
// (Proton Mail Bridge); discovery never produces it.
type Security string

const (
	SecuritySSL       Security = "ssl"
	SecuritySTARTTLS  Security = "startTLS"
	SecurityOnThisMac Security = "onThisMac"
)

// Username is the sign-in name template (MailUsernameTemplate).
type Username string

const (
	UsernameEmailAddress Username = "emailAddress"
	UsernameLocalPart    Username = "localPart"
)

type Endpoint struct {
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Security Security `json:"security"`
}

// Settings is one IMAP × SMTP pair and how to sign in (MailServerSettings).
type Settings struct {
	IMAP     Endpoint `json:"imap"`
	SMTP     Endpoint `json:"smtp"`
	Username Username `json:"username"`
}

// Route is where the email-first setup sends an address (MailSetupRoute).
type Route string

const (
	RouteGoogle         Route = "google"
	RouteMicrosoft      Route = "microsoft"
	RouteAppPassword    Route = "appPassword"
	RoutePassword       Route = "password"
	RouteServerSettings Route = "serverSettings"
)

// Profile is a detection result. Settings is always set: the catalog's servers
// for google, microsoft and appPassword, the discovered ones for password, and
// the form's prefill for serverSettings (Proton Mail Bridge's, or, when nothing
// was found, the imap.<domain>/smtp.<domain> guess).
type Profile struct {
	Route Route `json:"route"`
	// Provider is the catalog provider behind google, microsoft, appPassword and
	// the Proton serverSettings route; empty otherwise.
	Provider provider.CatalogProvider `json:"provider,omitempty"`
	// Workspace (google) and Business (microsoft) say the address is a custom
	// domain hosted there, found by MX.
	Workspace bool `json:"workspace,omitempty"`
	Business  bool `json:"business,omitempty"`
	// AsksForICloudAddress (appPassword, iCloud): a custom domain signs in
	// with the iCloud address, so the setup asks for it.
	AsksForICloudAddress bool `json:"asksForICloudAddress,omitempty"`
	// ProviderName is the app-password guide's provider (appPassword) or the
	// autoconfig file's display name (password, may be empty).
	ProviderName string   `json:"providerName,omitempty"`
	Settings     Settings `json:"settings"`
	// SentMailbox is the catalog provider's Sent mailbox, where it fixes one.
	SentMailbox string `json:"sentMailbox,omitempty"`
}

// GuessSettings is the fallback prefill: imap.<domain>:993 over SSL and
// smtp.<domain>:587 over STARTTLS, signing in with the address.
func GuessSettings(domain string) Settings {
	return Settings{
		IMAP:     Endpoint{Host: "imap." + domain, Port: 993, Security: SecuritySSL},
		SMTP:     Endpoint{Host: "smtp." + domain, Port: 587, Security: SecuritySTARTTLS},
		Username: UsernameEmailAddress,
	}
}

func guessProfile(domain string) Profile {
	return Profile{Route: RouteServerSettings, Settings: GuessSettings(domain)}
}

func (e Endpoint) supportedIMAP() bool {
	return (e.Security == SecuritySSL && e.Port == 993) || (e.Security == SecuritySTARTTLS && e.Port == 143)
}

func (e Endpoint) supportedSMTP() bool {
	return (e.Security == SecuritySSL && e.Port == 465) || (e.Security == SecuritySTARTTLS && e.Port == 587)
}
