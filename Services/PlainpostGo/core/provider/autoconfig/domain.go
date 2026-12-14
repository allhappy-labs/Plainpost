package autoconfig

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// isSpace is Foundation's whitespacesAndNewlines: Unicode Z* plus U+0009–U+000D and U+0085.
func isSpace(r rune) bool {
	return unicode.In(r, unicode.Zs, unicode.Zl, unicode.Zp) || (r >= 0x09 && r <= 0x0d) || r == 0x85
}

func trim(s string) string { return strings.TrimFunc(s, isSpace) }

// normalizedHost is trimmed, lowercased and without trailing dots
// (MailProviderCatalog.normalizedHost).
func normalizedHost(host string) string {
	host = strings.ToLower(trim(host))
	return strings.TrimRight(host, ".")
}

// mailDomain is the domain part of an address as it is sent to DNS and HTTPS
// (MailDomain.of): the text after the last "@" (which must not be the first
// character), through asciiDomain.
func mailDomain(email string) (string, bool) {
	at := strings.LastIndex(email, "@")
	if at <= 0 {
		return "", false
	}
	return asciiDomain(email[at+1:])
}

// typedDomain is what follows the last "@", normalized but not validated: the
// guess for an address that doesn't parse.
func typedDomain(email string) string {
	at := strings.LastIndex(email, "@")
	if at < 0 {
		return ""
	}
	return normalizedHost(email[at+1:])
}

// asciiDomain is a normalized, IDNA-encoded host name of at least two LDH
// labels (MailDomain.ascii), or false.
func asciiDomain(domain string) (string, bool) {
	domain = normalizedHost(domain)
	if domain == "" || strings.IndexFunc(domain, isSpace) >= 0 || strings.ContainsAny(domain, "/?#@:[]%\\") {
		return "", false
	}
	labels := strings.Split(domain, ".")
	for i, label := range labels {
		if isASCII(label) {
			continue
		}
		encoded, ok := punycode(norm.NFC.String(label))
		if !ok {
			return "", false
		}
		labels[i] = "xn--" + encoded
	}
	if len(labels) < 2 {
		return "", false
	}
	for _, label := range labels {
		if label == "" || len(label) >= 64 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return "", false
		}
		for _, c := range label {
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return "", false
			}
		}
	}
	return strings.ToLower(strings.Join(labels, ".")), true
}

// discoveredHost is a server name learned from autoconfig or SRV, which DNS
// spoofing can forge: a real host name only (MailDomain.discoveredHost). IP
// literals, loopback names and names dressed up as loopback are refused.
func discoveredHost(host string) (string, bool) {
	name, ok := asciiDomain(host)
	if !ok || isLoopback(name) {
		return "", false
	}
	labels := strings.Split(name, ".")
	first, last := labels[0], labels[len(labels)-1]
	if allDigits(last) || first == "127" || first == "localhost" || last == "localhost" {
		return "", false
	}
	return name, true
}

// isLoopback is MailTransportSecurityPolicy.isLoopback: localhost, ::1 or 127.0.0.0/8.
func isLoopback(host string) bool {
	h := strings.ToLower(trim(host))
	switch h {
	case "localhost", "localhost.", "::1", "[::1]":
		return true
	}
	octets := strings.Split(h, ".")
	if len(octets) != 4 {
		return false
	}
	for i, octet := range octets {
		if len(octet) < 1 || len(octet) > 3 || !allDigits(octet) {
			return false
		}
		value := 0
		for _, c := range octet {
			value = value*10 + int(c-'0')
		}
		if value > 255 || (i == 0 && value != 127) {
			return false
		}
	}
	return true
}

func allDigits(s string) bool {
	if s == "" {
		return true // Swift's allSatisfy on an empty label
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// punycode encodes one label (RFC 3492), without the "xn--" prefix.
func punycode(label string) (string, bool) {
	const (
		base, tmin, tmax, skew, damp = 36, 1, 26, 38, 700
		initialBias, initialN        = 72, 128
	)
	runes := []rune(label)
	var out []byte
	for _, r := range runes {
		if r < 0x80 {
			out = append(out, byte(r))
		}
	}
	basic := len(out)
	handled := basic
	if basic > 0 {
		out = append(out, '-')
	}
	digit := func(d int) byte {
		if d < 26 {
			return byte('a' + d)
		}
		return byte('0' + d - 26)
	}
	adapt := func(delta, points int, first bool) int {
		if first {
			delta /= damp
		} else {
			delta /= 2
		}
		delta += delta / points
		k := 0
		for delta > ((base-tmin)*tmax)/2 {
			delta /= base - tmin
			k += base
		}
		return k + (base-tmin+1)*delta/(delta+skew)
	}
	n, delta, bias := initialN, 0, initialBias
	for handled < len(runes) {
		m := int(^uint(0) >> 1)
		for _, r := range runes {
			if int(r) >= n && int(r) < m {
				m = int(r)
			}
		}
		if (m-n)*(handled+1) < 0 || delta+(m-n)*(handled+1) > 1<<30 {
			return "", false
		}
		delta += (m - n) * (handled + 1)
		n = m
		for _, r := range runes {
			if int(r) < n {
				delta++
			}
			if int(r) == n {
				q := delta
				for k := base; ; k += base {
					t := k - bias
					if t < tmin {
						t = tmin
					} else if t > tmax {
						t = tmax
					}
					if q < t {
						break
					}
					out = append(out, digit(t+(q-t)%(base-t)))
					q = (q - t) / (base - t)
				}
				out = append(out, digit(q))
				bias = adapt(delta, handled+1, handled == basic)
				delta = 0
				handled++
			}
		}
		delta++
		n++
	}
	return string(out), true
}
