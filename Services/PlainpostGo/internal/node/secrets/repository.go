// Package secrets owns envelope-encrypted values stored by the Sync Node.
package secrets

import (
	"context"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/big"
	"sync"
	"sync/atomic"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantdb"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var (
	// ErrInvalid, ErrNotFound and ErrConflict are the mail core's secret port
	// errors (core/host), so errors keep their meaning across the port.
	ErrInvalid        = host.ErrSecretInvalid
	ErrNotFound       = host.ErrSecretNotFound
	ErrCorrupt        = errors.New("node secret envelope is invalid")
	ErrKeyUnavailable = errors.New("node secret master key is unavailable")
	ErrConflict       = host.ErrSecretConflict
	ErrUnavailable    = errors.New("node secret store is unavailable")
	// ErrInstallationMissing is LoadInstallation's answer for a store with no
	// installation state yet (a hosted tenant mid-create, or one whose
	// rollback could not finish). It is an ErrUnavailable for every caller
	// that does not tell them apart.
	ErrInstallationMissing = fmt.Errorf("%w: installation state is missing", ErrUnavailable)
)

var (
	errNonceRetry       = errors.New("secret nonce retry")
	errTransactionRetry = errors.New("secret transaction retry")
	errImpossibleState  = errors.New("impossible node secret key state")
)

const nodeSecretLockID int64 = 0x504c4e5345435245

type KeyVersion uint64

func (v KeyVersion) valid() bool { return v != 0 }

type SecretKind string

const (
	SecretKindCalendarSetupJournal SecretKind = "calendar_setup_journal"
	// SecretKindCalendarSetupDigestKey is the account-scoped random HMAC key for
	// calendar setup request digests.
	SecretKindCalendarSetupDigestKey SecretKind = "calendar_setup_digest_key"
	// SecretKindProviderImportDigestKey is the account-scoped random HMAC key
	// for imported provider credential digests.
	SecretKindProviderImportDigestKey SecretKind = "provider_import_digest_key"
	SecretKindCalendarOAuthCredential SecretKind = "calendar_oauth_credential"
	SecretKindCalendarPassword        SecretKind = "calendar_password"
	SecretKindProviderOAuthCredential SecretKind = "provider_oauth_credential"
	// SecretKindPendingProviderOAuthCredential is the account-scoped,
	// pre-assignment Gmail credential. Promotion creates the distinct
	// mailbox-scoped active credential only after durable assignment commits.
	SecretKindPendingProviderOAuthCredential SecretKind = "provider_oauth_pending_credential"
	SecretKindProviderPassword               SecretKind = "provider_password"
	SecretKindNodeSigningPrivateKey          SecretKind = "node_signing_private_key"
	SecretKindNodeAgreementPrivateKey        SecretKind = "node_agreement_private_key"
	// SecretKindNodeNoiseStaticPrivateKey is the distinct account-scoped,
	// 32-byte X25519 static private key reserved for Task 7 Noise sessions.
	// It is never interchangeable with the account's P-256 identity keys.
	SecretKindNodeNoiseStaticPrivateKey SecretKind = "node_noise_static_private_key"
	// SecretKindNodeCentralSessionCredentials holds the bounded opaque Task 7
	// Central renewal material only after Task 7 has parsed its canonical form.
	// The secret store deliberately does not parse the credential document.
	SecretKindNodeCentralSessionCredentials SecretKind = "node_central_session_credentials"
	// SecretKindSearchCursorAuthenticationKey is an account-scoped random
	// 32-byte HMAC key. It is generated once through SecretStore and is never
	// derived from a master, signing, agreement, or draft key.
	SecretKindSearchCursorAuthenticationKey SecretKind = "search_cursor_authentication_key"
	SecretKindDraftContentKey               SecretKind = "draft_content_key"
	// SecretKindAttachmentBlobLocatorKey is one random account-scoped 32-byte
	// key that names attachment blobs (their IDs and dedup). It is never
	// rotated: a new one would rename every blob.
	SecretKindAttachmentBlobLocatorKey SecretKind = "attachment_blob_locator_key"
	// SecretKindAttachmentBlobWrapRoot is the account-scoped root that wraps
	// attachment blobs' data keys, by generation: u64be(generation) ‖ key[32],
	// then, while a rotation rewraps, u64be(previous generation) ‖ key[32]
	// (attachment.wrapRootSet). A rotation mints a new generation, rewraps
	// every wrapper and drops the previous one; the blobs are not re-encrypted.
	SecretKindAttachmentBlobWrapRoot SecretKind = "attachment_blob_wrap_root"
)

type SecretRef struct {
	expectedCalendarGeneration uint64
	connection                 uuid.UUID
	account                    identity.AccountID
	scope                      string
	mailbox                    identity.LogicalMailboxID
	kind                       SecretKind
}

// NewCalendarSecretRef binds credentials to one account and calendar connection.
func NewCalendarSecretRef(account identity.AccountID, connection uuid.UUID, kind SecretKind) (SecretRef, error) {
	r := SecretRef{account: account, scope: "calendar", connection: connection, kind: kind}
	return r, r.validate()
}

// NewCalendarGenerationSecretRef fences credential promotion/refresh against a
// concurrent reconfiguration. The expected generation is an admission condition;
// envelope identity remains the stable account/connection/kind tuple.
func NewCalendarGenerationSecretRef(account identity.AccountID, connection uuid.UUID, generation uint64, kind SecretKind) (SecretRef, error) {
	r, err := NewCalendarSecretRef(account, connection, kind)
	if err != nil || generation == 0 {
		return SecretRef{}, ErrInvalid
	}
	r.expectedCalendarGeneration = generation
	return r, nil
}

func NewAccountSecretRef(account identity.AccountID, kind SecretKind) (SecretRef, error) {
	r := SecretRef{account: account, scope: "account", kind: kind}
	return r, r.validate()
}
func NewMailboxSecretRef(account identity.AccountID, mailbox identity.LogicalMailboxID, kind SecretKind) (SecretRef, error) {
	r := SecretRef{account: account, scope: "mailbox", mailbox: mailbox, kind: kind}
	return r, r.validate()
}

// Kind is the secret kind the ref names.
func (r SecretRef) Kind() SecretKind { return r.kind }

