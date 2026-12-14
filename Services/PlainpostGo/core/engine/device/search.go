package device

import (
	"context"
	"errors"
	"sort"
	"strconv"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/engine/accounts"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	coreidentity "github.com/allhappy-labs/plainpost/services/core/mail/identity"
	"github.com/allhappy-labs/plainpost/services/core/policy/searchquery"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// directSearchTimeout bounds one Direct account's server search and hit download so a slow or unreachable IMAP
// server never stalls search results indefinitely.
const directSearchTimeout = 8 * time.Second

// directSearchMaxFetch caps how many missing messages one Direct search downloads on demand in a single search,
// balancing coverage of older mail against mobile bandwidth, battery, and local storage growth.
const directSearchMaxFetch = 20

// DirectSearchOutcome is the result of searching one windowed Direct account on its IMAP server.
type DirectSearchOutcome struct {
	// MessageIDs are the local SQLite message IDs of the server's hits (newly downloaded + already held), in
	// server order (newest UID first per mailbox).
	MessageIDs []string
	// Complete is true when every eligible windowed mailbox answered without error, timeout, unsupported syntax,
	// or truncation, and every missing hit downloaded cleanly.
	Complete bool
	// Truncated is true when the server answered cleanly without errors, but hit directSearchMaxFetch or the
	// mailbox cap so older matches may still exist on the server.
	Truncated bool
	// Partial is true when the search could not run or at least one mailbox failed/skipped or failed download.
	Partial bool
}

// SearchDirect searches a windowed Direct account's undownloaded mail on its IMAP server, fetches any missing hits
// on demand (as sparse hits without moving cursors/floors, notifying, or running rules), and returns their local
// message IDs. Search is opportunistic: network/timeout/unsupported errors return Partial=true without recording
// sync-health failures; only caller cancellation returns an error.
func (e *Engine) SearchDirect(ctx context.Context, accountID string, folders []sqlite.DirectOlderFolder,
	parsed searchquery.ParsedQuery, scopedMailboxes bool, limit int) (DirectSearchOutcome, error) {
	if len(folders) == 0 {
		return DirectSearchOutcome{Complete: true}, nil
	}
	if parsed.Expression.Kind == searchquery.KindMatchAll {
		return DirectSearchOutcome{Partial: true}, nil
	}
	run, done, err := e.begin(ctx)
	if err != nil {
		return DirectSearchOutcome{}, err
	}
	defer done()
	bounded, cancel := context.WithTimeout(run, directSearchTimeout)
	defer cancel()
	outcome, err := e.searchDirect(bounded, accountID, folders, parsed, scopedMailboxes, limit)
	if ctx.Err() != nil {
		return DirectSearchOutcome{}, ctx.Err()
	}
	if err != nil {
		return DirectSearchOutcome{Partial: true}, nil
	}
	return outcome, nil
}

func (e *Engine) searchDirect(ctx context.Context, accountID string, folders []sqlite.DirectOlderFolder,
	parsed searchquery.ParsedQuery, scopedMailboxes bool, limit int) (DirectSearchOutcome, error) {
	account, ok := e.cfg.Accounts.Account(accountID)
	if !ok {
		return DirectSearchOutcome{}, accounts.ErrUnknownAccount
	}
	release, err := e.accountLane(accountID).acquire(ctx, priorityUser)
	if err != nil {
		return DirectSearchOutcome{}, err
	}
	defer release()
	cached, err := e.cfg.Store.CachedMailboxes(ctx, accountID)
	if err != nil {
		return DirectSearchOutcome{}, err
	}
	roles := map[string]provider.SpecialUse{}
	listed := make([]string, 0, len(cached))
	for _, m := range cached {
		listed = append(listed, m.Path)
		roles[m.Path] = specialUseFromStore(m.SpecialUse)
	}
	includeTrash := scopedMailboxes || queryIncludesTrash(parsed.Expression, false)
	byPath := make(map[string]sqlite.DirectOlderFolder, len(folders))
	searchMailboxes := make([]provider.DirectSearchMailbox, 0, len(folders))
	for _, stale := range folders {
		// Re-read the folder's current windowed state inside the account lane so we never use a stale cursor,
		// floor, or UIDVALIDITY captured before the lane wait.
		fresh, err := e.cfg.Store.DirectOlderMailFolder(ctx, accountID, stale.Path)
		if err != nil {
			return DirectSearchOutcome{}, err
		}
		if fresh == nil {
			continue
		}
		role := roles[fresh.Path]
		if !role.Valid() {
			role = provider.SpecialUseNone
		}
		// Match local search: skip Junk and Trash unless explicitly scoped or positively named by in:trash.
		if !scopedMailboxes {
			if role == provider.SpecialUseJunk {
				continue
			}
			if role == provider.SpecialUseTrash && !includeTrash {
				continue
			}
		}
		byPath[fresh.Path] = *fresh
		searchMailboxes = append(searchMailboxes, provider.DirectSearchMailbox{
			Ref: provider.MailboxRef{
				Logical:             logicalMailbox(accountID),
				Provider:            mail.ProviderMailbox{ID: fresh.Path, Epoch: 1},
				ExpectedUIDValidity: fresh.Cursor.UIDValidity,
			},
			Role:  role,
			Floor: fresh.Cursor.Floor,
		})
	}
	if len(searchMailboxes) == 0 {
		return DirectSearchOutcome{Complete: true}, nil
	}
	mailboxesCapped := false
	if len(searchMailboxes) > provider.MaxTextSearchMailboxes {
		sort.SliceStable(searchMailboxes, func(i, j int) bool {
			pi, pj := directSearchRolePriority(searchMailboxes[i].Role), directSearchRolePriority(searchMailboxes[j].Role)
			if pi != pj {
				return pi < pj
			}
			return searchMailboxes[i].Ref.Provider.ID < searchMailboxes[j].Ref.Provider.ID
		})
		searchMailboxes = searchMailboxes[:provider.MaxTextSearchMailboxes]
		mailboxesCapped = true
	}
	fetchLimit := min(max(limit, 1), directSearchMaxFetch)
	var outcome DirectSearchOutcome
	var stepErr error
	err = e.cfg.Accounts.WithIMAPCredential(ctx, accountID, func(secret string, xoauth2 bool) *failure.ProviderFailure {
		session, err := e.cfg.OpenSession(ctx, account, secret, xoauth2)
		if err != nil {
			stepErr = err
			return failureOf(err)
		}
		defer session.Close()
		outcome, stepErr = e.runDirectSearch(ctx, session, account, byPath, listed, searchMailboxes, parsed, scopedMailboxes, fetchLimit, mailboxesCapped)
		return failureOf(stepErr)
	})
	if stepErr == nil {
		stepErr = err
	}
	return outcome, stepErr
}

func (e *Engine) runDirectSearch(ctx context.Context, session provider.ProviderSession, account accounts.Account,
	byPath map[string]sqlite.DirectOlderFolder, listed []string, mailboxes []provider.DirectSearchMailbox,
	parsed searchquery.ParsedQuery, scopedMailboxes bool, limit int, mailboxesCapped bool) (DirectSearchOutcome, error) {
	searcher, ok := session.(provider.DirectSearcher)
	if !ok {
		return DirectSearchOutcome{Partial: true}, nil
	}
	fetcher, hasFetcher := session.(provider.UIDFetcher)
	var result provider.DirectSearchResult
	err := e.guard("device sync: direct search", func() (err error) {
		result, err = searcher.SearchDirect(ctx, provider.DirectSearch{
			Query:           parsed,
			Limit:           limit,
			Mailboxes:       mailboxes,
			ScopedMailboxes: scopedMailboxes,
		})
		return err
	})
	if err != nil {
		if errors.Is(err, provider.ErrSearchUnsupported) || errors.Is(err, provider.ErrInvalidSearchText) {
			return DirectSearchOutcome{Partial: true}, nil
		}
		return DirectSearchOutcome{}, err
	}
	partial := result.Partial
	truncated := result.Truncated || mailboxesCapped
	if len(result.Refs) == 0 {
		return DirectSearchOutcome{
			Complete:  !partial && !truncated,
			Truncated: !partial && truncated,
			Partial:   partial,
		}, nil
	}
	// Group matched UIDs by mailbox in result order.
	type mailboxHits struct {
		path        string
		uidValidity uint32
		uids        []uint32
	}
	var groups []*mailboxHits
	groupIndex := map[string]int{}
	for _, ref := range result.Refs {
		uid64, err := strconv.ParseUint(ref.RawID, 10, 32)
		if err != nil || uid64 == 0 {
			continue
		}
		path := ref.Mailbox.Provider.ID
		idx, exists := groupIndex[path]
		if !exists {
			idx = len(groups)
			groupIndex[path] = idx
			groups = append(groups, &mailboxHits{path: path, uidValidity: ref.Mailbox.ExpectedUIDValidity})
		}
		groups[idx].uids = append(groups[idx].uids, uint32(uid64))
	}
	var allMessageIDs []string
	seenIDs := map[string]bool{}
	for _, group := range groups {
		folder, exists := byPath[group.path]
		if !exists || folder.Cursor.UIDValidity != group.uidValidity {
			partial = true
			continue
		}
		known, err := e.cfg.Store.MessageIDsForUIDs(ctx, account.ID, group.path, group.uidValidity, group.uids)
		if err != nil {
			return DirectSearchOutcome{}, err
		}
		var missing []uint32
		for _, uid := range group.uids {
			if _, held := known[uid]; !held {
				missing = append(missing, uid)
			}
		}
		if len(missing) > 0 {
			if !hasFetcher {
				partial = true
			} else {
				ref := provider.MailboxRef{
					Logical:             logicalMailbox(account.ID),
					Provider:            mail.ProviderMailbox{ID: group.path, Epoch: 1},
					ExpectedUIDValidity: group.uidValidity,
				}
				var page provider.SyncPage
				fetchErr := e.guard("device sync: direct search fetch", func() (err error) {
					page, err = fetcher.FetchMailboxUIDs(ctx, ref, missing)
					return err
				})
				if fetchErr != nil || page.EpochReset {
					if ctx.Err() != nil {
						return DirectSearchOutcome{}, ctx.Err()
					}
					partial = true
				} else if len(page.Changes) > 0 {
					component := coreidentity.MailboxComponent(group.path, listed)
					commit, calendarMessages, commitErr := e.pageCommit(ctx, session, account, group.path, component, page)
					if commitErr != nil {
						if ctx.Err() != nil {
							return DirectSearchOutcome{}, ctx.Err()
						}
						partial = true
					} else {
						// Commit as sparse hits: never overwrites core_sync_cursors, mailbox_sync_state,
						// or clears a folder's recorded older-mail failure.
						commit.SparseHits = true
						commit.Older = &store.OlderPage{WindowFloor: folder.Cursor.Floor}
						commit.Notification = store.NotifyNever
						commit.AlertWindow = e.cfg.AlertWindow.Seconds()
						commit.Now = unixSeconds(e.cfg.Now())
						committed, commitErr := e.cfg.Store.CommitSyncPage(ctx, commit, nil)
						if commitErr != nil {
							if errors.Is(commitErr, sqlite.ErrSourceChanged) {
								return DirectSearchOutcome{Partial: true}, nil
							}
							return DirectSearchOutcome{}, commitErr
						}
						e.messagesErased(ctx, account.ID, committed.SoftDeleted)
						if e.cfg.CalendarParts != nil && len(calendarMessages) > 0 {
							e.cfg.CalendarParts(ctx, account.ID, calendarMessages)
						}
						if committed.LastSeq > 0 && e.cfg.Events.MailboxChanged != nil {
							e.cfg.Events.MailboxChanged(account.ID, group.path, committed.LastSeq)
						}
						// Re-read the UID -> messageID mapping now that missing hits are committed.
						if updated, err := e.cfg.Store.MessageIDsForUIDs(ctx, account.ID, group.path, group.uidValidity, group.uids); err == nil {
							known = updated
						}
					}
				}
			}
		}
		for _, uid := range group.uids {
			id := known[uid]
			if id == "" || seenIDs[id] {
				continue
			}
			seenIDs[id] = true
			allMessageIDs = append(allMessageIDs, id)
		}
	}
	return DirectSearchOutcome{
		MessageIDs: allMessageIDs,
		Complete:   !partial && !truncated,
		Truncated:  !partial && truncated,
		Partial:    partial,
	}, nil
}

func queryIncludesTrash(e searchquery.Expression, negated bool) bool {
	switch e.Kind {
	case searchquery.KindLocation:
		return !negated && e.Location == searchquery.LocationTrash
	case searchquery.KindAll, searchquery.KindAny:
		for _, child := range e.Children {
			if queryIncludesTrash(child, negated) {
				return true
			}
		}
	case searchquery.KindNot:
		if len(e.Children) == 1 {
			return queryIncludesTrash(e.Children[0], !negated)
		}
	}
	return false
}

func directSearchRolePriority(role provider.SpecialUse) int {
	switch role {
	case provider.SpecialUseAll:
		return 0
	case provider.SpecialUseInbox:
		return 1
	case provider.SpecialUseSent:
		return 2
	case provider.SpecialUseArchive:
		return 3
	case provider.SpecialUseDrafts:
		return 4
	default:
		return 5
	}
}

func specialUseFromStore(raw string) provider.SpecialUse {
	switch raw {
	case `\Inbox`, "INBOX":
		return provider.SpecialUseInbox
	case `\Sent`:
		return provider.SpecialUseSent
	case `\Drafts`:
		return provider.SpecialUseDrafts
	case `\Trash`:
		return provider.SpecialUseTrash
	case `\Junk`:
		return provider.SpecialUseJunk
	case `\Archive`:
		return provider.SpecialUseArchive
	case `\All`:
		return provider.SpecialUseAll
	default:
		return provider.SpecialUseNone
	}
}
