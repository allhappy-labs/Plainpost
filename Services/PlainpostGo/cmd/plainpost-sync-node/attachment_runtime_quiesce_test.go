package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/attachment"
	"github.com/allhappy-labs/plainpost/services/internal/node/config"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	nodepostgres "github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestNodeAttachmentsStopWaitsForActiveQuiesceLease(t *testing.T) {
	account := identity.AccountID{1}
	quiescer := &testAttachmentQuiescer{}
	lifecycle := &nodeAttachments{started: true, account: account, quiescer: quiescer}
	release, err := lifecycle.Quiesce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan error, 1)
	go func() { stopped <- lifecycle.Stop() }()
	select {
	case err := <-stopped:
		t.Fatalf("Stop completed under active lease: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	release()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Stop did not complete after lease release")
	}
	if _, err := lifecycle.Quiesce(context.Background()); err == nil {
		t.Fatal("Quiesce succeeded after Stop began")
	}
}

func TestNodeAttachmentsStopFencesBlockedStart(t *testing.T) {
	started := make(chan struct{})
	continueStart := make(chan struct{})
	lifecycle := &nodeAttachments{backendFactory: func(context.Context, config.Config) (nodeAttachmentBackend, error) {
		close(started)
		<-continueStart
		return nodeAttachmentBackend{}, errors.New("backend did not open")
	}}
	startDone := make(chan error, 1)
	go func() {
		_, err := lifecycle.Start(context.Background(), identity.AccountID{9}, testPartSource{})
		startDone <- err
	}()
	<-started
	stopped := make(chan error, 1)
	go func() { stopped <- lifecycle.Stop() }()
	select {
	case <-stopped:
		t.Fatal("Stop completed while Start initialization was blocked")
	case <-time.After(25 * time.Millisecond):
	}
	close(continueStart)
	if err := <-startDone; err == nil {
		t.Fatal("Start succeeded after Stop fenced it")
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if _, err := lifecycle.Start(context.Background(), identity.AccountID{9}, testPartSource{}); err == nil {
		t.Fatal("Start succeeded after Stop")
	}
}

func TestNodeAttachmentsCloseFencesBlockedStart(t *testing.T) {
	started, continueStart := make(chan struct{}), make(chan struct{})
	lifecycle := &nodeAttachments{backendFactory: func(context.Context, config.Config) (nodeAttachmentBackend, error) {
		close(started)
		<-continueStart
		return nodeAttachmentBackend{}, errors.New("backend did not open")
	}}
	startDone := make(chan error, 1)
	go func() {
		_, err := lifecycle.Start(context.Background(), identity.AccountID{10}, testPartSource{})
		startDone <- err
	}()
	<-started
	closed := make(chan error, 1)
	go func() { closed <- lifecycle.Close() }()
	select {
	case <-closed:
		t.Fatal("Close completed while Start initialization was blocked")
	case <-time.After(25 * time.Millisecond):
	}
	close(continueStart)
	if err := <-startDone; err == nil {
		t.Fatal("Start succeeded after Close fenced it")
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}

func TestNodeAttachmentsStopCleansSuccessfullyOpenedStartResources(t *testing.T) {
	entered, releaseMaintenance := make(chan struct{}), make(chan struct{})
	backend := &countingCloser{}
	policy := &blockingAttachmentPolicy{entered: entered, release: releaseMaintenance}
	lifecycle := &nodeAttachments{
		backendFactory: func(context.Context, config.Config) (nodeAttachmentBackend, error) {
			return nodeAttachmentBackend{close: backend}, nil
		},
		policyFactory: func(context.Context, *nodepostgres.Repository, secrets.SecretStore, attachment.PartSource, attachment.BlobStore, uint64) (nodeAttachmentPolicy, error) {
			return policy, nil
		},
	}
	started := make(chan error, 1)
	go func() {
		_, err := lifecycle.Start(context.Background(), identity.AccountID{11}, testPartSource{})
		started <- err
	}()
	<-entered
	stopped := make(chan error, 1)
	go func() { stopped <- lifecycle.Stop() }()
	select {
	case <-stopped:
		t.Fatal("Stop completed while successful Start was blocked in maintenance")
	case <-time.After(25 * time.Millisecond):
	}
	close(releaseMaintenance)
	if err := <-started; err == nil {
		t.Fatal("Start published after Stop")
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if backend.count() != 1 || policy.count() != 1 {
		t.Fatalf("cleanup counts backend=%d policy=%d", backend.count(), policy.count())
	}
	lifecycle.mu.Lock()
	published := lifecycle.backend.close != nil || lifecycle.policy != nil || lifecycle.quiescer != nil || !lifecycle.account.IsZero()
	lifecycle.mu.Unlock()
	if published {
		t.Fatal("stopped Start published lifecycle resources")
	}
}

func TestNodeAttachmentsCloseRefusesQuiesceBeforeTerminalClosure(t *testing.T) {
	account := identity.AccountID{2}
	lifecycle := &nodeAttachments{started: true, account: account, quiescer: testAttachmentQuiescer{}}
	release, err := lifecycle.Quiesce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- lifecycle.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close completed under active lease: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	if _, err := lifecycle.Quiesce(context.Background()); err == nil {
		t.Fatal("Quiesce succeeded after Close began")
	}
	release()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not complete after lease release")
	}
}

func TestNodeAttachmentsPurgeAccountRequiresStartedExactAccount(t *testing.T) {
	account := identity.AccountID{3}
	policy := &purgingAttachmentPolicy{}
	lifecycle := &nodeAttachments{started: true, account: account, policy: policy}
	if err := lifecycle.PurgeAccount(context.Background(), identity.AccountID{4}); err == nil {
		t.Fatal("PurgeAccount accepted a foreign account")
	}
	if err := lifecycle.PurgeAccount(context.Background(), account); err != nil {
		t.Fatalf("PurgeAccount failed for the started account: %v", err)
	}
	if policy.account != account {
		t.Fatalf("purged account = %v, want %v", policy.account, account)
	}
}

func TestNodeAttachmentsStopWaitsForPurge(t *testing.T) {
	account := identity.AccountID{5}
	policy := &purgingAttachmentPolicy{entered: make(chan struct{}), release: make(chan struct{})}
	lifecycle := &nodeAttachments{started: true, account: account, policy: policy}
	purgeDone := make(chan error, 1)
	go func() { purgeDone <- lifecycle.PurgeAccount(context.Background(), account) }()
	<-policy.entered
	stopDone := make(chan error, 1)
	go func() { stopDone <- lifecycle.Stop() }()
	select {
	case err := <-stopDone:
		t.Fatalf("Stop completed during purge: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(policy.release)
	if err := <-purgeDone; err != nil {
		t.Fatal(err)
	}
	if err := <-stopDone; err != nil {
		t.Fatal(err)
	}
}

type testAttachmentQuiescer struct{}

func (testAttachmentQuiescer) QuiesceAccount(context.Context, identity.AccountID) (func(), error) {
	return func() {}, nil
}

var _ = errors.Is

type testPartSource struct{}

func (testPartSource) FetchPart(context.Context, identity.LogicalMailboxID, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("unused")
}

var _ attachment.PartSource = testPartSource{}

type countingCloser struct {
	mu     sync.Mutex
	closes int
}

func (c *countingCloser) Close() error { c.mu.Lock(); c.closes++; c.mu.Unlock(); return nil }
func (c *countingCloser) count() int   { c.mu.Lock(); defer c.mu.Unlock(); return c.closes }

type blockingAttachmentPolicy struct {
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	closes  int
}

type purgingAttachmentPolicy struct {
	entered chan struct{}
	release chan struct{}
	account identity.AccountID
}

func (p *purgingAttachmentPolicy) SetDueWork(*duework.Signal) {}
func (p *purgingAttachmentPolicy) StartMaintenance(context.Context, identity.AccountID) error {
	return nil
}
func (p *purgingAttachmentPolicy) Ready(context.Context) error { return nil }
func (p *purgingAttachmentPolicy) Close() error                { return nil }
func (p *purgingAttachmentPolicy) QuiesceAccount(context.Context, identity.AccountID) (func(), error) {
	return func() {}, nil
}
func (p *purgingAttachmentPolicy) Hydrate(context.Context, attachment.AttachmentRef) (attachment.AttachmentInfo, error) {
	return attachment.AttachmentInfo{}, errors.New("unused")
}
func (p *purgingAttachmentPolicy) Open(context.Context, attachment.AttachmentRef) (attachment.AttachmentReader, error) {
	return nil, errors.New("unused")
}
func (p *purgingAttachmentPolicy) PurgeAccount(ctx context.Context, account identity.AccountID) error {
	p.account = account
	if p.entered != nil {
		close(p.entered)
		select {
		case <-p.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func (p *blockingAttachmentPolicy) SetDueWork(*duework.Signal) {}
func (p *blockingAttachmentPolicy) StartMaintenance(context.Context, identity.AccountID) error {
	close(p.entered)
	<-p.release
	return nil
}
func (p *blockingAttachmentPolicy) Ready(context.Context) error { return nil }
func (p *blockingAttachmentPolicy) Close() error                { p.mu.Lock(); p.closes++; p.mu.Unlock(); return nil }
func (p *blockingAttachmentPolicy) QuiesceAccount(context.Context, identity.AccountID) (func(), error) {
	return func() {}, nil
}
func (p *blockingAttachmentPolicy) Hydrate(context.Context, attachment.AttachmentRef) (attachment.AttachmentInfo, error) {
	return attachment.AttachmentInfo{}, errors.New("unused")
}
func (p *blockingAttachmentPolicy) Open(context.Context, attachment.AttachmentRef) (attachment.AttachmentReader, error) {
	return nil, errors.New("unused")
}
func (p *blockingAttachmentPolicy) count() int { p.mu.Lock(); defer p.mu.Unlock(); return p.closes }