func (r SecretRef) validate() error {
	if r.account.IsZero() || r.scope != "calendar" && r.connection != uuid.Nil {
		return ErrInvalid
	}
	switch r.kind {
	case SecretKindCalendarOAuthCredential, SecretKindCalendarPassword, SecretKindCalendarSetupJournal:
		if r.scope != "calendar" || r.connection == uuid.Nil || r.mailbox != (identity.LogicalMailboxID{}) {
			return ErrInvalid
		}
	case SecretKindProviderOAuthCredential, SecretKindProviderPassword, SecretKindDraftContentKey:
		if r.scope != "mailbox" {
			return ErrInvalid
		}
	case SecretKindPendingProviderOAuthCredential,
		SecretKindNodeSigningPrivateKey, SecretKindNodeAgreementPrivateKey,
		SecretKindNodeNoiseStaticPrivateKey, SecretKindNodeCentralSessionCredentials,
		SecretKindSearchCursorAuthenticationKey, SecretKindAttachmentBlobLocatorKey, SecretKindAttachmentBlobWrapRoot,
		SecretKindCalendarSetupDigestKey, SecretKindProviderImportDigestKey:
		if r.scope != "account" {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	return nil
}

type SecretStore interface {
	Put(context.Context, SecretRef, []byte) error
	Get(context.Context, SecretRef) ([]byte, error)
	Delete(context.Context, SecretRef) error
	Rotate(context.Context, KeyVersion) error
}

// RevisionedSecretStore is compare-and-swap across processes, which an in-process
// lock can't give: PutIfRevision writes only over the revision GetRevision read,
// and answers ErrConflict otherwise (a missing secret included).
type RevisionedSecretStore interface {
	GetRevision(context.Context, SecretRef) ([]byte, uint64, error)
	PutIfRevision(context.Context, SecretRef, []byte, uint64) error
}

var _ RevisionedSecretStore = (*PostgresSecretStore)(nil)

// StoreOptions is intentionally useful only to in-package tests. Production
// callers use zero values and cannot choose an envelope primitive or key.
type StoreOptions struct {
	entropy               io.Reader
	batchSize             int
	failpoint             func(rotationCheckpoint) error
	installationFailpoint func(installationCheckpoint) error
	afterReadState        func()
}

type rotationCheckpoint string

const (
	afterStateBegin       rotationCheckpoint = "after-state-begin"
	afterFirstBatch       rotationCheckpoint = "after-first-batch"
	afterFinalBatch       rotationCheckpoint = "after-final-batch"
	beforeStablePromotion rotationCheckpoint = "before-stable-promotion"
)

// installationCheckpoint exists only for disposable PostgreSQL failure owners.
// It is deliberately unavailable to production callers.
type installationCheckpoint string

const (
	afterInstallationAccountInsert installationCheckpoint = "after-installation-account-insert"
	afterInstallationStateRewrite  installationCheckpoint = "after-installation-state-rewrite"
)

// InstallationRecord is the encrypted singleton's transient plaintext. It is
// not a SecretRef and cannot address an account or caller-selected key.
type InstallationRecord struct {
	Revision  uint64
	Plaintext []byte
}

type PostgresSecretStore struct {
	pool        tenantdb.DB
	keys        KeySet
	opts        StoreOptions
	keyMu       sync.Mutex
	keyLeases   int
	retiring    bool
	retireDone  chan struct{}
	lifecycleMu sync.Mutex
	operations  int
	closing     bool
	closeReady  chan struct{}
	closeDone   chan struct{}
	rotationMu  chan struct{}
	// admissionReadyUntil is when AdmissionReady's last passed check
	// expires (Unix nanoseconds; zero: none). Every key-state change this
	// store makes clears it.
	admissionReadyUntil atomic.Int64
	// admissionToken is the notice token AdmissionReady's last pass was
	// checked under, or nil when it passed while notices were not followed
	// (notices.go).
	admissionToken atomic.Pointer[stateToken]

	// notices and tenant are set by SetStateNotices; without them the store
	// keeps nothing between reads.
	notices *StateNotices
	tenant  tenant.ID
	// localChanges counts the changes this store made (changed).
	localChanges atomic.Uint64
	// keptState is the last validated key state, while notices are followed.
	keptState atomic.Pointer[keptKeyState]
	// keptEnvelopes are write-once secrets' sealed envelopes (GetWriteOnce).
	keptMu        sync.Mutex
	keptEnvelopes map[SecretRef]keptEnvelope
}

type keyState struct {
	state                    string
	active                   KeyVersion
	activeNonce, activeCheck []byte
	target                   KeyVersion
	targetNonce, targetCheck []byte
}

func NewPostgresSecretStore(ctx context.Context, pool tenantdb.DB, source MasterKeySource, options StoreOptions) (*PostgresSecretStore, error) {
	if pool == nil || source == nil {
		return nil, ErrUnavailable
	}
	keys, err := source.LoadMasterKeys()
	if err != nil {
		return nil, ErrKeyUnavailable
	}
	if options.batchSize == 0 {
		options.batchSize = 100
	}
	if options.entropy == nil {
		// Production callers deliberately cannot choose the entropy source.
		// A nil reader makes first-boot installation sealing fail as a generic
		// unavailable store, so always install the system CSPRNG default.
		options.entropy = rand.Reader
	}
	if options.batchSize < 1 || options.batchSize > 100 {
		wipe(wipeStoreConstructorCurrent, keys.Current[:])
		wipe(wipeStoreConstructorPrevious, keys.Previous[:])
		return nil, ErrInvalid
	}
	s := &PostgresSecretStore{
		pool:       pool,
		keys:       keys,
		opts:       options,
		closeReady: make(chan struct{}),
		closeDone:  make(chan struct{}),
		rotationMu: make(chan struct{}, 1),
	}
	// LoadMasterKeys returns arrays by value. The store owns its copied KeySet;
	// wipe this constructor-local transfer on every return path.
	defer wipe(wipeStoreConstructorCurrent, keys.Current[:])
	defer wipe(wipeStoreConstructorPrevious, keys.Previous[:])
	if err := s.initialize(ctx); err != nil {
		s.Close()
		return nil, publicOperationError(err)
	}
	return s, nil
}

// OpenPostgresSecretStoreReadOnly opens an existing key state without
// initializing, rotating, or retiring it. It is reserved for explicit local
// operator reads that must not change durable secret state.
func OpenPostgresSecretStoreReadOnly(ctx context.Context, pool tenantdb.DB, source MasterKeySource) (*PostgresSecretStore, error) {
	if pool == nil || source == nil {
		return nil, ErrUnavailable
	}
	keys, err := source.LoadMasterKeys()
	if err != nil {
		return nil, ErrKeyUnavailable
	}
	store := &PostgresSecretStore{
		pool:       pool,
		keys:       keys,
		closeReady: make(chan struct{}),
		closeDone:  make(chan struct{}),
		rotationMu: make(chan struct{}, 1),
	}
	defer wipe(wipeStoreConstructorCurrent, keys.Current[:])
	defer wipe(wipeStoreConstructorPrevious, keys.Previous[:])
	state, err := store.state(ctx)
	if err == nil {
		err = store.validateState(state)
	}
	if err == nil {
		err = store.Ready(ctx)
	}
	if err != nil {
		store.Close()
		return nil, publicOperationError(err)
	}
	return store, nil
}

func (s *PostgresSecretStore) available(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.closing {
		return ErrUnavailable
	}
	return nil
}

// beginOperation admits public work until closing starts and pins store-owned
// key arrays until its release runs. It deliberately does not use RWMutex:
// an already-queued Close writer would otherwise block later callers before
// they can observe their contexts or the closed state.
func (s *PostgresSecretStore) beginOperation(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.lifecycleMu.Lock()
	if s.closing {
		s.lifecycleMu.Unlock()
		return nil, ErrUnavailable
	}
	s.operations++
	s.lifecycleMu.Unlock()
	return func() {
		s.lifecycleMu.Lock()
		s.operations--
		if s.closing && s.operations == 0 {
			close(s.closeReady)
		}
		s.lifecycleMu.Unlock()
	}, nil
}

// beginKeyLease pins the current and previous key arrays without holding a
// reader lock across database work. Once retirement starts, later callers wait
// only until their context expires or the brief wipe completes.
func (s *PostgresSecretStore) beginKeyLease(ctx context.Context) (func(), error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.keyMu.Lock()
		if !s.retiring {
			s.keyLeases++
			s.keyMu.Unlock()
			return func() {
				s.keyMu.Lock()
				s.keyLeases--
				if s.retiring && s.keyLeases == 0 {
					s.completeRetirementLocked()
				}
				s.keyMu.Unlock()
			}, nil
		}
		done := s.retireDone
		s.keyMu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-done:
		}
	}
}

