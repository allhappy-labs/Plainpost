package accounttrust

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// Store keeps the trusted head and the chain behind it. Write is a CAS on the
// head's revision: expected 0 seeds an empty store. The commits are written
// in the same transaction as the head, so the stored chain never runs ahead
// of it. Every store enforces validSuccessorHead, so no caller can move the
// head back.
type Store interface {
	Load(context.Context) (Head, error)
	Write(ctx context.Context, expected uint64, next Head, commits []Commit) (Head, error)
	Commits(context.Context) ([]Commit, error)
}

// MemoryStore is the in-process Store for tests.
type MemoryStore struct {
	mu      sync.Mutex
	head    *Head
	commits map[[2]uint64]Commit
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{commits: make(map[[2]uint64]Commit)}
}

func (store *MemoryStore) Load(ctx context.Context) (Head, error) {
	if store == nil || ctx == nil || ctx.Err() != nil {
		return Head{}, ErrUnavailable
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.head == nil {
		return Head{}, ErrNotSeeded
	}
	return cloneHead(*store.head), nil
}

func (store *MemoryStore) Write(ctx context.Context, expected uint64, next Head, commits []Commit) (Head, error) {
	if store == nil || ctx == nil || ctx.Err() != nil {
		return Head{}, ErrUnavailable
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	current := uint64(0)
	if store.head != nil {
		current = store.head.Revision
	}
	if current != expected {
		return Head{}, ErrConflict
	}
	if err := checkWrite(store.head, next, commits); err != nil {
		return Head{}, err
	}
	staged := make(map[[2]uint64]Commit, len(store.commits)+len(commits))
	digests := make(map[[32]byte][2]uint64, len(store.commits)+len(commits))
	for key, value := range store.commits {
		staged[key] = value
		digests[value.Checkpoint.CommitDigest] = key
	}
	for _, commit := range commits {
		key := [2]uint64{commit.Checkpoint.Epoch.Uint64(), commit.Checkpoint.Revision}
		if position, exists := digests[commit.Checkpoint.CommitDigest]; exists && position != key {
			return Head{}, secrets.ErrTrustCommitConflict
		}
		if existing, exists := staged[key]; exists {
			if existing.Checkpoint != commit.Checkpoint {
				return Head{}, secrets.ErrTrustCommitConflict
			}
			if existing.EntryWire == nil && commit.EntryWire != nil {
				existing.EntryWire = append([]byte(nil), commit.EntryWire...)
				staged[key] = existing
			}
			continue
		}
		staged[key] = cloneCommit(commit)
		digests[commit.Checkpoint.CommitDigest] = key
	}
	store.commits = staged
	head := cloneHead(next)
	store.head = &head
	return cloneHead(head), nil
}

func (store *MemoryStore) Commits(ctx context.Context) ([]Commit, error) {
	if store == nil || ctx == nil || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	result := make([]Commit, 0, len(store.commits))
	for _, commit := range store.commits {
		result = append(result, cloneCommit(commit))
	}
	sort.Slice(result, func(left, right int) bool {
		return checkpointAtOrBefore(result[left].Checkpoint, result[right].Checkpoint)
	})
	return result, nil
}

func cloneCommit(value Commit) Commit {
	value.CommitWire = append([]byte(nil), value.CommitWire...)
	if value.EntryWire != nil {
		value.EntryWire = append([]byte(nil), value.EntryWire...)
	}
	if value.Previous != nil {
		previous := *value.Previous
		value.Previous = &previous
	}
	return value
}

// checkWrite is the rule every Store applies before writing: a seed is one
// head commit, and a later head is a valid successor of the stored one. Each
// commit must be the canonical wire of the commit at its checkpoint.
func checkWrite(previous *Head, next Head, commits []Commit) error {
	if previous == nil {
		// A seed is one verified commit, or, for a Node-rooted account, the
		// chain from genesis to the head.
		if next.Revision != 1 || !validHeadShape(next) || len(commits) == 0 || commits[0].Checkpoint != next.Base || commits[len(commits)-1].Checkpoint != next.Checkpoint || (len(commits) > 1 && !next.FromGenesis) {
			return ErrRejected
		}
		for index := 1; index < len(commits); index++ {
			if commits[index].Previous == nil || *commits[index].Previous != commits[index-1].Checkpoint.CommitDigest {
				return ErrRejected
			}
		}
	} else if !validSuccessorHead(*previous, next) {
		return ErrRejected
	}
	for _, commit := range commits {
		parsed, err := ParseHeadState(commit.CommitWire)
		if err != nil || trust.CheckpointOfV2(parsed) != commit.Checkpoint || !samePrevious(parsed.PreviousCommitDigest, commit.Previous) {
			return ErrRejected
		}
		if !checkpointAtOrBefore(next.Base, commit.Checkpoint) || !checkpointAtOrBefore(commit.Checkpoint, next.Checkpoint) {
			return ErrRejected
		}
		if commit.EntryWire != nil {
			entry, err := trust.DecodeHistoryEntryV2(commit.EntryWire)
			if err != nil || entry.Checkpoint() != commit.Checkpoint {
				return ErrRejected
			}
		}
	}
	return nil
}

func samePrevious(left, right *[32]byte) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// PostgresStore keeps the head in the encrypted node_trust_head singleton
// and the chain in node_trust_commits.
//
// Load keeps the last head it decoded with the stamp of the envelope it came
// from. A later Load reads only the stored stamp (one statement, no
// transaction, no decryption) and returns the kept head while the stamp is
// unchanged. Every write, by this store, another store or another process,
// changes the stamp, so a Load never returns a head older than the stored
// one: a revoked device is refused on its next request, exactly as without
// the cache.
type PostgresStore struct {
	secrets *secrets.PostgresSecretStore
	account identity.AccountID
	node    identity.DeviceID
	// recoveryNotifier publishes a recovery notice in the head's transaction.
	recoveryNotifier func(ctx context.Context, tx pgx.Tx, notice RecoveryNotice) error
	// written, when set, is told after every head this store wrote (see
	// SetWriteNotifier).
	written func()
	// personEffects, when set, applies each write's PersonChange in its
	// transaction (see SetPersonEffects).
	personEffects func(ctx context.Context, tx pgx.Tx, change PersonChange) error
	// loaded is the last decoded head and its envelope's stamp, or nil.
	loaded atomic.Pointer[loadedHead]
}

type loadedHead struct {
	stamp secrets.TrustHeadStamp
	head  Head
}

func NewPostgresStore(store *secrets.PostgresSecretStore, accountID identity.AccountID, node identity.DeviceID) (*PostgresStore, error) {
	if store == nil || accountID.IsZero() || node.IsZero() {
		return nil, ErrRejected
	}
	return &PostgresStore{secrets: store, account: accountID, node: node}, nil
}

// SetRecoveryNotifier sets what publishes a recovery notice. Call before use.
func (store *PostgresStore) SetRecoveryNotifier(notifier func(ctx context.Context, tx pgx.Tx, notice RecoveryNotice) error) {
	store.recoveryNotifier = notifier
}

// SetWriteNotifier sets written, which the store calls after each head it
// wrote, once the write committed: the process's own trust changes wake what
// follows the head (the trust watch, the Central link's recipient sync) at
// once instead of at their next tick. It must not block. Set it before the
// store is shared.
func (store *PostgresStore) SetWriteNotifier(written func()) {
	store.written = written
}

func (store *PostgresStore) Load(ctx context.Context) (Head, error) {
	if store == nil || ctx == nil {
		return Head{}, ErrUnavailable
	}
	if loaded := store.loaded.Load(); loaded != nil {
		stamp, found, err := store.secrets.LoadTrustHeadStamp(ctx, store.account, store.node)
		if err != nil {
			return Head{}, ErrUnavailable
		}
		if !found {
			store.loaded.CompareAndSwap(loaded, nil)
			return Head{}, ErrNotSeeded
		}
		if stamp == loaded.stamp {
			return cloneHead(loaded.head), nil
		}
	}
	record, found, err := store.secrets.LoadTrustHead(ctx, store.account, store.node)
	if err != nil {
		return Head{}, ErrUnavailable
	}
	if !found {
		store.loaded.Store(nil)
		return Head{}, ErrNotSeeded
	}
	head, err := decodeHead(store.account, store.node, record.Revision, record.Plaintext)
	if err != nil {
		store.loaded.Store(nil)
		return Head{}, err
	}
	store.loaded.Store(&loadedHead{stamp: record.Stamp, head: cloneHead(head)})
	return head, nil
}

// kept returns the head the last Load decoded and its envelope's stamp,
// without reading anything; false when there is none. The head is shared:
// the caller must not change it.
func (store *PostgresStore) kept() (Head, secrets.TrustHeadStamp, bool) {
	if store == nil {
		return Head{}, secrets.TrustHeadStamp{}, false
	}
	loaded := store.loaded.Load()
	if loaded == nil {
		return Head{}, secrets.TrustHeadStamp{}, false
	}
	return loaded.head, loaded.stamp, true
}

func (store *PostgresStore) Write(ctx context.Context, expected uint64, next Head, commits []Commit) (Head, error) {
	if store == nil || ctx == nil {
		return Head{}, ErrUnavailable
	}
	members := headMembers(next)
	return store.write(ctx, expected, next, commits, func(plain []byte, rows []secrets.TrustCommitRow, persons func(context.Context, pgx.Tx) error) (secrets.TrustHeadRecord, error) {
		if members != nil {
			return store.secrets.CompareAndSwapTrustHeadWithMembers(ctx, store.account, store.node, expected, plain, rows, members, persons)
		}
		return store.secrets.CompareAndSwapTrustHead(ctx, store.account, store.node, expected, plain, rows)
	})
}

// headMembers is every device of next's head commit, for the membership
// effects of the write (Batch 7: a removed device's push routes go in the
// same transaction). nil when the commit can't be read, which the head
// checks refuse anyway.
func headMembers(next Head) []identity.DeviceID {
	state, err := ParseHeadState(next.CommitWire)
	if err != nil {
		return nil
	}
	members := make([]identity.DeviceID, 0, len(state.Members))
	for _, member := range state.Members {
		members = append(members, member.DeviceID)
	}
	return members
}

// write checks next against the head at expected and stores it with
// compareAndSwap, which runs persons (the PersonChange's effects, nil when
// there are none) in the head's transaction.
func (store *PostgresStore) write(ctx context.Context, expected uint64, next Head, commits []Commit, compareAndSwap func(plain []byte, rows []secrets.TrustCommitRow, persons func(context.Context, pgx.Tx) error) (secrets.TrustHeadRecord, error)) (Head, error) {
	var previous *Head
	if expected != 0 {
		// Every write bumps the revision, so the head loaded at expected is the
		// head the CAS below replaces.
		current, err := store.Load(ctx)
		if errors.Is(err, ErrNotSeeded) {
			// No head at all is not the head at expected.
			return Head{}, ErrConflict
		}
		if err != nil {
			return Head{}, err
		}
		if current.Revision != expected {
			return Head{}, ErrConflict
		}
		previous = &current
	}
	if err := checkWrite(previous, next, commits); err != nil {
		return Head{}, err
	}
	plain, err := encodeHead(store.account, store.node, next)
	if err != nil {
		return Head{}, err
	}
	rows := make([]secrets.TrustCommitRow, 0, len(commits))
	for _, commit := range commits {
		rows = append(rows, secrets.TrustCommitRow{Epoch: commit.Checkpoint.Epoch.Uint64(), Revision: commit.Checkpoint.Revision, CommitDigest: commit.Checkpoint.CommitDigest, PreviousCommitDigest: commit.Previous, CommitWire: commit.CommitWire, EntryWire: commit.EntryWire})
	}
	record, err := compareAndSwap(plain, rows, store.personEffectsOf(previous, next))
	if err != nil {
		switch {
		case errors.Is(err, secrets.ErrConflict):
			return Head{}, ErrConflict
		case errors.Is(err, secrets.ErrJoinOfferUsed):
			return Head{}, ErrOfferUsed
		case errors.Is(err, secrets.ErrTrustCommitConflict):
			return Head{}, err
		default:
			return Head{}, ErrUnavailable
		}
	}
	if store.written != nil {
		store.written()
	}
	return decodeHead(store.account, store.node, record.Revision, record.Plaintext)
}

func (store *PostgresStore) Commits(ctx context.Context) ([]Commit, error) {
	if store == nil || ctx == nil {
		return nil, ErrUnavailable
	}
	rows, err := store.secrets.TrustCommits(ctx, store.account)
	if err != nil {
		return nil, ErrUnavailable
	}
	result := make([]Commit, 0, len(rows))
	for _, row := range rows {
		epoch, err := identity.NewTrustEpoch(row.Epoch)
		if err != nil {
			return nil, ErrRejected
		}
		result = append(result, Commit{Checkpoint: trust.TrustCheckpoint{Epoch: epoch, Revision: row.Revision, CommitDigest: row.CommitDigest}, Previous: row.PreviousCommitDigest, CommitWire: row.CommitWire, EntryWire: row.EntryWire})
	}
	return result, nil
}
