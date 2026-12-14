package tenantadmin

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"crypto/elliptic"
)

// crlPKI is a CA that may sign CRLs, its server and two client leaves, and a
// CRL file the listener reads.
type crlPKI struct {
	testPKI
	caCert         *x509.Certificate
	caKey          *ecdsa.PrivateKey
	crl            string
	address        string
	stolen, fresh  tls.Certificate
	stolenSerial   *big.Int
	handler        *countingHandler
	crlNumberIndex int64
}

func newCRLPKI(t *testing.T) *crlPKI {
	t.Helper()
	dir := t.TempDir()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "admin-ca"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pki := &crlPKI{caCert: ca, caKey: key, crl: filepath.Join(dir, "crl.pem"), stolenSerial: big.NewInt(30)}
	pki.testPKI = testPKI{dir: dir, serverCert: filepath.Join(dir, "server.pem"), serverKey: filepath.Join(dir, "server-key.pem"), ca: filepath.Join(dir, "ca.pem"), roots: x509.NewCertPool()}
	pki.roots.AddCert(ca)
	writePEM(t, pki.ca, "CERTIFICATE", ca.Raw)
	serverDER, serverKey := issueTestCertificate(t, ca, key, 2, x509.ExtKeyUsageServerAuth)
	writePEM(t, pki.serverCert, "CERTIFICATE", serverDER)
	keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, pki.serverKey, "PRIVATE KEY", keyDER)
	stolenDER, stolenKey := issueTestCertificate(t, ca, key, 30, x509.ExtKeyUsageClientAuth)
	pki.stolen = tlsCertificate(t, stolenDER, stolenKey)
	freshDER, freshKey := issueTestCertificate(t, ca, key, 31, x509.ExtKeyUsageClientAuth)
	pki.fresh = tlsCertificate(t, freshDER, freshKey)
	return pki
}

func (pki *crlPKI) start(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	pki.handler = &countingHandler{next: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "admin") })}
	cfg := pki.config()
	cfg.ClientCRLFile = pki.crl
	server, err := Listen(ctx, cfg, pki.handler)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	pki.address = server.Addr
}

// signCRL is a PEM CRL by signer, valid from thisUpdate to nextUpdate.
func (pki *crlPKI) signCRL(t *testing.T, signer *x509.Certificate, key *ecdsa.PrivateKey, thisUpdate, nextUpdate time.Time, revoked ...*big.Int) []byte {
	t.Helper()
	pki.crlNumberIndex++
	template := &x509.RevocationList{Number: big.NewInt(pki.crlNumberIndex), ThisUpdate: thisUpdate, NextUpdate: nextUpdate}
	for _, serial := range revoked {
		template.RevokedCertificateEntries = append(template.RevokedCertificateEntries, x509.RevocationListEntry{SerialNumber: serial, RevocationTime: time.Now()})
	}
	der, err := x509.CreateRevocationList(rand.Reader, template, signer, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: der})
}

// writeCRL replaces the file the way the Agent does: a new file renamed over.
func (pki *crlPKI) writeCRL(t *testing.T, content []byte) {
	t.Helper()
	next := pki.crl + ".next"
	if err := os.WriteFile(next, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, pki.crl); err != nil {
		t.Fatal(err)
	}
}

func (pki *crlPKI) currentCRL(t *testing.T, revoked ...*big.Int) []byte {
	t.Helper()
	return pki.signCRL(t, pki.caCert, pki.caKey, time.Now().Add(-time.Minute), time.Now().Add(time.Hour), revoked...)
}

