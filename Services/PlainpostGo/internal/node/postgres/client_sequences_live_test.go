package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestLiveClientSequenceCASRejectsReplayReorderAndTransplant(t *testing.T) {
	repository, _ := liveSchema(t)
	if err := repository.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	principal := liveSequencePrincipal(t, 7, "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000003")
	if err := repository.Consume(context.Background(), principal, 1, liveSequenceDigest(1)); err != nil {
		t.Fatalf("first sequence = %v", err)
	}
	if err := repository.Consume(context.Background(), principal, 1, sha256.Sum256([]byte("altered request"))); !errors.Is(err, sessionauth.ErrSequenceRejected) {
		t.Fatalf("altered sequence 1 = %v", err)
	}
	if err := repository.Consume(context.Background(), principal, 2, liveSequenceDigest(2)); err != nil {
		t.Fatalf("ordered second sequence = %v", err)
	}
	transplanted := liveSequencePrincipal(t, 7, "00000000-0000-4000-8000-000000000004", "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000003")
	if err := repository.Consume(context.Background(), transplanted, 1, liveSequenceDigest(1)); err != nil {
		t.Fatalf("account-scoped sequence = %v", err)
	}
	epochChanged := principal
	epochChanged.TrustEpoch, _ = identity.NewTrustEpoch(8)
	if err := repository.Consume(context.Background(), epochChanged, 1, liveSequenceDigest(1)); err != nil {
		t.Fatalf("epoch-scoped sequence = %v", err)
	}
	if _, err := repository.pool.Exec(context.Background(), `UPDATE node_client_sequences SET last_sequence=99 WHERE account_id=$1 AND client_id=$2 AND node_id=$3 AND trust_epoch=7`, principal.AccountID.String(), principal.ClientID.String(), principal.NodeID.String()); err != nil {
		t.Fatal(err)
	}
	if err := repository.Consume(context.Background(), principal, 3, liveSequenceDigest(3)); !errors.Is(err, sessionauth.ErrSequenceRejected) {
		t.Fatalf("sequence below a raised record = %v", err)
	}
}

// The incident: the Node's record said 99 while the client, which had used
// every value through 152, sent 153. A higher signed sequence is the new
// position; values at or below it stay refused, and the exact request stays
// "consumed". A reset Node (no record) starts at whatever the client sends.
func TestLiveClientSequenceResyncsAClientAheadOfTheNode(t *testing.T) {
	repository, _ := liveSchema(t)
	if err := repository.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	principal := liveSequencePrincipal(t, 7, "00000000-0000-4000-8000-000000000011", "00000000-0000-4000-8000-000000000012", "00000000-0000-4000-8000-000000000013")
	if err := repository.Consume(context.Background(), principal, 99, liveSequenceDigest(99)); err != nil {
		t.Fatalf("first sequence 99 with no record = %v", err)
	}
	if err := repository.Consume(context.Background(), principal, 153, liveSequenceDigest(153)); err != nil {
		t.Fatalf("sequence 153 over a record of 99 = %v", err)
	}
	if err := repository.Consume(context.Background(), principal, 153, liveSequenceDigest(153)); !errors.Is(err, sessionauth.ErrSequenceAlreadyConsumed) {
		t.Fatalf("exact replay of 153 = %v", err)
	}
	for _, sequence := range []uint64{1, 100, 152, 153} {
		digest := liveSequenceDigest(sequence)
		if sequence == 153 {
			digest = sha256.Sum256([]byte("altered request"))
		}
		err := repository.Consume(context.Background(), principal, sequence, digest)
		var rejection sessionauth.SequenceRejection
		if !errors.Is(err, sessionauth.ErrSequenceRejected) || !errors.As(err, &rejection) || rejection.Last != 153 {
			t.Fatalf("sequence %d = %v, want a rejection naming 153", sequence, err)
		}
	}
	if err := repository.Consume(context.Background(), principal, 154, liveSequenceDigest(154)); err != nil {
		t.Fatalf("next sequence = %v", err)
	}
	if err := repository.Reconcile(context.Background(), principal, 200, liveSequenceDigest(200)); !errors.Is(err, sessionauth.ErrSequenceRejected) {
		t.Fatalf("stale reconcile above the record = %v", err)
	}
	if err := repository.Consume(context.Background(), principal, 155, liveSequenceDigest(155)); err != nil {
		t.Fatalf("reconcile advanced the record: %v", err)
	}
}

