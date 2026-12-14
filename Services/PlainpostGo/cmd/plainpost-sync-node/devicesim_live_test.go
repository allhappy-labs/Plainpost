package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/internal/devicesim"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantadmin"
	"github.com/allhappy-labs/plainpost/services/protocol/eraseauth"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
)

// devicesimClientTLS is a test CA and a client-listener certificate for
// *.eu.sync.plainpost.dev it signed, written as PEM files.
func devicesimClientTLS(t *testing.T) (roots *x509.CertPool, certFile, keyFile string) {
	t.Helper()
	dir := t.TempDir()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "devicesim live CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "devicesim live cell"}, DNSNames: []string{"*.eu.sync.plainpost.dev"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile = filepath.Join(dir, "client.pem"), filepath.Join(dir, "client-key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	roots = x509.NewCertPool()
	roots.AddCert(caCert)
	return roots, certFile, keyFile
}

// devicesimStateDir is a fresh 0700 state directory.
func devicesimStateDir(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// devicesimStatus requires GET /v1/status to answer 200 within a minute
// (an activation publishes the client API asynchronously).
func devicesimStatus(t *testing.T, ctx context.Context, device *devicesim.Device, what string) {
	t.Helper()
	var last devicesim.Response
	var lastErr error
	waitForTenant(t, 60*time.Second, what+" GET /v1/status", func() bool {
		last, lastErr = device.Do(ctx, http.MethodGet, "/v1/status", nil)
		return lastErr == nil && last.Status == http.StatusOK
	})
}

// TestLiveDeviceSimGenesisOnMultiTenantNode drives a two-process cell, whose
// client listeners serve TLS like a deployed cell's, through the device
// simulator alone: the genesis from the admin's bootstrap, a signed session
// served by both processes (one proxies), a generic IMAP import, a draft
// sent by a scheduled job, a join approved by the owner, the no-link
// deletion order, a verifiable erase authorization, and a restarted device
// that keeps its request sequence.
func TestLiveDeviceSimGenesisOnMultiTenantNode(t *testing.T) {
	f := newMultiTenantLive(t)
	pki := newCellTestPKI(t)
	roots, certFile, keyFile := devicesimClientTLS(t)
	cellConfig := func() config.Config {
		cfg := f.config(t)
		cfg.CellListener = pki.cfg
		cfg.CellListener.Address = startupAddress(t)
		cfg.CellAdvertiseURL = "https://" + cfg.CellListener.Address
		cfg.ClientPublicURL, cfg.ClientTLSCertFile, cfg.ClientTLSKeyFile = "https://devicesim-cell.eu.sync.plainpost.dev:443", certFile, keyFile
		cfg.SearchBodyIndexDefault = false
		cfg.SendingLimits = config.SendingLimits{ScheduledSendsPerDay: 500, RecipientsPerMessage: 100}
		return cfg
	}
	production := func(process *nodeProcess) { process.leaser.ttl = defaultTenantLeaseTTL }
	p1 := f.startProcess(t, cellConfig(), production)
	p2 := f.startProcess(t, cellConfig(), production)
	p1.waitReady(t)
	p2.waitReady(t)
	admin := tenantadmin.NewHandler(tenantAdminDependencies(p1.process))

	const origin = "https://devicesim-a.eu.sync.plainpost.dev:443"
	created := adminRequest(t, admin, http.MethodPost, "/admin/v1/tenants", `{"kind":"node-admin.tenant-create.v1","origin":"`+origin+`"}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("admin create = %d %s", created.Code, created.Body)
	}
	var answer struct {
		Bootstrap json.RawMessage `json:"bootstrap"`
		Tenant    struct {
			ID string `json:"id"`
		} `json:"tenant"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	tenantID, err := tenant.ParseID(answer.Tenant.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The Server Setup file is the bootstrap member's bytes, newline-ended.
	profile := append(append([]byte(nil), answer.Bootstrap...), '\n')

	ctx := context.Background()
	ownerDir := devicesimStateDir(t, "owner")
	viaP1 := devicesim.Config{StateDir: ownerDir, Dial: p1.cfg.ClientAddress, RootCAs: roots}
	viaP2 := devicesim.Config{StateDir: ownerDir, Dial: p2.cfg.ClientAddress, RootCAs: roots}
	// The tenant becomes local to a process asynchronously: the presentation
	// and the genesis answer 404/503 until then. One prepared genesis (one
	// account) is sent again until it lands, as the app resends its exact
	// request, so a genesis the Node committed behind a 503 converges.
	unavailable := func(status int) bool { return status == http.StatusNotFound || status == http.StatusServiceUnavailable }
	var prepared *devicesim.PreparedGenesis
	waitForTenant(t, 60*time.Second, "the bootstrap presentation", func() bool {
		var problem *devicesim.ProblemError
		prepared, err = devicesim.PrepareGenesis(ctx, viaP1, profile, "Devicesim Mac")
		if errors.As(err, &problem) && unavailable(problem.Response.Status) {
			return false
		}
		if err != nil {
			t.Fatalf("PrepareGenesis = %v", err)
		}
		return true
	})
	waitForTenant(t, 60*time.Second, "the genesis", func() bool {
		response, err := prepared.Send(ctx, prepared.Body)
		if err != nil {
			t.Fatalf("genesis Send = %v", err)
		}
		if unavailable(response.Status) {
			return false
		}
		if response.Status != http.StatusOK {
			t.Fatalf("genesis = %d %s", response.Status, response.Body)
		}
		return true
	})
	owner, err := prepared.Commit()
	if err != nil {
		t.Fatalf("Commit = %v", err)
	}
	membership := owner.Membership()
	if membership.Origin != origin || membership.Platform != devicesim.PlatformMacOS {
		t.Fatalf("owner membership = %+v", membership)
	}
	devicesimStatus(t, ctx, owner, "owner via p1")
	// The same device through the other process (a new handle on the same
	// state, so the sequence continues): one of the two proxies it.
	if owner, err = devicesim.Open(viaP2); err != nil {
		t.Fatal(err)
	}
	devicesimStatus(t, ctx, owner, "owner via p2")
	_, local1 := p1.process.registry.Local(tenantID)
	_, local2 := p2.process.registry.Local(tenantID)
	if local1 == local2 {
		t.Fatalf("tenant local on p1 %t, p2 %t; want exactly one holder", local1, local2)
	}

	// A generic IMAP account with one Inbox message.
	mailboxes := providertest.DefaultMailboxes(false)
	mailboxes[0].Messages = append(mailboxes[0].Messages, providertest.Message{Raw: conformanceMessage("devicesim-hello", "Ada <ada@example.test>", "devicesim@example.test", "Devicesim hello", "Hello from the device simulator.")})
	server := providertest.Start(t, providertest.Options{User: "devicesim", Password: conformanceTestPassword, Mailboxes: mailboxes})
	imap, smtp := server.Endpoints()
	logical, err := owner.ImportIMAP(ctx, devicesim.IMAPAccount{
		IMAP: devicesim.Endpoint{Host: imap.Host, Port: imap.Port, Security: string(imap.Security)},
		SMTP: devicesim.Endpoint{Host: smtp.Host, Port: smtp.Port, Security: string(smtp.Security)},
		User: "devicesim", Password: conformanceTestPassword, Address: "devicesim@example.test",
	})
	if err != nil {
		t.Fatalf("ImportIMAP = %v", err)
	}
	if err := owner.ProviderSync(ctx, logical); err != nil {
		t.Fatalf("ProviderSync = %v", err)
	}
	var location devicesim.MessageLocation
	waitForTenant(t, 60*time.Second, "the seeded message", func() bool {
		var found bool
		location, found, err = owner.FindMessage(ctx, logical, "Devicesim hello")
		if err != nil {
			t.Fatalf("FindMessage = %v", err)
		}
		return found
	})
	if location.MessageID == "" || !slices.Contains(location.MailboxPaths, "INBOX") {
		t.Fatalf("seeded message = %+v", location)
	}

	// A draft sent by a scheduled job.
	draftID := fmt.Sprintf("devicesim-%d", time.Now().UnixNano())
	revision, err := owner.SaveDraft(ctx, devicesim.Draft{Logical: logical, ID: draftID, From: "devicesim@example.test", To: []string{"Grace <grace@example.test>"}, Subject: "Devicesim scheduled send", Body: "Sent by a scheduled job."})
	if err != nil || revision == "" {
		t.Fatalf("SaveDraft = %q, %v", revision, err)
	}
	jobID := draftID + "-send"
	payload, _ := json.Marshal(map[string]any{"draft_id": draftID, "to": []string{"Grace"}, "subject": "Devicesim scheduled send"})
	if state, err := owner.ScheduleJob(ctx, devicesim.Job{Logical: logical, ID: jobID, Kind: "scheduled_send", DueAt: time.Now().Add(3 * time.Second), Payload: payload}); err != nil || state != "applied" {
		t.Fatalf("ScheduleJob = %q, %v", state, err)
	}
	waitForTenant(t, 60*time.Second, "the scheduled send at the provider", func() bool {
		return slices.ContainsFunc(server.Submissions(), func(submission providertest.Submission) bool {
			return bytes.Contains(submission.Message, []byte("<"+draftID+"@devicesim.test>"))
		})
	})
	waitForTenant(t, 30*time.Second, "the send job done", func() bool {
		jobs, err := owner.Jobs(ctx, logical, "scheduled_send")
		if err != nil {
			t.Fatalf("Jobs = %v", err)
		}
		return slices.ContainsFunc(jobs, func(job devicesim.JobState) bool { return job.ID == jobID && job.State == "done" })
	})

	// An iPhone joins with the owner's code; the owner approves it.
	code, err := owner.CreateJoinOffer(ctx)
	if err != nil {
		t.Fatalf("CreateJoinOffer = %v", err)
	}
	newcomerConfig := devicesim.Config{StateDir: devicesimStateDir(t, "newcomer"), Dial: p1.cfg.ClientAddress, RootCAs: roots}
	pending, err := devicesim.SubmitJoin(ctx, newcomerConfig, code, "Devicesim iPhone", devicesim.PlatformIOS)
	if err != nil {
		t.Fatalf("SubmitJoin = %v", err)
	}
	if err := owner.ApproveJoin(ctx, code.OfferID); err != nil {
		t.Fatalf("ApproveJoin = %v", err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	newcomer, err := pending.Wait(waitCtx)
	cancel()
	if err != nil {
		t.Fatalf("Wait = %v", err)
	}
	if joined := newcomer.Membership(); joined.AccountID != membership.AccountID || joined.NodeID != membership.NodeID || joined.Platform != devicesim.PlatformIOS || joined.DeviceID == membership.DeviceID {
		t.Fatalf("newcomer membership = %+v", joined)
	}
	devicesimStatus(t, ctx, newcomer, "newcomer")

	// No Central link: the deletion order is refused.
	_, err = owner.DeletionOrder(ctx)
	var problem *devicesim.ProblemError
	if !errors.As(err, &problem) || problem.Response.Status != http.StatusNotFound || !bytes.Contains(problem.Response.Body, []byte("no-link")) {
		t.Fatalf("DeletionOrder without a link = %v", err)
	}

	// The erase authorization verifies under the Node's presented key.
	document, err := owner.EraseAuthorization(ctx)
	if err != nil {
		t.Fatalf("EraseAuthorization = %v", err)
	}
	presented := f.tenantIdentity(t, tenantID).Public().SigningPublic
	if _, err := eraseauth.Verify(document, membership.NodeID, linkwire.NodeSigningKeyDigest(presented), time.Now()); err != nil {
		t.Fatalf("erase authorization does not verify: %v (%s)", err, document)
	}

	// A restarted device continues its sequence.
	restarted, err := devicesim.Open(viaP1)
	if err != nil {
		t.Fatal(err)
	}
	if response, err := restarted.Do(ctx, http.MethodGet, "/v1/status", nil); err != nil || response.Status != http.StatusOK {
		t.Fatalf("restarted GET /v1/status = %+v, %v", response, err)
	}
}
