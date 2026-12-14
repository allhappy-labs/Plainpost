// Package transport is how the device protects a connection to an account's server when it knows only the host and
// the port (core-account-registry design CR-3): the apps' rule, which Swift applied on every registration
// (CoreMailEngine.Endpoints.standard over MailTransportSecurityPolicy and ProviderSMTPSecurity), worked out in the
// core. A loopback host is plaintext on this machine (onThisMac: Proton Mail Bridge and test servers); otherwise
// IMAP 143 is STARTTLS and any other port implicit TLS, and SMTP 465 is implicit TLS, 587 STARTTLS and any other
// port implicit TLS, a guess the port rule didn't decide (Known false). Protocol/autoconfig-v1's
// transport-security.json pins it for the Go reader here and for Swift's until CR-6 deletes the Swift rule.
package transport

import (
	"strconv"
	"strings"
	"unicode"
)

// IMAPSecurity is an IMAP connection's protection (core-api-v1 socketSecurity).
type IMAPSecurity string

const (
	IMAPSSL       IMAPSecurity = "ssl"
	IMAPSTARTTLS  IMAPSecurity = "startTLS"
	IMAPOnThisMac IMAPSecurity = "onThisMac"
)

// SMTPSecurity is an SMTP connection's protection (core-api-v1 submitSecurity).
type SMTPSecurity string

const (
	SMTPImplicitTLS SMTPSecurity = "implicitTLS"
	SMTPSTARTTLS    SMTPSecurity = "startTLS"
	SMTPOnThisMac   SMTPSecurity = "onThisMac"
)

// NormalizedHost is the host as a connection takes it, lower-cased: surrounding whitespace, an IPv6 literal's
// brackets ("[::1]" is "::1") and a name's one root dot ("localhost." is "localhost") go. An IP literal keeps a
// trailing dot, so "127.0.0.1." stays a (remote) name. Every check reads this one value, so a host called this
// machine is the host the core connects to (Swift's MailTransportSecurityPolicy.normalizedHost, lower-cased).
func NormalizedHost(host string) string {
	value := strings.TrimSpace(host)
	if len(value) > 2 && strings.HasPrefix(value, "[") && strings.HasSuffix(value, "]") {
		value = value[1 : len(value)-1]
	}
	if len(value) > 1 && strings.HasSuffix(value, ".") && !strings.HasSuffix(value, "..") && strings.IndexFunc(value, unicode.IsLetter) >= 0 {
		value = value[:len(value)-1]
	}
	return strings.ToLower(value)
}

// IsLoopback is true only for this machine itself: localhost, ::1, or an IPv4 literal in 127.0.0.0/8 (after
// NormalizedHost). A name that merely starts with "127." is a remote server.
func IsLoopback(host string) bool {
	normalized := NormalizedHost(host)
	if normalized == "localhost" || normalized == "::1" {
		return true
	}
	octets := strings.Split(normalized, ".")
	if len(octets) != 4 {
		return false
	}
	for index, octet := range octets {
		if len(octet) < 1 || len(octet) > 3 || strings.Trim(octet, "0123456789") != "" {
			return false
		}
		value, _ := strconv.Atoi(octet)
		if value > 255 || index == 0 && value != 127 {
			return false
		}
	}
	return true
}

// IMAP is an IMAP server's protection: onThisMac for a loopback host, STARTTLS on 143, else implicit TLS.
func IMAP(host string, port int) IMAPSecurity {
	switch {
	case IsLoopback(host):
		return IMAPOnThisMac
	case port == 143:
		return IMAPSTARTTLS
	}
	return IMAPSSL
}

// SMTP is an SMTP server's protection: onThisMac for a loopback host, implicit TLS on 465, STARTTLS on 587. Any
// other port is implicit TLS with known false: the port rule didn't decide it (the apps' setup refuses such a
// port; a registration made from one gets implicit TLS, never plaintext).
func SMTP(host string, port int) (security SMTPSecurity, known bool) {
	switch {
	case IsLoopback(host):
		return SMTPOnThisMac, true
	case port == 465:
		return SMTPImplicitTLS, true
	case port == 587:
		return SMTPSTARTTLS, true
	}
	return SMTPImplicitTLS, false
}