func (s *PostgresSecretStore) retirePrevious(ctx context.Context) error {
	s.keyMu.Lock()
	if !s.keys.HasPrevious || s.keys.PreviousVersion >= s.keys.CurrentVersion {
		s.keyMu.Unlock()
		return nil
	}
	if !s.retiring {
		s.retiring = true
		s.retireDone = make(chan struct{})
	}
	done := s.retireDone
	if s.retiring && s.keyLeases == 0 {
		s.completeRetirementLocked()
	}
	s.keyMu.Unlock()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *PostgresSecretStore) completeRetirementLocked() {
	s.changed()
	wipe(wipeStoreRetiredPrevious, s.keys.Previous[:])
	s.keys.HasPrevious = false
	s.retiring = false
	close(s.retireDone)
	s.retireDone = nil
}

func (s *PostgresSecretStore) initialize(ctx context.Context) error {
	if err := s.available(ctx); err != nil {
		return err
	}
	if err := retryRotationBatch(ctx, func() error {
		return s.withTx(ctx, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(coalesce(current_setting('plainpost.tenant_id', true), ''), $1))", nodeSecretLockID); err != nil {
				return unavailable(err)
			}
			st, found, err := loadState(ctx, tx, true)
			if err != nil {
				return normalizeStateLoad(err, true)
			}
			if found {
				return s.validateState(st)
			}
			var count int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM node_secrets").Scan(&count); err != nil {
				return unavailable(err)
			}
			if count != 0 {
				return ErrCorrupt
			}
			nonce, check, err := sealKeyCheck(&s.keys.Current, s.keys.CurrentVersion)
			if err != nil {
				return err
			}
			defer wipe(wipeStoreInitializeNonce, nonce)
			defer wipe(wipeStoreInitializeCiphertext, check)
			_, err = tx.Exec(ctx, "INSERT INTO node_secret_key_state(singleton,state,active_version,active_check_nonce,active_check_ciphertext) VALUES(true,'stable',$1,$2,$3)", uint64(s.keys.CurrentVersion), nonce, check)
			return unavailable(err)
		})
	}); err != nil {
		return publicOperationError(err)
	}
	st, err := s.state(ctx)
	if err != nil {
		return err
	}
	if st.state == "rewrapping" {
		releaseKey, err := s.beginKeyLease(ctx)
		if err != nil {
			return err
		}
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(releaseKey) }
		if err := s.rotateToStable(ctx, st.target, release); err != nil {
			release()
			return err
		}
		release()
	}
	if err := s.Ready(ctx); err != nil {
		return err
	}
	// An old key mounted after a completed rotation is never needed in memory.
	st, _ = s.state(ctx)
	if st.state == "stable" && st.active == s.keys.CurrentVersion {
		if err := s.retirePrevious(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (s *PostgresSecretStore) Ready(ctx context.Context) error {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	return s.ready(ctx)
}

// admissionReadyReuse is how long AdmissionReady reuses a passed Ready
// while the process does not follow the secret-state notices. What Ready
// checks changes only with the key state: a rotation or retirement in this
// store clears the reuse at once, and one run by another process (an
// operator's rotate) is seen within it. Every secret read and write still
// validates the key state and its envelope's key version on its own, so the
// reuse only delays when request admission reports such a change, never
// what a request may read.
const admissionReadyReuse = time.Minute

// AdmissionReady is Ready for request admission, reusing a passed check. A
// closed store and a failure are never reused. While the process follows
// the secret-state notices, a pass is reused until a notice for the tenant
// arrives (any process's key-state change sends one) or keyStateFollowTTL()
// passes (8-12 min, drawn per pass); otherwise for admissionReadyReuse.
func (s *PostgresSecretStore) AdmissionReady(ctx context.Context) error {
	if err := s.available(ctx); err != nil {
		return err
	}
	now := time.Now()
	if until := s.admissionReadyUntil.Load(); until != 0 && now.UnixNano() < until {
		token := s.admissionToken.Load()
		if token == nil {
			return nil
		}
		if current, ok := s.currentToken(ctx); ok && current == *token {
			return nil
		}
	}
	token, following := s.currentToken(ctx)
	if err := s.Ready(ctx); err != nil {
		s.admissionReadyUntil.Store(0)
		return err
	}
	if following {
		if s.localChanges.Load() != token.local {
			return nil
		}
		s.admissionToken.Store(&token)
		s.admissionReadyUntil.Store(now.Add(keyStateFollowTTL()).UnixNano())
		return nil
	}
	s.admissionToken.Store(nil)
	s.admissionReadyUntil.Store(now.Add(admissionReadyReuse).UnixNano())
	return nil
}

// forgetAdmissionReady drops AdmissionReady's reused check; the key state is
// about to change or just did.
func (s *PostgresSecretStore) forgetAdmissionReady() { s.admissionReadyUntil.Store(0) }

// ready assumes the caller already holds an operation lease when one is
// required. Rotate uses it after the final promotion so Close cannot queue a
// writer between an outer operation lease and a recursive public Ready call.
func (s *PostgresSecretStore) ready(ctx context.Context) error {
	release, err := s.beginKeyLease(ctx)
	if err != nil {
		return err
	}
	defer release()
	token, keep := s.currentToken(ctx)
	readAt := time.Now()
	var validated keyState
	err = retryRotationBatch(ctx, func() error {
		return s.withTx(ctx, func(tx pgx.Tx) error {
			st, found, err := loadState(ctx, tx, false)
			if err := normalizeStateLoad(err, found); err != nil {
				return err
			}
			if err := s.validateStateLocked(st); err != nil {
				return err
			}
			validated = st
			if s.opts.afterReadState != nil {
				s.opts.afterReadState()
			}
			var bad int
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM node_secrets WHERE key_version <> $1 AND ($2::bigint IS NULL OR key_version <> $2)", uint64(st.active), nullableVersion(st)).Scan(&bad); err != nil {
				return unavailable(err)
			}
			if bad != 0 {
				return ErrCorrupt
			}
			// The installation envelope is account-free, but it shares the same
			// master-key state. Stable readiness must therefore reject an
			// envelope stranded at a retired generation.
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM node_installation_state WHERE key_version <> $1 AND ($2::bigint IS NULL OR key_version <> $2)", uint64(st.active), nullableVersion(st)).Scan(&bad); err != nil {
				return unavailable(err)
			}
			if bad != 0 {
				return ErrCorrupt
			}
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM node_trust_head WHERE key_version <> $1 AND ($2::bigint IS NULL OR key_version <> $2)", uint64(st.active), nullableVersion(st)).Scan(&bad); err != nil {
				return unavailable(err)
			}
			if bad != 0 {
				return ErrCorrupt
			}
			if err := tx.QueryRow(ctx, "SELECT count(*) FROM node_central_link WHERE key_version <> $1 AND ($2::bigint IS NULL OR key_version <> $2)", uint64(st.active), nullableVersion(st)).Scan(&bad); err != nil {
				return unavailable(err)
			}
			if bad != 0 {
				return ErrCorrupt
			}
			return nil
		})
	})
	if err == nil && keep {
		s.keepKeyState(token, validated, readAt)
	}
	return publicOperationError(err)
}