// The device list's "not seen" hint: each client's newest accepted request on
// this Node, over every trust epoch. A refused or replayed request doesn't
// move it, and another account's or another Node's streams never show.
func TestLiveClientLastSeenIsTheNewestAcceptedRequest(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	const accountText, nodeText = "00000000-0000-4000-8000-000000000021", "00000000-0000-4000-8000-000000000023"
	phone := liveSequencePrincipal(t, 3, accountText, "00000000-0000-4000-8000-000000000022", nodeText)
	mac := liveSequencePrincipal(t, 3, accountText, "00000000-0000-4000-8000-000000000024", nodeText)
	otherAccount := liveSequencePrincipal(t, 3, "00000000-0000-4000-8000-000000000025", "00000000-0000-4000-8000-000000000026", nodeText)
	otherNode := liveSequencePrincipal(t, 3, accountText, "00000000-0000-4000-8000-000000000027", "00000000-0000-4000-8000-000000000028")
	for _, principal := range []sessionauth.Principal{phone, mac, otherAccount, otherNode} {
		if err := repository.Consume(ctx, principal, 1, liveSequenceDigest(1)); err != nil {
			t.Fatal(err)
		}
	}
	// The phone's old epoch was last used long ago; its new one today. The Mac
	// was last heard from 23 days ago.
	nextEpoch := phone
	nextEpoch.TrustEpoch, _ = identity.NewTrustEpoch(4)
	if err := repository.Consume(ctx, nextEpoch, 1, liveSequenceDigest(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, `UPDATE node_client_sequences SET updated_at=clock_timestamp() - interval '40 days' WHERE client_id=$1 AND trust_epoch=3`, phone.ClientID.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, `UPDATE node_client_sequences SET updated_at=clock_timestamp() - interval '23 days' WHERE client_id=$1`, mac.ClientID.String()); err != nil {
		t.Fatal(err)
	}
	// A replay and a stale sequence from the Mac are refused and change nothing.
	if err := repository.Consume(ctx, mac, 1, liveSequenceDigest(1)); !errors.Is(err, sessionauth.ErrSequenceAlreadyConsumed) {
		t.Fatalf("replay = %v", err)
	}
	seen, err := repository.ClientLastSeen(ctx, phone.AccountID, phone.NodeID)
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Fatalf("last seen = %v, want the phone and the Mac only", seen)
	}
	if age := time.Since(seen[phone.ClientID]); age < 0 || age > time.Hour {
		t.Fatalf("phone last seen %v ago, want its newest epoch's request", age)
	}
	if age := time.Since(seen[mac.ClientID]); age < 23*24*time.Hour || age > 23*24*time.Hour+time.Hour {
		t.Fatalf("Mac last seen %v ago, want 23 days", age)
	}
	quiet, _ := identity.ParseDeviceID("00000000-0000-4000-8000-000000000029")
	if empty, err := repository.ClientLastSeen(ctx, phone.AccountID, quiet); err != nil || len(empty) != 0 {
		t.Fatalf("a Node with no requests = %v, %v", empty, err)
	}
}

