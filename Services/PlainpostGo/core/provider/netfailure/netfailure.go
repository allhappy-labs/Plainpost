// Package netfailure names, without the host, why a connection to a mail
// provider could not be made. The wire clients attach it to their
// unavailable error so the app can be told "the name did not resolve" rather
// than only "unavailable".
package netfailure

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"syscall"
)

// Kind is a closed vocabulary.
type Kind string

const (
	// DNS: the provider's name did not resolve.
	DNS Kind = "dns"
	// Unreachable: the connection was refused, reset or had no route.
	Unreachable Kind = "unreachable"
	// Timeout: the provider did not answer the connection in time.
	Timeout Kind = "timeout"
)

// Of classifies a failed connection attempt, or "" when the error says
// nothing about the network.
func Of(err error) Kind {
	var dnsError *net.DNSError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &dnsError):
		// A resolver that never answers is still a name that did not resolve.
		return DNS
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, syscall.ETIMEDOUT):
		return Timeout
	}
	var timeout interface{ Timeout() bool }
	if errors.As(err, &timeout) && timeout.Timeout() {
		return Timeout
	}
	var operation *net.OpError
	if errors.As(err, &operation) && operation.Op == "dial" {
		return Unreachable
	}
	for _, errno := range []syscall.Errno{syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.EHOSTUNREACH, syscall.ENETUNREACH, syscall.EHOSTDOWN, syscall.ENETDOWN} {
		if errors.Is(err, errno) {
			return Unreachable
		}
	}
	return ""
}

// Error is an unavailable wire error that carries its Kind. Is reports the
// wire package's own unavailable sentinel, so callers that only ask
// "unavailable?" are unchanged.
type Error struct {
	Kind        Kind
	Unavailable error
}

func (failure *Error) Error() string {
	if failure.Unavailable == nil {
		return "provider unavailable: " + string(failure.Kind)
	}
	return failure.Unavailable.Error() + ": " + string(failure.Kind)
}

func (failure *Error) Is(target error) bool {
	return failure.Unavailable != nil && target == failure.Unavailable
}

// KindOf is the Kind an error chain carries, or "".
func KindOf(err error) Kind {
	var failure *Error
	if errors.As(err, &failure) {
		return failure.Kind
	}
	return ""
}

// CertificateRefused reports whether a TLS handshake failed because this side refused the server's certificate (an
// unknown authority, a name that doesn't match, an expired or otherwise invalid certificate), as opposed to a
// handshake the network or the server broke (issue #51). A refused certificate doesn't heal on its own, so the app
// shows it at once; a broken handshake is retried.
func CertificateRefused(err error) bool {
	var verification *tls.CertificateVerificationError
	var unknown x509.UnknownAuthorityError
	var hostname x509.HostnameError
	var invalid x509.CertificateInvalidError
	return errors.As(err, &verification) || errors.As(err, &unknown) || errors.As(err, &hostname) ||
		errors.As(err, &invalid)
}