func (pki *crlPKI) get(client *http.Client) (string, error) {
	response, err := client.Get("https://" + pki.address + "/")
	if err != nil {
		return "", err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return string(body), err
}

func (pki *crlPKI) mustReach(t *testing.T, name string, certificate tls.Certificate) {
	t.Helper()
	if body, err := pki.get(pki.client([]tls.Certificate{certificate}, 0)); err != nil || body != "admin" {
		t.Fatalf("%s = %q, %v; want the admin handler", name, body, err)
	}
}

func (pki *crlPKI) mustRefuse(t *testing.T, name string, certificate tls.Certificate) {
	t.Helper()
	before := pki.handler.count()
	if body, err := pki.get(pki.client([]tls.Certificate{certificate}, 0)); err == nil {
		t.Fatalf("%s reached the handler: %q", name, body)
	}
	if pki.handler.count() != before {
		t.Fatalf("%s: a refused client reached the handler", name)
	}
}

func TestAdminListenerRefusesARevokedLeafAndAcceptsAValidOne(t *testing.T) {
	pki := newCRLPKI(t)
	pki.writeCRL(t, pki.currentCRL(t))
	pki.start(t)
	pki.mustReach(t, "the leaf before its revocation", pki.stolen)
	pki.mustReach(t, "the other leaf", pki.fresh)

	// The revocation needs no restart.
	pki.writeCRL(t, pki.currentCRL(t, pki.stolenSerial))
	pki.mustRefuse(t, "the revoked leaf", pki.stolen)
	pki.mustReach(t, "the other leaf after the revocation", pki.fresh)
}

// A connection or a TLS session from before the revocation is no way around it.
func TestAdminListenerRevocationReachesLiveConnectionsAndResumedSessions(t *testing.T) {
	pki := newCRLPKI(t)
	pki.writeCRL(t, pki.currentCRL(t))
	pki.start(t)

	keepAlive := pki.client([]tls.Certificate{pki.stolen}, 0)
	if body, err := pki.get(keepAlive); err != nil || body != "admin" {
		t.Fatalf("first request = %q, %v", body, err)
	}
	// One session cache across fresh connections: only resumption is reused.
	cache := tls.NewLRUClientSessionCache(4)
	resuming := func() *http.Client {
		return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: pki.roots, Certificates: []tls.Certificate{pki.stolen}, ClientSessionCache: cache}}}
	}
	for range 2 {
		if body, err := pki.get(resuming()); err != nil || body != "admin" {
			t.Fatalf("request before the revocation = %q, %v", body, err)
		}
	}
	connection, err := tls.Dial("tcp", pki.address, &tls.Config{RootCAs: pki.roots, Certificates: []tls.Certificate{pki.stolen}, ClientSessionCache: cache, NextProtos: []string{"http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	if !connection.ConnectionState().DidResume {
		t.Fatal("the session cache did not resume: this test would prove nothing")
	}
	_ = connection.Close()

	reached := pki.handler.count()
	pki.writeCRL(t, pki.currentCRL(t, pki.stolenSerial))
	if body, err := pki.get(keepAlive); err == nil {
		t.Fatalf("the kept-alive connection after the revocation got %q", body)
	}
	if body, err := pki.get(resuming()); err == nil {
		t.Fatalf("the resumed session after the revocation got %q", body)
	}
	if pki.handler.count() != reached {
		t.Fatal("a revoked client reached the handler")
	}
}

// §TM-H07's fail-closed policy: anything but a current CRL by the leaf's own
// issuer refuses every client, and recovers without a restart.
func TestAdminListenerFailsClosedOnAnUnusableCRL(t *testing.T) {
	pki := newCRLPKI(t)
	otherCA, otherKey := newCRLSigner(t, "admin-ca") // the same subject: only the signature tells
	now := time.Now()
	cases := map[string][]byte{
		"not PEM":          []byte("not a crl"),
		"empty":            {},
		"a certificate":    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pki.caCert.Raw}),
		"corrupt DER":      pem.EncodeToMemory(&pem.Block{Type: "X509 CRL", Bytes: []byte("junk")}),
		"expired":          pki.signCRL(t, pki.caCert, pki.caKey, now.Add(-2*time.Hour), now.Add(-time.Hour)),
		"not yet valid":    pki.signCRL(t, pki.caCert, pki.caKey, now.Add(time.Hour), now.Add(2*time.Hour)),
		"another issuer":   pki.signCRL(t, otherCA, otherKey, now.Add(-time.Minute), now.Add(time.Hour)),
		"trailing garbage": append(pki.currentCRL(t), []byte("garbage")...),
	}
	pki.start(t)
	pki.mustRefuse(t, "no CRL file yet", pki.fresh)
	for name, content := range cases {
		pki.writeCRL(t, content)
		pki.mustRefuse(t, name, pki.fresh)
	}
	pki.writeCRL(t, pki.currentCRL(t))
	pki.mustReach(t, "a good CRL again", pki.fresh)
	if err := os.Remove(pki.crl); err != nil {
		t.Fatal(err)
	}
	pki.mustRefuse(t, "the CRL file removed", pki.fresh)
}