func (s *PostgresSecretStore) Put(ctx context.Context, r SecretRef, value []byte) error {
	return s.put(ctx, r, value, nil)
}

// PutIfRevision: see RevisionedSecretStore. The row lock orders it with a Put from
// any process.
func (s *PostgresSecretStore) PutIfRevision(ctx context.Context, r SecretRef, value []byte, expected uint64) error {
	return s.put(ctx, r, value, &expected)
}

func (s *PostgresSecretStore) put(ctx context.Context, r SecretRef, value []byte, expected *uint64) error {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	if err := validateSecretValue(r, value); err != nil {
		return ErrInvalid
	}
	copyValue := append([]byte(nil), value...)
	defer wipe(wipeStorePutPlaintext, copyValue)
	// After the write ended, committed or not: nothing read before it is kept.
	defer s.changed()
	// Hold the generation that validation chooses through encryption and commit.
	// A successful rotation may retire Previous immediately after promotion.
	releaseKey, err := s.beginKeyLease(ctx)
	if err != nil {
		return err
	}
	defer releaseKey()
	for attempt := 0; attempt < 8; attempt++ {
		err := s.withTx(ctx, func(tx pgx.Tx) error {
			st, found, err := loadState(ctx, tx, false)
			if err := normalizeStateLoad(err, found); err != nil {
				return err
			}
			if err := s.validateStateLocked(st); err != nil {
				return err
			}
			version := st.active
			if st.state == "rewrapping" {
				version = st.target
			}
			key, ok := s.key(version)
			if !ok {
				return ErrKeyUnavailable
			}
			if r.scope == "calendar" {
				var enabled bool
				var generation uint64
				err := tx.QueryRow(ctx, "SELECT enabled,generation FROM node_calendar_connections WHERE account_id=$1 AND id=$2 FOR UPDATE", r.account.String(), r.connection.String()).Scan(&enabled, &generation)
				if errors.Is(err, pgx.ErrNoRows) || err == nil && (!enabled || r.expectedCalendarGeneration != 0 && generation != r.expectedCalendarGeneration) {
					return ErrConflict
				}
				if err != nil {
					return unavailable(err)
				}
			}
			var rev uint64
			var oldPayload, oldWrap []byte
			err = tx.QueryRow(ctx, "SELECT secret_revision,payload_nonce,wrap_nonce FROM node_secrets WHERE account_id=$1 AND scope=$2 AND logical_mailbox IS NOT DISTINCT FROM $3 AND secret_kind=$4 AND calendar_connection IS NOT DISTINCT FROM $5 FOR UPDATE", r.account.String(), r.scope, mailboxValue(r), string(r.kind), calendarConnectionValue(r)).Scan(&rev, &oldPayload, &oldWrap)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return unavailable(err)
			}
			if expected != nil && (errors.Is(err, pgx.ErrNoRows) || rev != *expected) {
				return ErrConflict
			}
			e, err := sealEnvelope(r, rev+1, copyValue, version, key, s.opts.entropy)
			if err != nil {
				return err
			}
			defer wipe(wipeStorePutPayloadNonce, e.payloadNonce)
			defer wipe(wipeStorePutPayloadCiphertext, e.payloadCiphertext)
			defer wipe(wipeStorePutWrapNonce, e.wrapNonce)
			defer wipe(wipeStorePutWrappedKey, e.wrappedDataKey)
			if bytesEqual(e.payloadNonce, oldPayload) || bytesEqual(e.wrapNonce, oldWrap) {
				return errNonceRetry
			}
			conflict := "(tenant_id,account_id,logical_mailbox,secret_kind) WHERE scope <> 'calendar'"
			if r.scope == "calendar" {
				conflict = "(tenant_id,account_id,calendar_connection,secret_kind) WHERE scope='calendar'"
			}
			_, err = tx.Exec(ctx, "INSERT INTO node_secrets(account_id,scope,logical_mailbox,secret_kind,secret_revision,algorithm,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key,calendar_connection) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) ON CONFLICT "+conflict+" DO UPDATE SET secret_revision=excluded.secret_revision,algorithm=excluded.algorithm,payload_nonce=excluded.payload_nonce,payload_ciphertext=excluded.payload_ciphertext,key_version=excluded.key_version,wrap_nonce=excluded.wrap_nonce,wrapped_data_key=excluded.wrapped_data_key,updated_at=clock_timestamp()", r.account.String(), r.scope, mailboxValue(r), string(r.kind), rev+1, e.algorithm, e.payloadNonce, e.payloadCiphertext, uint64(e.keyVersion), e.wrapNonce, e.wrappedDataKey, calendarConnectionValue(r))
			if isNonceConflict(err) {
				return errNonceRetry
			}
			return unavailable(err)
		})
		if errors.Is(err, errNonceRetry) || errors.Is(err, errTransactionRetry) {
			continue
		}
		return publicOperationError(err)
	}
	return ErrUnavailable
}

