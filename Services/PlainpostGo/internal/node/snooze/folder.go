package snooze

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	policy "github.com/allhappy-labs/plainpost/services/core/policy/snooze"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Refusals a failed snooze job carries as its reason, shown verbatim on every device. They are
// the core's (core/policy/snooze), whose DecideFirstSnooze tells them apart.
var (
	ErrFolderRefused   = policy.ErrFolderRefused
	ErrFolderNotSynced = policy.ErrFolderNotSynced
	// ErrFolderNotReady is no refusal: the folder exists but hasn't synced yet; try again.
	ErrFolderNotReady = policy.ErrFolderNotReady
)

var folderSegments = []string{"Plainpost", "Snoozed"}

const defaultFolderPoll = 100 * time.Millisecond

// FolderEnsurer makes sure a mail account's Plainpost/Snoozed folder exists on the provider
// and that the Node syncs it. The Node only syncs the mailboxes it registered, so a new
// folder is registered as an active provider mailbox and the sync runtime reconfigured.
// Moves need its UIDVALIDITY, so it then waits for the first synced page.
//
// Side effects are kept to the one folder snooze needs:
//   - an account whose sync scope takes no new folders is refused before anything happens;
//   - the provider side finds an existing folder (also one an interrupted earlier run made)
//     before it creates one, on the mailbox's mutation lane, so concurrent workers take turns;
//   - the first recorded folder wins;
//   - nothing is ever renamed or deleted on the provider.
//
// While the folder isn't synced, every call finds or creates it again, so a folder deleted on
// the server comes back. It registers the folder and reconfigures the runtime once per folder
// per process; later calls only wait for the sync.
type FolderEnsurer struct {
	Folders FolderStore
	Lane    ingest.MailboxLane
	Runtime interface {
		Reconfigure(context.Context, identity.AccountID) error
	}
	// SyncsNewFolders reports whether the account's sync scope takes in a folder the Node adds
	// (Gmail: always; a generic profile: only without an explicit mailbox list).
	SyncsNewFolders func(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (bool, error)
	Poll            time.Duration
	Timeout         time.Duration

	mu           sync.Mutex
	reconfigured map[folderKey]bool
}

type folderKey struct {
	account identity.AccountID
	logical identity.LogicalMailboxID
	path    string
}

var errFolderEnsurerUnconfigured = errors.New("snooze folder ensurer is unconfigured")

// Ensure returns the provider path of the account's synced Snoozed folder. It answers
// ErrFolderRefused or ErrFolderNotSynced when the snooze can't happen, ErrFolderNotReady
// when the folder hasn't synced within Timeout, and any other error for trouble worth
// retrying.
func (e *FolderEnsurer) Ensure(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (string, error) {
	if e == nil || e.Folders == nil || e.Lane == nil || e.Runtime == nil || e.SyncsNewFolders == nil {
		return "", errFolderEnsurerUnconfigured
	}
	stored, found, synced, err := e.Folders.SnoozeFolder(ctx, account, logical)
	if err != nil {
		return "", err
	}
	if found && synced {
		return stored, nil
	}
	if !found {
		// No folder is recorded (a first snooze, or the account was removed and imported
		// again): an earlier registration in this process no longer counts.
		e.forget(account, logical)
	}
	included, err := e.SyncsNewFolders(ctx, account, logical)
	if err != nil {
		return "", err
	}
	if !included {
		return "", ErrFolderNotSynced
	}
	path, err := e.create(ctx, account, logical)
	if err != nil {
		return "", err
	}
	switch {
	case !found:
		path, err = e.Folders.SaveSnoozeFolder(ctx, account, logical, path)
	case path != stored:
		// The recorded folder is gone from the provider, which now has it under another name.
		path, err = e.Folders.ReplaceSnoozeFolder(ctx, account, logical, stored, path)
	}
	if err != nil {
		return "", err
	}
	if err := e.register(ctx, account, logical, path); err != nil {
		return "", err
	}
	return path, e.waitForSync(ctx, account, logical)
}

// register makes the folder an active provider mailbox and reconfigures the sync runtime,
// once per folder per process.
func (e *FolderEnsurer) register(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, path string) error {
	key := folderKey{account: account, logical: logical, path: path}
	e.mu.Lock()
	done := e.reconfigured[key]
	e.mu.Unlock()
	if done {
		return nil
	}
	// Epoch 1 is a new folder's first provider view. A later epoch already active (the
	// folder's UIDVALIDITY rolled over) is just as registered.
	if err := e.Folders.EnsureProviderMailbox(ctx, account, logical, path, 1); err != nil && !errors.Is(err, mail.ErrStaleEpoch) {
		return err
	}
	if err := e.Runtime.Reconfigure(ctx, account); err != nil {
		return err
	}
	e.mu.Lock()
	if e.reconfigured == nil {
		e.reconfigured = map[folderKey]bool{}
	}
	e.reconfigured[key] = true
	e.mu.Unlock()
	return nil
}

// forget drops the account mailbox's registrations of this process.
func (e *FolderEnsurer) forget(account identity.AccountID, logical identity.LogicalMailboxID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for key := range e.reconfigured {
		if key.account == account && key.logical == logical {
			delete(e.reconfigured, key)
		}
	}
}

func (e *FolderEnsurer) create(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) (string, error) {
	var path string
	err := e.Lane(ctx, account, logical, func(session provider.ProviderSession) error {
		creator, ok := session.(provider.MailboxCreator)
		if !ok {
			return ErrFolderRefused
		}
		var err error
		path, err = creator.CreateMailbox(ctx, folderSegments)
		return err
	})
	if err != nil {
		if providerRefused(err) {
			return "", ErrFolderRefused
		}
		return "", err
	}
	if path == "" {
		return "", ErrFolderRefused
	}
	return path, nil
}

// providerRefused is true only for the provider's final answer: no CREATE was accepted
// (TagPermission) or the session can't create folders (TagUnsupported). Everything else,
// such as a failed sign-in, TLS, a resource limit, a closed session or a lost connection,
// is returned as-is for the caller to retry.
func providerRefused(err error) bool {
	var providerError *provider.ProviderError
	if !errors.As(err, &providerError) {
		return false
	}
	return providerError.Tag == provider.TagPermission || providerError.Tag == provider.TagUnsupported
}

func (e *FolderEnsurer) waitForSync(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID) error {
	poll := e.Poll
	if poll <= 0 {
		poll = defaultFolderPoll
	}
	deadline := time.Now().Add(e.Timeout)
	for {
		if _, _, synced, err := e.Folders.SnoozeFolder(ctx, account, logical); err != nil {
			return err
		} else if synced {
			return nil
		}
		if !time.Now().Before(deadline) {
			return ErrFolderNotReady
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
