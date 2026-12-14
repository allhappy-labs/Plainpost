package sessionauth

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestSequenceWindowConsumesOnlyAHigherSequence(t *testing.T) {
	epoch, err := identity.NewTrustEpoch(7)
	if err != nil {
		t.Fatal(err)
	}
	principal := Principal{AccountID: testAccountID(t), ClientID: testDeviceID(t, "11111111-1111-4111-8111-111111111111"), NodeID: testDeviceID(t, "22222222-2222-4222-8222-222222222222"), TrustEpoch: epoch}
	window := NewSequenceWindow()
	if err := window.Consume(context.Background(), principal, 1, testSequenceDigest(1)); err != nil {
		t.Fatalf("first sequence = %v", err)
	}
	if err := window.Consume(context.Background(), principal, 1, sha256.Sum256([]byte("altered request"))); !errors.Is(err, ErrSequenceRejected) {
		t.Fatalf("altered sequence 1 = %v, want ErrSequenceRejected", err)
	}
	if err := window.Consume(context.Background(), principal, 3, testSequenceDigest(3)); err != nil {
		t.Fatalf("sequence after a gap = %v", err)
	}
	if err := window.Consume(context.Background(), principal, 2, testSequenceDigest(2)); !errors.Is(err, ErrSequenceRejected) {
		t.Fatalf("sequence below the last = %v, want ErrSequenceRejected", err)
	}
	terminal := principal
	terminal.ClientID = testDeviceID(t, "33333333-3333-4333-8333-333333333333")
	if err := window.Consume(context.Background(), terminal, ^uint64(0), testSequenceDigest(^uint64(0))); err != nil {
		t.Fatalf("maximum sequence = %v", err)
	}
	if err := window.Consume(context.Background(), terminal, 1, testSequenceDigest(1)); !errors.Is(err, ErrSequenceRejected) {
		t.Fatalf("sequence after maximum = %v, want ErrSequenceRejected", err)
	}
}

// A Node that lost its sequence writes (a restored or reset database) must
// accept the client's next sequence instead of waiting for a value the client
// already used; every value is still accepted at most once.
func TestSequenceWindowResyncsAClientAheadOfTheNode(t *testing.T) {
	window, principal := NewSequenceWindow(), testPrincipal(t)
	digest := sha256.Sum256([]byte("request 153"))
	if err := window.Consume(context.Background(), principal, 153, digest); err != nil {
		t.Fatalf("first sequence 153 with no record = %v", err)
	}
	if err := window.Consume(context.Background(), principal, 153, digest); !errors.Is(err, ErrSequenceAlreadyConsumed) {
		t.Fatalf("exact replay = %v, want ErrSequenceAlreadyConsumed", err)
	}
	for _, sequence := range []uint64{1, 99, 152} {
		err := window.Consume(context.Background(), principal, sequence, testSequenceDigest(sequence))
		var rejection SequenceRejection
		if !errors.Is(err, ErrSequenceRejected) || !errors.As(err, &rejection) || rejection.Last != 153 {
			t.Fatalf("sequence %d = %v, want a rejection naming last 153", sequence, err)
		}
	}
	if err := window.Consume(context.Background(), principal, 154, testSequenceDigest(154)); err != nil {
		t.Fatalf("next sequence = %v", err)
	}
}

func TestSequenceWindowConcurrentExactSequenceHasOneWinner(t *testing.T) {
	window, principal := NewSequenceWindow(), testPrincipal(t)
	start, results := make(chan struct{}), make(chan error, 2)
	var group sync.WaitGroup
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			results <- window.Consume(context.Background(), principal, 1, testSequenceDigest(1))
		}()
	}
	close(start)
	group.Wait()
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatalf("concurrent duplicate outcomes = %v, %v", first, second)
	}
}

func TestSequenceWindowRecognizesOnlyTheExactConsumedRequest(t *testing.T) {
	window, principal := NewSequenceWindow(), testPrincipal(t)
	digest := sha256.Sum256([]byte("canonical request transcript"))
	if err := window.Consume(context.Background(), principal, 1, digest); err != nil {
		t.Fatalf("first request = %v", err)
	}
	if err := window.Consume(context.Background(), principal, 1, digest); !errors.Is(err, ErrSequenceAlreadyConsumed) {
		t.Fatalf("exact consumed retry = %v, want ErrSequenceAlreadyConsumed", err)
	}
	if err := window.Consume(context.Background(), principal, 1, sha256.Sum256([]byte("altered canonical request transcript"))); !errors.Is(err, ErrSequenceRejected) {
		t.Fatalf("altered consumed retry = %v, want ErrSequenceRejected", err)
	}
}

func testSequenceDigest(sequence uint64) [32]byte { return sha256.Sum256([]byte{byte(sequence)}) }

func testAccountID(t *testing.T) identity.AccountID {
	t.Helper()
	value, err := identity.ParseAccountID("00000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func testDeviceID(t *testing.T, value string) identity.DeviceID {
	t.Helper()
	result, err := identity.ParseDeviceID(value)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func testPrincipal(t *testing.T) Principal {
	t.Helper()
	epoch, err := identity.NewTrustEpoch(7)
	if err != nil {
		t.Fatal(err)
	}
	return Principal{AccountID: testAccountID(t), ClientID: testDeviceID(t, "11111111-1111-4111-8111-111111111111"), NodeID: testDeviceID(t, "22222222-2222-4222-8222-222222222222"), TrustEpoch: epoch}
}