func (s *PostgresSecretStore) Get(ctx context.Context, r SecretRef) ([]byte, error) {
	value, _, err := s.GetRevision(ctx, r)
	return value, err
}

// GetRevision is Get with the secret's revision.
func (s *PostgresSecretStore) GetRevision(ctx context.Context, r SecretRef) ([]byte, uint64, error) {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer release()
	if r.validate() != nil {
		return nil, 0, ErrInvalid
	}
	releaseKey, err := s.beginKeyLease(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer releaseKey()
	selected, err := s.readEnvelope(ctx, r)
	if err != nil {
		return nil, 0, publicOperationError(err)
	}
	value, err := s.openSelected(r, selected)
	if err != nil {
		return nil, 0, err
	}
	return value, selected.revision, nil
}

// writeOnceKinds are the kinds GetWriteOnce serves: secrets written once
// for the account (when missing) and never replaced.
var writeOnceKinds = map[SecretKind]bool{SecretKindSearchCursorAuthenticationKey: true}

// GetWriteOnce is Get for a secret written once and never replaced (the
// search cursor key). While the process follows the secret-state notices it
// keeps the secret's sealed envelope, never its plaintext, and opens it on
// each call: the value is decrypted into a fresh buffer the caller wipes,
// as Get's is. The envelope is dropped on any notice for the tenant (every
// key-state change and every update or delete of a secret, by any process),
// on any write by this store, and after keyStateFollowTTL(). Not following, it
// is Get.
func (s *PostgresSecretStore) GetWriteOnce(ctx context.Context, r SecretRef) ([]byte, error) {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if r.validate() != nil || !writeOnceKinds[r.kind] {
		return nil, ErrInvalid
	}
	releaseKey, err := s.beginKeyLease(ctx)
	if err != nil {
		return nil, err
	}
	defer releaseKey()
	selected, kept := s.keptWriteOnce(ctx, r)
	if !kept {
		token, keep := s.currentToken(ctx)
		readAt := time.Now()
		selected, err = s.readEnvelope(ctx, r)
		if err != nil {
			return nil, publicOperationError(err)
		}
		if keep {
			s.keepWriteOnce(r, token, selected, readAt)
		}
	}
	return s.openSelected(r, selected)
}

func (s *PostgresSecretStore) keptWriteOnce(ctx context.Context, r SecretRef) (envelope, bool) {
	s.keptMu.Lock()
	kept, ok := s.keptEnvelopes[r]
	s.keptMu.Unlock()
	if !ok || !s.validToken(ctx, kept.token, kept.until) {
		return envelope{}, false
	}
	return kept.envelope, true
}

func (s *PostgresSecretStore) keepWriteOnce(r SecretRef, token stateToken, e envelope, readAt time.Time) {
	s.keptMu.Lock()
	defer s.keptMu.Unlock()
	if s.localChanges.Load() != token.local {
		return
	}
	if s.keptEnvelopes == nil {
		s.keptEnvelopes = make(map[SecretRef]keptEnvelope)
	}
	s.keptEnvelopes[r] = keptEnvelope{token: token, envelope: e, until: readAt.Add(keyStateFollowTTL())}
}

// readEnvelope reads r's envelope at a version the key state accepts. With
// a kept key state it is one statement; an envelope the kept state does not
// accept (a key-state change whose notice has not arrived yet) drops it and
// reads both again in one transaction, as without a kept state.
func (s *PostgresSecretStore) readEnvelope(ctx context.Context, r SecretRef) (envelope, error) {
	if st, ok := s.keptKeyState(ctx); ok {
		e, err := selectEnvelope(ctx, s.pool, r)
		if err != nil {
			return envelope{}, err
		}
		if acceptsVersion(st, e.keyVersion) {
			if _, ok := s.key(e.keyVersion); ok {
				return e, nil
			}
		}
		s.forgetKeyState()
	}
	token, keep := s.currentToken(ctx)
	readAt := time.Now()
	var selected envelope
	var validated *keyState
	err := retryRotationBatch(ctx, func() error {
		validated = nil
		return s.withTx(ctx, func(tx pgx.Tx) error {
			st, found, err := loadState(ctx, tx, false)
			if err := normalizeStateLoad(err, found); err != nil {
				return err
			}
			if err := s.validateStateLocked(st); err != nil {
				return err
			}
			validated = &st
			if s.opts.afterReadState != nil {
				s.opts.afterReadState()
			}
			e, err := selectEnvelope(ctx, tx, r)
			if err != nil {
				return err
			}
			if !acceptsVersion(st, e.keyVersion) {
				return ErrCorrupt
			}
			if _, ok := s.key(e.keyVersion); !ok {
				return ErrKeyUnavailable
			}
			selected = e
			return nil
		})
	})
	if keep && validated != nil && (err == nil || errors.Is(err, ErrNotFound)) {
		s.keepKeyState(token, *validated, readAt)
	}
	if err != nil {
		return envelope{}, err
	}
	return selected, nil
}

// selectEnvelope reads r's stored envelope; ErrNotFound when there is none.
func selectEnvelope(ctx context.Context, q queryer, r SecretRef) (envelope, error) {
	var version uint64
	var e envelope
	err := q.QueryRow(ctx, "SELECT algorithm,secret_revision,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key FROM node_secrets WHERE account_id=$1 AND scope=$2 AND logical_mailbox IS NOT DISTINCT FROM $3 AND secret_kind=$4 AND calendar_connection IS NOT DISTINCT FROM $5", r.account.String(), r.scope, mailboxValue(r), string(r.kind), calendarConnectionValue(r)).Scan(&e.algorithm, &e.revision, &e.payloadNonce, &e.payloadCiphertext, &version, &e.wrapNonce, &e.wrappedDataKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return envelope{}, ErrNotFound
	}
	if err != nil {
		return envelope{}, unavailable(err)
	}
	e.keyVersion = KeyVersion(version)
	return e, nil
}

// openSelected opens an envelope readEnvelope accepted. The caller holds a
// key lease.
func (s *PostgresSecretStore) openSelected(r SecretRef, selected envelope) ([]byte, error) {
	key, ok := s.key(selected.keyVersion)
	if !ok {
		return nil, ErrKeyUnavailable
	}
	value, err := openEnvelope(r, selected, key)
	if err != nil {
		return nil, err
	}
	if err := validateSecretValue(r, value); err != nil {
		wipe(wipeStoreGetPlaintext, value)
		// A successful envelope open proves this came from persisted state, not
		// the current caller. Its semantic contract is therefore corruption;
		// Put remains responsible for reporting caller input as ErrInvalid.
		return nil, ErrCorrupt
	}
	return value, nil
}

// validateSecretValue centralizes the closed per-kind length contract so a
// malformed database envelope cannot return a cryptographically fixed key or
// bounded Central credential document that Put would have rejected.
// MaxSecretValueBytes is the plaintext ceiling for every envelope.
const MaxSecretValueBytes = 65536

// validAttachmentWrapRoot accepts u64be(generation) ‖ key[32], optionally
// followed by an older generation's u64be(generation) ‖ key[32]. Generations
// are at least 1, and the previous one is below the current one.
func validAttachmentWrapRoot(value []byte) bool {
	if len(value) != 40 && len(value) != 80 {
		return false
	}
	current := binary.BigEndian.Uint64(value[:8])
	if current == 0 {
		return false
	}
	if len(value) == 80 {
		previous := binary.BigEndian.Uint64(value[40:48])
		return previous != 0 && previous < current
	}
	return true
}

func validateSecretValue(r SecretRef, value []byte) error {
	if err := r.validate(); err != nil || len(value) < 1 || len(value) > MaxSecretValueBytes {
		return ErrInvalid
	}
	switch r.kind {
	case SecretKindNodeSigningPrivateKey, SecretKindNodeAgreementPrivateKey:
		if len(value) != 32 || !canonicalP256Scalar(value) {
			return ErrInvalid
		}
	case SecretKindAttachmentBlobWrapRoot:
		if !validAttachmentWrapRoot(value) {
			return ErrInvalid
		}
	case SecretKindAttachmentBlobLocatorKey, SecretKindCalendarSetupDigestKey, SecretKindProviderImportDigestKey,
		SecretKindNodeNoiseStaticPrivateKey:
		if len(value) != 32 {
			return ErrInvalid
		}
	case SecretKindNodeCentralSessionCredentials:
		if len(value) > 40960 {
			return ErrInvalid
		}
	}
	return nil
}

func canonicalP256Scalar(value []byte) bool {
	if len(value) != 32 {
		return false
	}
	return new(big.Int).SetBytes(value).Sign() > 0 && new(big.Int).SetBytes(value).Cmp(elliptic.P256().Params().N) < 0
}

func (s *PostgresSecretStore) Delete(ctx context.Context, r SecretRef) error {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	if r.validate() != nil {
		return ErrInvalid
	}
	defer s.changed()
	if r.expectedCalendarGeneration != 0 {
		err = s.withTx(ctx, func(tx pgx.Tx) error {
			var generation uint64
			err := tx.QueryRow(ctx, "SELECT generation FROM node_calendar_connections WHERE account_id=$1 AND id=$2 FOR UPDATE", r.account.String(), r.connection.String()).Scan(&generation)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			if generation != r.expectedCalendarGeneration {
				return nil
			}
			_, err = tx.Exec(ctx, "DELETE FROM node_secrets WHERE account_id=$1 AND scope=$2 AND logical_mailbox IS NOT DISTINCT FROM $3 AND secret_kind=$4 AND calendar_connection IS NOT DISTINCT FROM $5", r.account.String(), r.scope, mailboxValue(r), string(r.kind), calendarConnectionValue(r))
			return err
		})
		return publicOperationError(unavailable(err))
	}
	_, err = s.pool.Exec(ctx, "DELETE FROM node_secrets WHERE account_id=$1 AND scope=$2 AND logical_mailbox IS NOT DISTINCT FROM $3 AND secret_kind=$4 AND calendar_connection IS NOT DISTINCT FROM $5", r.account.String(), r.scope, mailboxValue(r), string(r.kind), calendarConnectionValue(r))
	return publicOperationError(unavailable(err))
}

func (s *PostgresSecretStore) Rotate(ctx context.Context, target KeyVersion) error {
	release, err := s.beginOperation(ctx)
	if err != nil {
		return err
	}
	defer release()
	select {
	case s.rotationMu <- struct{}{}:
		defer func() { <-s.rotationMu }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if !target.valid() {
		return ErrInvalid
	}
	if target != s.keys.CurrentVersion {
		return ErrConflict
	}
	releaseKey, err := s.beginKeyLease(ctx)
	if err != nil {
		return err
	}
	var releaseOnce sync.Once
	releaseKeys := func() { releaseOnce.Do(releaseKey) }
	defer releaseKeys()
	return publicOperationError(s.rotateToStable(ctx, target, releaseKeys))
}

func (s *PostgresSecretStore) rotateToStable(ctx context.Context, target KeyVersion, releaseKeys func()) error {
	s.changed()
	defer s.changed()
	started := false
	err := retryRotationBatch(ctx, func() error {
		started = false
		return s.withTx(ctx, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(coalesce(current_setting('plainpost.tenant_id', true), ''), $1))", nodeSecretLockID); err != nil {
				return unavailable(err)
			}
			st, found, err := loadState(ctx, tx, true)
			if err := normalizeStateLoad(err, found); err != nil {
				return err
			}
			if st.state == "rewrapping" && st.target != target {
				return ErrConflict
			}
			if err := s.validateState(st); err != nil {
				return err
			}
			if st.state == "stable" {
				if st.active == target {
					return nil
				}
				if st.active == ^KeyVersion(0) || st.active+1 != target {
					return ErrConflict
				}
				key, ok := s.key(target)
				if !ok {
					return ErrKeyUnavailable
				}
				nonce, check, err := sealKeyCheck(key, target)
				if err != nil {
					return err
				}
				defer wipe(wipeStoreRotationNonce, nonce)
				defer wipe(wipeStoreRotationCiphertext, check)
				_, err = tx.Exec(ctx, "UPDATE node_secret_key_state SET state='rewrapping',target_version=$1,target_check_nonce=$2,target_check_ciphertext=$3,updated_at=clock_timestamp() WHERE singleton", uint64(target), nonce, check)
				if err != nil {
					return unavailable(err)
				}
				started = true
				return nil
			}
			return nil
		})
	})
	if err != nil {
		return err
	}
	if started && s.opts.failpoint != nil {
		if err := s.opts.failpoint(afterStateBegin); err != nil {
			return err
		}
	}
	batch := 0
	for {
		var changed, finalBatch, finished bool
		err = retryRotationBatch(ctx, func() error {
			changed, finalBatch, finished = false, false, false
			return s.withTx(ctx, func(tx pgx.Tx) error {
				if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(coalesce(current_setting('plainpost.tenant_id', true), ''), $1))", nodeSecretLockID); err != nil {
					return unavailable(err)
				}
				st, found, err := loadState(ctx, tx, true)
				if err := normalizeStateLoad(err, found); err != nil {
					return err
				}
				if st.state == "rewrapping" && st.target != target {
					return ErrConflict
				}
				if err := s.validateState(st); err != nil {
					return err
				}
				if st.state == "stable" {
					if st.active == target {
						finished = true
						return nil
					}
					return ErrConflict
				}
				oldKey, oldOK := s.key(st.active)
				newKey, newOK := s.key(target)
				if !oldOK || !newOK {
					return ErrKeyUnavailable
				}
				rows, err := tx.Query(ctx, "SELECT id,account_id,scope,logical_mailbox,calendar_connection::text,secret_kind,algorithm,secret_revision,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key FROM node_secrets WHERE key_version=$1 ORDER BY id LIMIT $2 FOR UPDATE", uint64(st.active), s.opts.batchSize)
				if err != nil {
					return unavailable(err)
				}
				type rotationRow struct {
					id                   int64
					account, scope, kind string
					mailbox              []byte
					connection           *string
					envelope             envelope
				}
				var pending []rotationRow
				for rows.Next() {
					var id int64
					var accountText, scope, kind string
					var mailbox []byte
					var connection *string
					var version uint64
					var e envelope
					if err := rows.Scan(&id, &accountText, &scope, &mailbox, &connection, &kind, &e.algorithm, &e.revision, &e.payloadNonce, &e.payloadCiphertext, &version, &e.wrapNonce, &e.wrappedDataKey); err != nil {
						return unavailable(err)
					}
					e.keyVersion = KeyVersion(version)
					pending = append(pending, rotationRow{id: id, account: accountText, scope: scope, kind: kind, mailbox: mailbox, connection: connection, envelope: e})
				}
				if err := rows.Err(); err != nil {
					return unavailable(err)
				}
				rows.Close()
				for _, row := range pending {
					account, err := identity.ParseAccountID(row.account)
					if err != nil {
						return ErrCorrupt
					}
					ref, err := refFromRow(account, row.scope, row.mailbox, SecretKind(row.kind), row.connection)
					if err != nil {
						return ErrCorrupt
					}
					var next envelope
					for tries := 0; tries < 8; tries++ {
						next, err = rewrapEnvelope(ref, row.envelope, oldKey, target, newKey, s.opts.entropy)
						if err == nil {
							break
						}
					}
					if err != nil {
						return err
					}
					defer wipe(wipeStoreRotationWrapNonce, next.wrapNonce)
					defer wipe(wipeStoreRotationWrappedKey, next.wrappedDataKey)
					_, err = tx.Exec(ctx, "UPDATE node_secrets SET key_version=$1,wrap_nonce=$2,wrapped_data_key=$3,updated_at=clock_timestamp() WHERE id=$4", uint64(target), next.wrapNonce, next.wrappedDataKey, row.id)
					if isNonceConflict(err) {
						return errNonceRetry
					}
					if err != nil {
						return unavailable(err)
					}
					changed = true
				}
				var installation installationEnvelope
				installErr := tx.QueryRow(ctx, `SELECT algorithm,state_revision,payload_nonce,payload_ciphertext,key_version,wrap_nonce,wrapped_data_key
					FROM node_installation_state WHERE singleton=true AND key_version=$1 FOR UPDATE`, uint64(st.active)).Scan(&installation.algorithm, &installation.revision, &installation.payloadNonce, &installation.payloadCiphertext, &installation.keyVersion, &installation.wrapNonce, &installation.wrappedDataKey)
				if installErr != nil && !errors.Is(installErr, pgx.ErrNoRows) {
					return unavailable(installErr)
				}
				if installErr == nil {
					installation.keyVersion = KeyVersion(installation.keyVersion)
					next, rewrapErr := rewrapInstallationEnvelope(installation, oldKey, target, newKey, s.opts.entropy)
					if rewrapErr != nil {
						return rewrapErr
					}
					defer wipe(wipeStoreRotationWrapNonce, next.wrapNonce)
					defer wipe(wipeStoreRotationWrappedKey, next.wrappedDataKey)
					_, installErr = tx.Exec(ctx, "UPDATE node_installation_state SET key_version=$1,wrap_nonce=$2,wrapped_data_key=$3,updated_at=clock_timestamp() WHERE singleton=true AND state_revision=$4", uint64(target), next.wrapNonce, next.wrappedDataKey, installation.revision)
					if isNonceConflict(installErr) {
						return errNonceRetry
					}
					if installErr != nil {
						return unavailable(installErr)
					}
					changed = true
				}
				headChanged, headErr := s.rewrapBoundSingletonLocked(ctx, tx, "node_trust_head", trustHeadSpec, st.active, target, oldKey, newKey)
				if headErr != nil {
					return headErr
				}
				changed = changed || headChanged
				linkChanged, linkErr := s.rewrapBoundSingletonLocked(ctx, tx, "node_central_link", centralLinkSpec, st.active, target, oldKey, newKey)
				if linkErr != nil {
					return linkErr
				}
				changed = changed || linkChanged
				if changed {
					var oldRows int
					if err := tx.QueryRow(ctx, "SELECT count(*) FROM node_secrets WHERE key_version=$1", uint64(st.active)).Scan(&oldRows); err != nil {
						return unavailable(err)
					}
					var oldInstallationRows int
					if err := tx.QueryRow(ctx, "SELECT count(*) FROM node_installation_state WHERE key_version=$1", uint64(st.active)).Scan(&oldInstallationRows); err != nil {
						return unavailable(err)
					}
					var oldHeadRows int
					if err := tx.QueryRow(ctx, "SELECT count(*) FROM node_trust_head WHERE key_version=$1", uint64(st.active)).Scan(&oldHeadRows); err != nil {
						return unavailable(err)
					}
					var oldLinkRows int
					if err := tx.QueryRow(ctx, "SELECT count(*) FROM node_central_link WHERE key_version=$1", uint64(st.active)).Scan(&oldLinkRows); err != nil {
						return unavailable(err)
					}
					finalBatch = oldRows == 0 && oldInstallationRows == 0 && oldHeadRows == 0 && oldLinkRows == 0
				}
				if !changed {
					_, err = tx.Exec(ctx, "UPDATE node_secret_key_state SET state='stable',active_version=target_version,active_check_nonce=target_check_nonce,active_check_ciphertext=target_check_ciphertext,target_version=NULL,target_check_nonce=NULL,target_check_ciphertext=NULL,updated_at=clock_timestamp() WHERE singleton AND state='rewrapping'")
					if err != nil {
						return unavailable(err)
					}
					finished = true
				}
				return nil
			})
		})
		if err != nil {
			return err
		}
		if changed {
			batch++
			if s.opts.failpoint != nil {
				if batch == 1 {
					if err := s.opts.failpoint(afterFirstBatch); err != nil {
						return err
					}
				}
				if finalBatch {
					if err := s.opts.failpoint(afterFinalBatch); err != nil {
						return err
					}
					if err := s.opts.failpoint(beforeStablePromotion); err != nil {
						return err
					}
				}
			}
			continue
		}
		if finished {
			if s.opts.failpoint != nil {
				if err := s.opts.failpoint(beforeStablePromotion); err != nil {
					return err
				}
			}
			break
		}
	}
	// Releasing the rotation's own lease lets retirement wait only for other
	// admitted readers. A subsequent Rotate must acquire a fresh lease and so
	// cannot observe/wrap a key while the retirement wipe is pending.
	releaseKeys()
	if err := s.retirePrevious(ctx); err != nil {
		return err
	}
	return s.ready(ctx)
}

