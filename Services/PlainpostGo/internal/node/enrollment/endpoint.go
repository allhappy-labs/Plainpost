package enrollment

import (
	"errors"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// CanonicalEndpoint returns value when it is a canonical Node origin:
// `https://host:port` with a lowercase MagicDNS or public DNS host and an
// explicit decimal port 1–65535 without a leading zero. The rule is shared
// with the apps and the provisioning script through
// Protocol/node-sync-v1/fixtures/origin-v1.json.
func CanonicalEndpoint(value string) (string, error) {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || u.Host == "" {
		return "", errors.New("endpoint is invalid")
	}
	host := u.Hostname()
	portText := u.Port()
	if host == "" || host != strings.ToLower(host) || !validOriginHost(host) || portText == "" || strings.HasPrefix(portText, "0") {
		return "", errors.New("endpoint is invalid")
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 || strconv.FormatUint(port, 10) != portText || u.Host != host+":"+portText {
		return "", errors.New("endpoint is invalid")
	}
	canonical := "https://" + host + ":" + portText
	if value != canonical {
		return "", errors.New("endpoint is invalid")
	}
	return canonical, nil
}

// reservedOriginSuffixes are names that never resolve publicly. A host equal
// to one, or under one, is local.
var reservedOriginSuffixes = []string{"localhost", "local", "internal", "home.arpa", "lan", "test"}

// validOriginHost accepts a MagicDNS name or a public DNS name: at least two
// labels of 1–63 bytes of [a-z0-9-] that neither start nor end with '-', at
// most 253 bytes, no IP literal (the last label is neither all digits nor a
// 0x hex number), and nothing under a reserved local suffix.
func validOriginHost(host string) bool {
	if len(host) == 0 || len(host) > 253 || net.ParseIP(host) != nil {
		return false
	}
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			if !asciiAlphaNumeric(label[i]) && label[i] != '-' {
				return false
			}
		}
	}
	if numericLabel(labels[len(labels)-1]) {
		return false
	}
	for _, suffix := range reservedOriginSuffixes {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return false
		}
	}
	return true
}

// numericLabel reports a label a URL parser would read as an IPv4 part: all
// decimal digits, or 0x followed by hex digits.
func numericLabel(label string) bool {
	digits := label
	hex := false
	if strings.HasPrefix(label, "0x") {
		digits, hex = label[2:], true
	}
	for i := range len(digits) {
		c := digits[i]
		if !(c >= '0' && c <= '9' || hex && c >= 'a' && c <= 'f') {
			return false
		}
	}
	return hex || len(digits) > 0
}

// IsTailscaleHost reports a host under ts.net.
func IsTailscaleHost(host string) bool {
	return host == "ts.net" || strings.HasSuffix(host, ".ts.net")
}

func asciiAlphaNumeric(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= '0' && value <= '9'
}

func wipe(value []byte) {
	for index := range value {
		value[index] = 0
	}
}
