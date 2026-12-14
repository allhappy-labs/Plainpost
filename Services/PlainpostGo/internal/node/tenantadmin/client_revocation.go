package tenantadmin

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"time"
)

const (
	// maxClientCRLBytes bounds the CRL file read on every admin handshake
	// and request. The admin-client CA issues one leaf per renewal, so even
	// years of revocations are far below this.
	maxClientCRLBytes = 8 << 20
	// clientCRLClockSkew tolerates a CRL stamped just ahead of this clock.
	clientCRLClockSkew = 5 * time.Minute
)

var (
	errClientCertificateRevoked = errors.New("tenant admin client certificate is revoked")
	errClientCRLUnusable        = errors.New("tenant admin client CRL is unusable")
)

// clientRevocation checks verified admin client chains against the CRL file
// the OpenBao Agent renders. The policy is fail closed: a missing, malformed
// or out-of-date file, or one holding no CRL signed by the leaf's issuer,
// refuses the client. Only the admin plane (Sync Control) depends on this
// file; a refusal stops no user's traffic, while failing open would let a
// thief win by keeping the file stale. The file is re-read on every check,
// so a revocation applies without restarting the Node.
type clientRevocation struct {
	path string
	now  func() time.Time

	mu    sync.Mutex
	raw   []byte
	lists []*x509.RevocationList
}

func newClientRevocation(path string) *clientRevocation {
	return &clientRevocation{path: path, now: time.Now}
}

// load returns the file's CRLs, parsing again only when the bytes changed.
func (c *clientRevocation) load() ([]*x509.RevocationList, error) {
	file, err := os.Open(c.path)
	if err != nil {
		return nil, errClientCRLUnusable
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxClientCRLBytes+1))
	if err != nil || len(raw) > maxClientCRLBytes {
		return nil, errClientCRLUnusable
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lists != nil && bytes.Equal(raw, c.raw) {
		return c.lists, nil
	}
	lists, err := parseClientCRLs(raw)
	if err != nil {
		return nil, err
	}
	c.raw, c.lists = raw, lists
	return lists, nil
}

// parseClientCRLs reads PEM X509 CRL blocks and nothing else.
func parseClientCRLs(raw []byte) ([]*x509.RevocationList, error) {
	var lists []*x509.RevocationList
	for {
		block, rest := pem.Decode(raw)
		if block == nil {
			if len(bytes.TrimSpace(rest)) != 0 || len(lists) == 0 {
				return nil, errClientCRLUnusable
			}
			return lists, nil
		}
		if block.Type != "X509 CRL" {
			return nil, errClientCRLUnusable
		}
		list, err := x509.ParseRevocationList(block.Bytes)
		if err != nil {
			return nil, errClientCRLUnusable
		}
		lists = append(lists, list)
		raw = rest
	}
}

// check refuses unless every verified chain's leaf is covered by a current
// CRL of its direct issuer and listed in none. An issuer's CRLs are told
// apart by their signature, never by name: a rotation's intermediates share
// a subject.
func (c *clientRevocation) check(chains [][]*x509.Certificate) error {
	lists, err := c.load()
	if err != nil {
		return err
	}
	if len(chains) == 0 {
		return errClientCRLUnusable
	}
	now := c.now()
	for _, chain := range chains {
		if len(chain) < 2 {
			return errClientCRLUnusable
		}
		leaf, issuer := chain[0], chain[1]
		covered := false
		for _, list := range lists {
			if list.CheckSignatureFrom(issuer) != nil {
				continue
			}
			if list.NextUpdate.IsZero() || !now.Before(list.NextUpdate) || now.Add(clientCRLClockSkew).Before(list.ThisUpdate) {
				continue
			}
			covered = true
			for _, entry := range list.RevokedCertificateEntries {
				if entry.SerialNumber != nil && entry.SerialNumber.Cmp(leaf.SerialNumber) == 0 {
					return errClientCertificateRevoked
				}
			}
		}
		if !covered {
			return errClientCRLUnusable
		}
	}
	return nil
}

// refuses logs a refusal by its fixed code and reports whether check failed.
func (c *clientRevocation) refuses(chains [][]*x509.Certificate) error {
	err := c.check(chains)
	switch {
	case errors.Is(err, errClientCertificateRevoked):
		slog.Warn("tenant admin listener", "code", "tenant_admin_client_revoked")
	case err != nil:
		slog.Warn("tenant admin listener", "code", "tenant_admin_client_crl_unusable")
	}
	return err
}

// guard repeats the check on every request: HTTP keep-alive would otherwise
// let a connection opened before the revocation go on. It aborts the
// connection, so no wire code exists for this refusal.
func (c *clientRevocation) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || c.refuses(r.TLS.VerifiedChains) != nil {
			panic(http.ErrAbortHandler)
		}
		next.ServeHTTP(w, r)
	})
}