func TestLiveClientSequenceCASAllowsOneConcurrentExactRequestAndSurvivesReopen(t *testing.T) {
	repository, schema := liveSchema(t)
	if err := repository.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	principal := liveSequencePrincipal(t, 7, "00000000-0000-4000-8000-000000000011", "00000000-0000-4000-8000-000000000012", "00000000-0000-4000-8000-000000000013")
	start, results := make(chan struct{}), make(chan error, 2)
	var group sync.WaitGroup
	for range 2 {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			results <- repository.Consume(context.Background(), principal, 1, liveSequenceDigest(1))
		}()
	}
	close(start)
	group.Wait()
	first, second := <-results, <-results
	if !((first == nil && errors.Is(second, sessionauth.ErrSequenceAlreadyConsumed)) || (second == nil && errors.Is(first, sessionauth.ErrSequenceAlreadyConsumed))) {
		t.Fatalf("concurrent exact outcomes = %v, %v", first, second)
	}
	// A fresh pool against the same schema proves sequence state is not an
	// in-memory replay guard that resets on Node restart.
	url := testPostgresURLWithSchema(t, schema)
	repository.Close()
	reopened, err := Open(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	if err := reopened.Consume(context.Background(), principal, 1, liveSequenceDigest(1)); !errors.Is(err, sessionauth.ErrSequenceAlreadyConsumed) {
		t.Fatalf("restart replay = %v", err)
	}
	if err := reopened.Consume(context.Background(), principal, 2, liveSequenceDigest(2)); err != nil {
		t.Fatalf("restart next sequence = %v", err)
	}
}

func TestLiveClientSequenceCASNeverGoesBackwardDuringConcurrentDifferentSequences(t *testing.T) {
	repository, _ := liveSchema(t)
	if err := repository.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	principal := liveSequencePrincipal(t, 7, "00000000-0000-4000-8000-000000000031", "00000000-0000-4000-8000-000000000032", "00000000-0000-4000-8000-000000000033")
	start := make(chan struct{})
	results := map[uint64]error{}
	var mu sync.Mutex
	var group sync.WaitGroup
	for _, sequence := range []uint64{1, 2} {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			err := repository.Consume(context.Background(), principal, sequence, liveSequenceDigest(sequence))
			mu.Lock()
			results[sequence] = err
			mu.Unlock()
		}()
	}
	close(start)
	group.Wait()
	// 2 is above any record either request can leave, so it always lands;
	// 1 lands only if it got there first, and never after 2.
	if results[2] != nil {
		t.Fatalf("higher concurrent sequence = %v", results[2])
	}
	if err := results[1]; err != nil && !errors.Is(err, sessionauth.ErrSequenceRejected) {
		t.Fatalf("lower concurrent sequence = %v", err)
	}
	if err := repository.Consume(context.Background(), principal, 2, liveSequenceDigest(2)); !errors.Is(err, sessionauth.ErrSequenceAlreadyConsumed) {
		t.Fatalf("record after the race is not 2: %v", err)
	}
}

func TestLiveClientSequencePrivacyScanDetectsDeliberateContaminationAndKeepsCursorRowsClean(t *testing.T) {
	repository, _ := liveSchema(t)
	if err := repository.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	principal := liveSequencePrincipal(t, 7, "00000000-0000-4000-8000-000000000021", "00000000-0000-4000-8000-000000000022", "00000000-0000-4000-8000-000000000023")
	if err := repository.Consume(context.Background(), principal, 1, liveSequenceDigest(1)); err != nil {
		t.Fatal(err)
	}
	marker := "task5-private-marker"
	markerForms := []string{marker, base64.RawURLEncoding.EncodeToString([]byte(marker)), base64.StdEncoding.EncodeToString([]byte(marker)), hex.EncodeToString([]byte(marker))}
	transaction, err := repository.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer transaction.Rollback(context.Background())
	if _, err := transaction.Exec(context.Background(), "CREATE TEMP TABLE task5_privacy_probe(value TEXT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	for _, form := range markerForms {
		if _, err := transaction.Exec(context.Background(), "INSERT INTO task5_privacy_probe(value) VALUES($1)", form); err != nil {
			t.Fatal(err)
		}
	}
	var contaminated int
	if err := transaction.QueryRow(context.Background(), "SELECT count(*) FROM task5_privacy_probe WHERE value = ANY($1)", markerForms).Scan(&contaminated); err != nil || contaminated != len(markerForms) {
		t.Fatalf("privacy contamination category=probe count=%d query_failed=%t", contaminated, err != nil)
	}
	var rawRows, base64Rows, hexRows []byte
	if err := transaction.QueryRow(context.Background(), `
		SELECT
			coalesce(string_agg(account_id::text||client_id::text||node_id::text||trust_epoch::text||last_sequence::text, ''), ''),
			coalesce(encode(convert_to(string_agg(account_id::text||client_id::text||node_id::text||trust_epoch::text||last_sequence::text, ''), 'UTF8'), 'base64'), ''),
			coalesce(encode(convert_to(string_agg(account_id::text||client_id::text||node_id::text||trust_epoch::text||last_sequence::text, ''), 'UTF8'), 'hex'), '')
		FROM node_client_sequences`).Scan(&rawRows, &base64Rows, &hexRows); err != nil {
		t.Fatal(err)
	}
	for _, form := range markerForms {
		if bytes.Contains(rawRows, []byte(form)) || bytes.Contains(base64Rows, []byte(form)) || bytes.Contains(hexRows, []byte(form)) {
			t.Fatal("privacy cursor rows category=marker matches>0")
		}
	}
}