func (s *PostgresSecretStore) Close() {
	s.lifecycleMu.Lock()
	if s.closing {
		done := s.closeDone
		s.lifecycleMu.Unlock()
		<-done
		return
	}
	s.closing = true
	if s.operations == 0 {
		close(s.closeReady)
	}
	ready, done := s.closeReady, s.closeDone
	s.lifecycleMu.Unlock()
	<-ready
	s.keptState.Store(nil)
	s.keptMu.Lock()
	clear(s.keptEnvelopes)
	s.keptMu.Unlock()
	s.keyMu.Lock()
	wipe(wipeStoreCloseCurrent, s.keys.Current[:])
	wipe(wipeStoreClosePrevious, s.keys.Previous[:])
	s.keyMu.Unlock()
	close(done)
}

// key returns store-owned storage. The caller must retain a key-generation
// lease as long as cryptography uses the returned pointer.
func (s *PostgresSecretStore) key(v KeyVersion) (*[32]byte, bool) {
	if v == s.keys.CurrentVersion {
		return &s.keys.Current, true
	}
	if s.keys.HasPrevious && v == s.keys.PreviousVersion {
		return &s.keys.Previous, true
	}
	return nil, false
}

func (s *PostgresSecretStore) state(ctx context.Context) (keyState, error) {
	st, found, err := loadState(ctx, s.pool, false)
	if err := normalizeStateLoad(err, found); err != nil {
		return keyState{}, err
	}
	return st, nil
}
func (s *PostgresSecretStore) validateState(st keyState) error {
	return s.validateStateLocked(st)
}

