// Package archivefolder gives a mail account without an archive mailbox an
// "Archive" folder the first time Done (the client archive mutation) or a rule's
// Skip Inbox needs one, so archiving always has somewhere to go.
package archivefolder

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/safego"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Name is the folder created, at the top level (or under INBOX on an INBOX-rooted
// server). The Mac and iPhone create the same name for direct accounts.
const Name = "Archive"

var (
	// ErrRefused: this account gets no Archive folder. It is Gmail (which has All Mail),
	// its sync scope takes in no new folders, or the provider refused the CREATE. A
	// refusal is remembered for a while, so the next message doesn't try again.
	ErrRefused = errors.New("archivefolder: this account gets no Archive folder")
	// ErrPending: the folder is being set up (Begin), or was just set up and hasn't
	// synced yet. Try again shortly.
	ErrPending = errors.New("archivefolder: the Archive folder is being set up")

	// ErrUnconfigured: the ensurer lacks its store, lane or runtime; nothing was tried.
	ErrUnconfigured = errors.New("archivefolder: ensurer is unconfigured")
)

const (
	// refusalMemory is how long a refusal stands before another CREATE is tried.
	refusalMemory = 15 * time.Minute
	// maxReconfigures caps the runtime reconfigurations tried for a registered folder
	// that hasn't been reconfigured successfully; after that the account gets none.
	maxReconfigures = 3
	// beginTimeout bounds the background setup Begin starts.
	beginTimeout = 2 * time.Minute
)

// Store is the repository as the ensurer uses it.
type Store interface {
	// ArchiveFolderCreatable reports whether the account may get a created Archive: a
	// generic IMAP account whose sync scope takes in new folders. Never Gmail.
	ArchiveFolderCreatable(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (bool, error)
	// ArchiveMailboxRegistered reports whether an active provider mailbox has the archive
	// role, synced or not.
	ArchiveMailboxRegistered(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (bool, error)
	// RegisterArchiveMailbox makes path an active provider mailbox with the archive role.
	// mail.ErrConflict when another mailbox already holds the role or path has another.
	RegisterArchiveMailbox(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, path string) error
}

// Ensurer finds or creates the folder on the provider (on the mailbox's mutation lane),
// gives it the archive role, and reconfigures the sync runtime so the Node syncs it.
// Once the folder is registered it never creates again, and once a reconfiguration
// succeeded it never reconfigures again: a registered folder only waits for its sync.
// It never renames or deletes a mailbox, and never touches Gmail.
type Ensurer struct {
	Store   Store
	Lane    ingest.MailboxLane
	Runtime interface {
		Reconfigure(context.Context, identity.AccountID) error
	}
	Now func() time.Time

	mu           sync.Mutex
	refused      map[key]time.Time
	running      map[key]bool
	reconfigured map[key]bool
	reconfigures map[key]int
	// panics counts each account's setups that panicked in a row (OPS-2).
	panics safego.Strikes[key]
}

type key struct {
	account identity.AccountID
	logical identity.LogicalMailboxID
}

func (e *Ensurer) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Ensurer) configured() bool {
	return e != nil && e.Store != nil && e.Lane != nil && e.Runtime != nil
}

// Ensure sets up the account's Archive folder now. nil means the archive mailbox is
// registered (it may still be syncing); ErrRefused means the account gets none; any
// other error is trouble worth trying again (ingest.ErrMailboxUnavailable when the
// lane never ran). Callers hold no mailbox lane and no mutation.
func (e *Ensurer) Ensure(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) error {
	if !e.configured() {
		return ErrUnconfigured
	}
	k := key{account, logical}
	if e.refusedRecently(k) {
		return ErrRefused
	}
	// A panic (the provider's reply to the CREATE) is trouble worth trying again, until
	// the account's setups panicked safego.DefaultStrikes times in a row: then a refusal,
	// remembered like any other, so a poison account is tried every refusalMemory at most.
	err := safego.Call(safego.ArchiveFolder, func() error { return e.ensure(ctx, k) })
	if e.panics.Record(k, err) {
		err = ErrRefused
	}
	if errors.Is(err, ErrRefused) {
		e.refuse(k)
	}
	return err
}

func (e *Ensurer) ensure(ctx context.Context, k key) error {
	creatable, err := e.Store.ArchiveFolderCreatable(ctx, k.account, k.logical)
	if err != nil {
		return err
	}
	if !creatable {
		return ErrRefused
	}
	registered, err := e.Store.ArchiveMailboxRegistered(ctx, k.account, k.logical)
	if err != nil {
		return err
	}
	if !registered {
		if err := e.create(ctx, k); err != nil {
			return err
		}
	}
	return e.reconfigure(ctx, k)
}

// create finds or creates the folder on the provider and registers it.
func (e *Ensurer) create(ctx context.Context, k key) error {
	var path string
	err := e.Lane(ctx, k.account, k.logical, func(session provider.ProviderSession) error {
		creator, ok := session.(provider.MailboxCreator)
		if !ok {
			return ErrRefused
		}
		var err error
		path, err = creator.CreateMailbox(ctx, []string{Name})
		return err
	})
	if err != nil {
		if errors.Is(err, ErrRefused) || providerRefused(err) {
			return ErrRefused
		}
		return err
	}
	if path == "" {
		return ErrRefused
	}
	if err := e.Store.RegisterArchiveMailbox(ctx, k.account, k.logical, path); err != nil {
		if errors.Is(err, mail.ErrConflict) {
			return ErrRefused
		}
		return err
	}
	return nil
}

// reconfigure has the runtime sync the registered folder: once, after up to
// maxReconfigures failed tries the account gets no folder.
func (e *Ensurer) reconfigure(ctx context.Context, k key) error {
	e.mu.Lock()
	done, tries := e.reconfigured[k], e.reconfigures[k]
	e.mu.Unlock()
	if done {
		return nil
	}
	if tries >= maxReconfigures {
		return ErrRefused
	}
	err := e.Runtime.Reconfigure(ctx, k.account)
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		if e.reconfigures == nil {
			e.reconfigures = map[key]int{}
		}
		e.reconfigures[k]++
		return err
	}
	if e.reconfigured == nil {
		e.reconfigured = map[key]bool{}
	}
	e.reconfigured[k] = true
	return nil
}