func liveSequenceDigest(sequence uint64) [32]byte { return sha256.Sum256([]byte{byte(sequence)}) }

func liveSequencePrincipal(t *testing.T, epoch uint64, accountText, clientText, nodeText string) sessionauth.Principal {
	t.Helper()
	account, err := identity.ParseAccountID(accountText)
	if err != nil {
		t.Fatal(err)
	}
	client, err := identity.ParseDeviceID(clientText)
	if err != nil {
		t.Fatal(err)
	}
	node, err := identity.ParseDeviceID(nodeText)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrustEpoch(epoch)
	if err != nil {
		t.Fatal(err)
	}
	return sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: trust}
}

func testPostgresURLWithSchema(t *testing.T, schema string) string {
	t.Helper()
	parsed, err := url.Parse(os.Getenv("TEST_POSTGRES_URL"))
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// TestLiveClientSequenceConsumeUnderTrustChecksTheStoredHead: a request
// authorized against a kept trust head consumes its sequence only while that
// head is still the stored one (same revision and nonce, for this account
// and Node); any head write since, by any process, consumes nothing.
// Replay, reorder and exact-retry answers are Consume's.
func TestLiveClientSequenceConsumeUnderTrustChecksTheStoredHead(t *testing.T) {
	repository, _ := liveSchema(t)
	ctx := context.Background()
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	principal := liveSequencePrincipal(t, 7, "00000000-0000-4000-8000-000000000031", "00000000-0000-4000-8000-000000000032", "00000000-0000-4000-8000-000000000033")
	nonce := func(seed byte) []byte { return bytes.Repeat([]byte{seed}, 12) }
	writeHead := func(revision int64, payloadNonce []byte, node string) {
		t.Helper()
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_trust_head(singleton,account_id,node_id,state_revision,algorithm,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key)
VALUES(true,$1,$2,$3,'aes-256-gcm+hkdf-sha256-trust-head-envelope-v1',$4,$5,1,$6,$7)
ON CONFLICT (tenant_id,singleton) DO UPDATE SET node_id=EXCLUDED.node_id,state_revision=EXCLUDED.state_revision,payload_nonce=EXCLUDED.payload_nonce`,
			principal.AccountID.String(), node, revision, payloadNonce, bytes.Repeat([]byte{9}, 32), bytes.Repeat([]byte{byte(revision)}, 12), bytes.Repeat([]byte{8}, 48)); err != nil {
			t.Fatal(err)
		}
	}
	last := func() uint64 {
		t.Helper()
		var value uint64
		if err := repository.pool.QueryRow(ctx, `SELECT last_sequence FROM node_client_sequences WHERE account_id=$1 AND client_id=$2`, principal.AccountID.String(), principal.ClientID.String()).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	stamp := sessionauth.TrustStamp{Revision: 5, Nonce: nonce(1)}
	if err := repository.ConsumeUnderTrust(ctx, principal, 1, liveSequenceDigest(1), stamp); !errors.Is(err, sessionauth.ErrTrustHeadChanged) {
		t.Fatalf("no stored head = %v, want ErrTrustHeadChanged", err)
	}
	writeHead(5, nonce(1), principal.NodeID.String())
	if err := repository.ConsumeUnderTrust(ctx, principal, 1, liveSequenceDigest(1), stamp); err != nil {
		t.Fatalf("first sequence under the stored head = %v", err)
	}
	if err := repository.ConsumeUnderTrust(ctx, principal, 1, liveSequenceDigest(1), stamp); !errors.Is(err, sessionauth.ErrSequenceAlreadyConsumed) {
		t.Fatalf("exact replay = %v, want ErrSequenceAlreadyConsumed", err)
	}
	var rejection sessionauth.SequenceRejection
	if err := repository.ConsumeUnderTrust(ctx, principal, 1, sha256.Sum256([]byte("altered")), stamp); !errors.As(err, &rejection) || rejection.Last != 1 {
		t.Fatalf("altered replay = %v, want a rejection naming 1", err)
	}
	for name, changed := range map[string]sessionauth.TrustStamp{
		"another nonce":    {Revision: 5, Nonce: nonce(2)},
		"another revision": {Revision: 6, Nonce: nonce(1)},
		"no nonce":         {Revision: 5},
	} {
		if err := repository.ConsumeUnderTrust(ctx, principal, 2, liveSequenceDigest(2), changed); !errors.Is(err, sessionauth.ErrTrustHeadChanged) {
			t.Fatalf("%s = %v, want ErrTrustHeadChanged", name, err)
		}
	}
	if got := last(); got != 1 {
		t.Fatalf("a refused head consumed: last %d", got)
	}
	// Another process writes the head (a revocation): the kept stamp no
	// longer consumes anything.
	writeHead(6, nonce(3), principal.NodeID.String())
	if err := repository.ConsumeUnderTrust(ctx, principal, 2, liveSequenceDigest(2), stamp); !errors.Is(err, sessionauth.ErrTrustHeadChanged) {
		t.Fatalf("after another head write = %v, want ErrTrustHeadChanged", err)
	}
	if got := last(); got != 1 {
		t.Fatalf("a changed head consumed: last %d", got)
	}
	current := sessionauth.TrustStamp{Revision: 6, Nonce: nonce(3)}
	if err := repository.ConsumeUnderTrust(ctx, principal, 2, liveSequenceDigest(2), current); err != nil {
		t.Fatalf("under the current head = %v", err)
	}
	// A head for another Node never matches.
	writeHead(6, nonce(3), "00000000-0000-4000-8000-000000000099")
	if err := repository.ConsumeUnderTrust(ctx, principal, 3, liveSequenceDigest(3), current); !errors.Is(err, sessionauth.ErrTrustHeadChanged) {
		t.Fatalf("a head for another Node = %v, want ErrTrustHeadChanged", err)
	}
	writeHead(7, nonce(4), principal.NodeID.String())
	current = sessionauth.TrustStamp{Revision: 7, Nonce: nonce(4)}
	// Concurrent exact requests: one consumes.
	var wg sync.WaitGroup
	results := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- repository.ConsumeUnderTrust(ctx, principal, 3, liveSequenceDigest(3), current)
		}()
	}
	wg.Wait()
	close(results)
	accepted := 0
	for err := range results {
		switch {
		case err == nil:
			accepted++
		case errors.Is(err, sessionauth.ErrSequenceAlreadyConsumed):
		default:
			t.Fatalf("concurrent exact request = %v", err)
		}
	}
	if accepted != 1 {
		t.Fatalf("%d concurrent exact requests consumed, want 1", accepted)
	}
}