// validateStateLocked only examines store-owned key arrays. The caller holds
// a key-generation lease through the state snapshot and cryptographic work.
func (s *PostgresSecretStore) validateStateLocked(st keyState) error {
	if (st.state != "stable" && st.state != "rewrapping") || !st.active.valid() {
		return ErrCorrupt
	}
	active, ok := s.key(st.active)
	if !ok || !validKeyCheck(active, st.active, st.activeNonce, st.activeCheck) {
		return ErrKeyUnavailable
	}
	if st.state == "stable" {
		if st.target != 0 || st.targetNonce != nil || st.targetCheck != nil {
			return ErrCorrupt
		}
		return nil
	}
	if st.target != st.active+1 || !st.target.valid() {
		return ErrCorrupt
	}
	target, ok := s.key(st.target)
	if !ok || !validKeyCheck(target, st.target, st.targetNonce, st.targetCheck) {
		return ErrKeyUnavailable
	}
	return nil
}

type queryer interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func loadState(ctx context.Context, q queryer, lock bool) (keyState, bool, error) {
	query := "SELECT state,active_version,active_check_nonce,active_check_ciphertext,target_version,target_check_nonce,target_check_ciphertext FROM node_secret_key_state WHERE singleton"
	if lock {
		query += " FOR UPDATE"
	}
	var st keyState
	var active, target *uint64
	err := q.QueryRow(ctx, query).Scan(&st.state, &active, &st.activeNonce, &st.activeCheck, &target, &st.targetNonce, &st.targetCheck)
	if errors.Is(err, pgx.ErrNoRows) {
		return keyState{}, false, nil
	}
	if err != nil {
		return keyState{}, false, err
	}
	if active == nil {
		return keyState{}, true, errImpossibleState
	}
	st.active = KeyVersion(*active)
	if target != nil {
		st.target = KeyVersion(*target)
	}
	return st, true, nil
}
func normalizeStateLoad(err error, found bool) error {
	if err != nil {
		if errors.Is(err, errImpossibleState) {
			return ErrCorrupt
		}
		return unavailable(err)
	}
	if !found {
		return ErrCorrupt
	}
	return nil
}
func nullableVersion(st keyState) any {
	if st.state != "rewrapping" {
		return nil
	}
	return uint64(st.target)
}
func (s *PostgresSecretStore) withTx(ctx context.Context, fn func(pgx.Tx) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.Serializable})
	if err != nil {
		return unavailable(err)
	}
	defer tx.Rollback(ctx)
	if err = fn(tx); err != nil {
		if isSerializationConflict(err) {
			return errTransactionRetry
		}
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		if isSerializationConflict(err) {
			return errTransactionRetry
		}
		return unavailable(err)
	}
	return nil
}

