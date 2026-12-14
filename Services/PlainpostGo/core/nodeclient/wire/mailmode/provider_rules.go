package mailmode

import "strings"

// Provider rules the mail-mode requests are validated with. They are copies of
// the Node's core/provider rules (ValidGoogleLoopbackRedirectURI,
// ValidMicrosoftRedirectURI, ValidMicrosoftClientID, MicrosoftConsentScopes):
// this package may import nothing from core/provider, and the mail-mode
// vectors pin both copies to the same answers.

const (
	maxLoopbackRedirectURIBytes = 2048
	microsoftLoopbackPath       = "/oauth/mail/microsoft"

	microsoftIMAPScope          = "https://outlook.office.com/IMAP.AccessAsUser.All"
	microsoftSMTPScope          = "https://outlook.office.com/SMTP.Send"
	microsoftGraphUserReadScope = "https://graph.microsoft.com/User.Read"
	microsoftGraphMailSendScope = "https://graph.microsoft.com/Mail.Send"
)

// MicrosoftConsentScopes is what a client asks consent for, sorted (the wire
// compares it exactly).
func MicrosoftConsentScopes() []string { return microsoftConsentScopes() }

func microsoftConsentScopes() []string {
	return []string{microsoftGraphMailSendScope, microsoftGraphUserReadScope, microsoftIMAPScope, microsoftSMTPScope, "offline_access"}
}

// validMicrosoftRedirectURI accepts exactly the two forms the Node's app
// registration lists: the Mac's loopback http://127.0.0.1:<port>/oauth/mail/microsoft
// and the iPhone's msauth.<bundle id>://auth.
func validMicrosoftRedirectURI(uri string) bool {
	if strings.HasPrefix(uri, "http:") {
		return strings.HasPrefix(uri, "http://127.0.0.1:") && strings.HasSuffix(uri, microsoftLoopbackPath) && validGoogleLoopbackRedirectURI(uri) &&
			strings.Count(uri, "/") == 5
	}
	scheme, found := strings.CutSuffix(uri, "://auth")
	if !found || len(scheme) > 128 {
		return false
	}
	bundle, found := strings.CutPrefix(scheme, "msauth.")
	if !found || bundle == "" {
		return false
	}
	for index := range len(bundle) {
		character := bundle[index]
		letter := character >= 'a' && character <= 'z'
		if !letter && (index == 0 || !(character >= '0' && character <= '9' || strings.IndexByte("+.-", character) >= 0)) {
			return false
		}
	}
	return true
}

// validGoogleLoopbackRedirectURI accepts an RFC 8252 loopback redirect:
// exactly http://127.0.0.1:<port>/<path> or http://[::1]:<port>/<path> with a
// canonical decimal port in 1024-65535 and a path of unreserved characters and
// slashes.
func validGoogleLoopbackRedirectURI(uri string) bool {
	if len(uri) > maxLoopbackRedirectURIBytes {
		return false
	}
	var rest string
	switch {
	case strings.HasPrefix(uri, "http://127.0.0.1:"):
		rest = uri[len("http://127.0.0.1:"):]
	case strings.HasPrefix(uri, "http://[::1]:"):
		rest = uri[len("http://[::1]:"):]
	default:
		return false
	}
	port, path, found := strings.Cut(rest, "/")
	if !found || len(port) < 4 || len(port) > 5 || port[0] == '0' {
		return false
	}
	number := 0
	for index := range len(port) {
		if port[index] < '0' || port[index] > '9' {
			return false
		}
		number = number*10 + int(port[index]-'0')
	}
	if number < 1024 || number > 65535 {
		return false
	}
	for index := range len(path) {
		character := path[index]
		if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || strings.IndexByte("-._~/", character) >= 0) {
			return false
		}
	}
	return true
}

// validMicrosoftClientID accepts an Entra application ID: a 36-byte UUID in
// 8-4-4-4-12 form (hex digits of either case), which is what uuid.Parse accepts
// at that length.
func validMicrosoftClientID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for index := range len(value) {
		character := value[index]
		if index == 8 || index == 13 || index == 18 || index == 23 {
			if character != '-' {
				return false
			}
			continue
		}
		if !(character >= '0' && character <= '9' || character >= 'a' && character <= 'f' || character >= 'A' && character <= 'F') {
			return false
		}
	}
	return true
}