// Begin starts setting up the folder in the background and answers at once: the client
// archive mutation can't wait for it, since the runtime reconfiguration drains running
// mutations. It checks first, synchronously, that the account may get a folder at all,
// and answers ErrRefused when it may not or a recent attempt was refused, else ErrPending
// (also while a registered folder is still syncing). The setup keeps ctx's values (the
// tenant) but not its cancellation.
func (e *Ensurer) Begin(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) error {
	if !e.configured() || ctx == nil {
		return ErrUnconfigured
	}
	k := key{account, logical}
	if e.refusedRecently(k) {
		return ErrRefused
	}
	creatable, err := e.Store.ArchiveFolderCreatable(ctx, account, logical)
	if err != nil {
		return err
	}
	if !creatable {
		e.refuse(k)
		return ErrRefused
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.running[k] {
		return ErrPending
	}
	if e.running == nil {
		e.running = map[key]bool{}
	}
	e.running[k] = true
	detached := context.WithoutCancel(ctx)
	go func() {
		ctx, cancel := context.WithTimeout(detached, beginTimeout)
		defer cancel()
		_ = e.Ensure(ctx, account, logical)
		e.mu.Lock()
		delete(e.running, k)
		e.mu.Unlock()
	}()
	return ErrPending
}

func (e *Ensurer) refuse(k key) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.refused == nil {
		e.refused = map[key]time.Time{}
	}
	e.refused[k] = e.now()
}

func (e *Ensurer) refusedRecently(k key) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	at, ok := e.refused[k]
	return ok && e.now().Sub(at) < refusalMemory
}

// providerRefused is the provider's final answer: no CREATE was accepted (TagPermission)
// or the session can't create folders (TagUnsupported).
func providerRefused(err error) bool {
	var providerError *provider.ProviderError
	if !errors.As(err, &providerError) {
		return false
	}
	return providerError.Tag == provider.TagPermission || providerError.Tag == provider.TagUnsupported || providerError.Tag == provider.TagInvalid
}
