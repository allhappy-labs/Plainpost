package caldav

import (
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// MaxApprovedOrigins bounds a connection's approved redirect origins (node-calendar-v1
// caldavConfiguration.approvedRedirectOrigins maxItems).
const MaxApprovedOrigins = 16

// OriginDeniedError is an href, redirect or request outside the connection's origins: the
// configured endpoint's, the ones the person approved, and iCloud's partition hosts for an
// iCloud endpoint. Origin is the foreign origin when it is one a setup may approve (https,
// no userinfo), "" otherwise; its Error is the bounded code either way.
type OriginDeniedError struct {
	Origin string
}

func (e *OriginDeniedError) Error() string { return "caldav_origin_denied" }

// ForeignOrigin is the origin a discovery was refused for, which the person can approve
// (setup's origin_approval_required), or "".
func ForeignOrigin(err error) string {
	var denied *OriginDeniedError
	if errors.As(err, &denied) {
		return denied.Origin
	}
	return ""
}

// Origin is u's origin as approved origins spell it: "https://host" with the host
// lowercased, and ":port" only for a port other than 443.
func Origin(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port := u.Port(); port != "" && port != "443" {
		host += ":" + port
	}
	return strings.ToLower(u.Scheme) + "://" + host
}

// ParseApprovedOrigin reads one approved redirect origin: an https origin (ValidateEndpoint)
// with no path other than "/", no query and no fragment. Its spelling must be Origin's, so
// a stored list compares exactly.
func ParseApprovedOrigin(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || ValidateEndpoint(u) != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || Origin(u) != strings.TrimSuffix(raw, "/") {
		return nil, errors.New("invalid_caldav_origin")
	}
	return &url.URL{Scheme: u.Scheme, Host: u.Host}, nil
}

// ValidApprovedOrigins checks a configuration's approved redirect origins.
func ValidApprovedOrigins(origins []string) error {
	if len(origins) > MaxApprovedOrigins {
		return errors.New("invalid_caldav_origin")
	}
	for _, origin := range origins {
		if _, err := ParseApprovedOrigin(origin); err != nil {
			return err
		}
	}
	return nil
}

// icloudPartition is iCloud's calendar partition host (p01-caldav.icloud.com …): the
// principal at caldav.icloud.com answers with an absolute calendar-home-set there.
var icloudPartition = regexp.MustCompile(`^p[0-9]{1,3}-caldav\.icloud\.com$`)

// preapproved reports an origin the endpoint implies: iCloud's partition hosts for the
// iCloud CalDAV endpoint, on 443.
func preapproved(endpoint, u *url.URL) bool {
	return strings.EqualFold(endpoint.Hostname(), "caldav.icloud.com") && effectivePort(endpoint) == "443" &&
		strings.EqualFold(u.Scheme, "https") && effectivePort(u) == "443" && icloudPartition.MatchString(strings.ToLower(u.Hostname()))
}

// allows reports whether the client may talk to u: an https URL on the endpoint's origin,
// an approved one, or one the endpoint implies (preapproved). Basic auth goes only there.
func (c *Client) allows(u *url.URL) bool {
	if ValidateEndpoint(u) != nil {
		return false
	}
	if sameOrigin(c.endpoint, u) || preapproved(c.endpoint, u) {
		return true
	}
	for _, origin := range c.approved {
		if sameOrigin(origin, u) {
			return true
		}
	}
	return false
}

// denied is the error for a URL allows refused.
func denied(u *url.URL) error {
	if ValidateEndpoint(u) != nil {
		return &OriginDeniedError{}
	}
	return &OriginDeniedError{Origin: Origin(u)}
}
