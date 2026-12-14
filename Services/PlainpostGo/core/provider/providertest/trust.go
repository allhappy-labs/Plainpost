package providertest

import (
	"crypto/x509"
	"errors"
	"fmt"

	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// TrustCertificateDER makes the provider's IMAP and SMTP connections also trust der, a DER certificate (a test
// certificate authority or a self-signed leaf a fake outside this process's providertest serves), for the rest of
// the process (provider.TrustCertificateForTest). The handshake is still checked against the endpoint's host name.
// It is the core's DebugTrustCertificate (debugHooks and allowTestAnchors only).
func TrustCertificateDER(der []byte) error {
	if len(der) == 0 {
		return errors.New("providertest: empty certificate")
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		return fmt.Errorf("providertest: certificate: %w", err)
	}
	provider.TrustCertificateForTest(certificate)
	return nil
}