const maxSecretRetries = 8

func retryRotationBatch(ctx context.Context, attempt func() error) error {
	for tries := 0; tries < maxSecretRetries; tries++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := attempt()
		if !errors.Is(err, errNonceRetry) && !errors.Is(err, errTransactionRetry) {
			return err
		}
	}
	return ErrUnavailable
}

func unavailable(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if isSerializationConflict(err) {
		return errTransactionRetry
	}
	return ErrUnavailable
}

func publicOperationError(err error) error {
	if errors.Is(err, errTransactionRetry) {
		return ErrUnavailable
	}
	return err
}
func isNonceConflict(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505"
}
func isSerializationConflict(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "40001"
}
func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var v byte
	for i := range a {
		v |= a[i] ^ b[i]
	}
	return v == 0
}
func mailboxValue(r SecretRef) any {
	if r.scope != "mailbox" {
		return nil
	}
	return r.mailbox.Bytes()
}
func refFromRow(account identity.AccountID, scope string, mailbox []byte, kind SecretKind, connections ...*string) (SecretRef, error) {
	if scope == "calendar" {
		if len(connections) != 1 || connections[0] == nil || mailbox != nil {
			return SecretRef{}, ErrInvalid
		}
		id, err := uuid.Parse(*connections[0])
		if err != nil {
			return SecretRef{}, ErrInvalid
		}
		return NewCalendarSecretRef(account, id, kind)
	}
	if len(connections) > 0 && connections[0] != nil {
		return SecretRef{}, ErrInvalid
	}
	if scope == "account" {
		return NewAccountSecretRef(account, kind)
	}
	if scope != "mailbox" {
		return SecretRef{}, ErrInvalid
	}
	m, err := identity.NewLogicalMailboxID(mailbox)
	if err != nil {
		return SecretRef{}, ErrInvalid
	}
	return NewMailboxSecretRef(account, m, kind)
}

func calendarConnectionValue(r SecretRef) any {
	if r.scope != "calendar" {
		return nil
	}
	return r.connection.String()
}