// A file bundling several issuers' CRLs covers each by its own signature.
func TestAdminListenerReadsABundleOfCRLs(t *testing.T) {
	pki := newCRLPKI(t)
	otherCA, otherKey := newCRLSigner(t, "admin-ca")
	now := time.Now()
	// The other issuer's CRL lists the serial; it does not revoke this CA's leaf.
	bundle := bytes.Join([][]byte{pki.signCRL(t, otherCA, otherKey, now.Add(-time.Minute), now.Add(time.Hour), pki.stolenSerial), pki.currentCRL(t)}, nil)
	pki.writeCRL(t, bundle)
	pki.start(t)
	pki.mustReach(t, "a leaf another issuer's CRL names", pki.stolen)
	bundle = bytes.Join([][]byte{pki.signCRL(t, otherCA, otherKey, now.Add(-time.Minute), now.Add(time.Hour)), pki.currentCRL(t, pki.stolenSerial)}, nil)
	pki.writeCRL(t, bundle)
	pki.mustRefuse(t, "a leaf its own issuer's CRL names", pki.stolen)
}

func TestClientRevocationRefusesAChainWithoutAnIssuer(t *testing.T) {
	pki := newCRLPKI(t)
	pki.writeCRL(t, pki.currentCRL(t))
	revocation := newClientRevocation(pki.crl)
	for name, chains := range map[string][][]*x509.Certificate{"no chains": nil, "leaf alone": {{pki.caCert}}} {
		if err := revocation.check(chains); err == nil || !strings.Contains(err.Error(), "unusable") {
			t.Errorf("%s = %v, want refused", name, err)
		}
	}
}

// Without a CRL file configured the listener behaves as before.
func TestAdminListenerWithoutACRLFileChecksNothing(t *testing.T) {
	pki := newTestPKI(t)
	handler := &countingHandler{next: http.NotFoundHandler()}
	address := startTestListener(t, pki, handler)
	response, err := pki.client([]tls.Certificate{pki.clientCert}, 0).Get("https://" + address + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if handler.count() != 1 {
		t.Fatalf("handler reached %d times, want 1", handler.count())
	}
}

func newCRLSigner(t *testing.T, name string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(9), Subject: pkix.Name{CommonName: name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return certificate, key
}

// Why the hosted client CA file holds the intermediate alone: every pool
// member is a trust anchor. With the root in the file, a leaf of a retired
// intermediate still verifies, because the client presents that intermediate;
// with the current intermediate alone, it is refused.
func TestAdminListenerClientCAFileDecidesWhetherARetiredIntermediateIsCutOff(t *testing.T) {
	pki := newCRLPKI(t)
	root, rootKey := pki.caCert, pki.caKey
	intermediate := func(serial int64) (*x509.Certificate, *ecdsa.PrivateKey) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		template := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "admin intermediate"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
		der, err := x509.CreateCertificate(rand.Reader, template, root, &key.PublicKey, rootKey)
		if err != nil {
			t.Fatal(err)
		}
		certificate, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return certificate, key
	}
	retired, retiredKey := intermediate(40)
	current, currentKey := intermediate(41)
	leafDER, leafKey := issueTestCertificate(t, retired, retiredKey, 42, x509.ExtKeyUsageClientAuth)
	thief := tls.Certificate{Certificate: [][]byte{leafDER, retired.Raw}, PrivateKey: leafKey}
	newDER, newKey := issueTestCertificate(t, current, currentKey, 43, x509.ExtKeyUsageClientAuth)
	sound := tls.Certificate{Certificate: [][]byte{newDER, current.Raw}, PrivateKey: newKey}
	now := time.Now()
	crls := bytes.Join([][]byte{
		pki.signCRL(t, retired, retiredKey, now.Add(-time.Minute), now.Add(time.Hour)),
		pki.signCRL(t, current, currentKey, now.Add(-time.Minute), now.Add(time.Hour)),
	}, nil)
	pki.writeCRL(t, crls)

	both := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: current.Raw}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw})...)
	if err := os.WriteFile(pki.ca, both, 0o600); err != nil {
		t.Fatal(err)
	}
	pki.start(t)
	pki.mustReach(t, "the retired intermediate's leaf with the root trusted", thief)

	writePEM(t, pki.ca, "CERTIFICATE", current.Raw)
	pki.start(t)
	pki.mustRefuse(t, "the retired intermediate's leaf with the intermediate alone trusted", thief)
	pki.mustReach(t, "the current intermediate's leaf", sound)
}
