package device

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Mailbox roles for the Direct actions: Swift's ArchiveMailbox, TrashMailbox and JunkMailbox
// (Sources/PlainpostCore), over an account's cached mailboxes.

// Swift's refusal texts, shown to the user as is.
const (
	noArchiveMessage           = "This account has no Archive folder, so the message wasn't archived."
	noTrashMessage             = "This account has no Trash mailbox, so the message wasn't deleted."
	permanentOutsideTrashText  = "Only a message in Trash can be deleted permanently."
	noJunkMessage              = "This account has no Junk folder"
	folderNotInAccountMessage  = "That folder isn't in this account."
	mailboxStateChangedMessage = "Mailbox state changed. Sync is required before updating this message."
	credentialsUnavailableText = "IMAP credentials are not available."
	archiveDefaultName         = "Archive"
)

type mailboxList []sqlite.CachedMailbox

func (l mailboxList) selectable() mailboxList {
	out := make(mailboxList, 0, len(l))
	for _, m := range l {
		if m.Selectable {
			out = append(out, m)
		}
	}
	return out
}

func (l mailboxList) find(path string) (sqlite.CachedMailbox, bool) {
	for _, m := range l {
		if m.Path == path {
			return m, true
		}
	}
	return sqlite.CachedMailbox{}, false
}

func runeLen(s string) int { return utf8.RuneCountInString(s) }

func hasPrefixFold(s, prefix string) bool {
	return runeLen(s) > runeLen(prefix) && strings.HasPrefix(strings.ToUpper(s), strings.ToUpper(prefix))
}

func gmailParent(path string) string {
	for _, parent := range []string{"[Gmail]/", "[Google Mail]/"} {
		if hasPrefixFold(path, parent) {
			return parent
		}
	}
	return ""
}

// isGmailList is ArchiveMailbox.isGmail.
func isGmailList(l mailboxList) bool {
	for _, m := range l {
		if gmailParent(m.Path) != "" {
			return true
		}
	}
	return false
}

func archiveCandidateName(raw string) (string, bool) {
	path := sqlite.DecodeModifiedUTF7(raw)
	for _, parent := range []string{"INBOX/", "INBOX."} {
		if hasPrefixFold(path, parent) {
			name := string([]rune(path)[runeLen(parent):])
			return name, !strings.Contains(name, "/")
		}
	}
	return path, !strings.Contains(path, "/")
}

// archivePath is ArchiveMailbox.path(in:).
func archivePath(listed mailboxList) string {
	mailboxes := listed.selectable()
	for _, m := range mailboxes {
		if strings.EqualFold(m.SpecialUse, `\Archive`) {
			return m.Path
		}
	}
	if isGmailList(mailboxes) {
		for _, m := range mailboxes {
			if strings.EqualFold(m.SpecialUse, `\All`) {
				return m.Path
			}
		}
		for _, m := range mailboxes {
			if parent := gmailParent(m.Path); m.SpecialUse == "" && parent != "" && strings.EqualFold(string([]rune(m.Path)[runeLen(parent):]), "All Mail") {
				return m.Path
			}
		}
	}
	best := ""
	for _, m := range mailboxes {
		name, ok := archiveCandidateName(m.Path)
		if m.SpecialUse != "" || !ok || !strings.EqualFold(name, archiveDefaultName) {
			continue
		}
		if best == "" || runeLen(m.Path) < runeLen(best) || (runeLen(m.Path) == runeLen(best) && m.Path < best) {
			best = m.Path
		}
	}
	if best != "" {
		return best
	}
	for _, m := range mailboxes {
		if strings.EqualFold(m.SpecialUse, `\All`) {
			return m.Path
		}
	}
	return ""
}

// archiveDestination is ArchiveMailbox.destination(requested:in:): "" (or "Archive") is the account's Archive;
// another name is the cached folder of that name (any case), or the name itself.
func archiveDestination(requested string, l mailboxList) string {
	requested = strings.TrimSpace(requested)
	if requested != "" && !strings.EqualFold(requested, archiveDefaultName) {
		for _, m := range l {
			if strings.EqualFold(m.Path, requested) {
				return m.Path
			}
		}
		return requested
	}
	return archivePath(l)
}

func isTrashSpecialUse(specialUse string) bool { return strings.EqualFold(specialUse, `\Trash`) }

// trashPath is TrashMailbox.path(in:).
func trashPath(listed mailboxList) string {
	mailboxes := listed.selectable()
	for _, m := range mailboxes {
		if isTrashSpecialUse(m.SpecialUse) {
			return m.Path
		}
	}
	best, bestRank := "", 0
	for _, m := range mailboxes {
		rank, ok := sqlite.TrashNameRank(m.Path, m.SpecialUse)
		if !ok {
			continue
		}
		if best == "" || rank < bestRank || (rank == bestRank && m.Path < best) {
			best, bestRank = m.Path, rank
		}
	}
	return best
}

// isTrash is TrashMailbox.isTrash(path:specialUse:accountMailboxes:).
func isTrash(path, specialUse string, account mailboxList) bool {
	if isTrashSpecialUse(specialUse) {
		return true
	}
	for _, m := range account {
		if m.Selectable && isTrashSpecialUse(m.SpecialUse) {
			return false
		}
	}
	_, ok := sqlite.TrashNameRank(path, specialUse)
	return ok
}

// isInTrash is TrashDelete.isInTrash.
func isInTrash(path string, cached mailboxList) bool {
	specialUse := ""
	if m, ok := cached.find(path); ok {
		specialUse = m.SpecialUse
	}
	return isTrash(path, specialUse, cached) || trashPath(cached) == path
}

// isArchive is ArchiveMailbox.isArchive.
func isArchive(path, specialUse string, account mailboxList) bool {
	if resolved := archivePath(account); resolved != "" {
		return resolved == path
	}
	return archivePath(mailboxList{{Path: path, SpecialUse: specialUse, Selectable: true}}) != ""
}

func lastPathComponent(path string) string {
	if i := strings.LastIndexAny(path, "/."); i >= 0 {
		return path[i+1:]
	}
	return path
}

// junkPath is JunkMailbox.path(in:): "" when the account has none, or two folders tie.
func junkPath(listed mailboxList) string {
	mailboxes := listed.selectable()
	for _, m := range mailboxes {
		if strings.EqualFold(m.SpecialUse, `\Junk`) {
			return m.Path
		}
	}
	var named mailboxList
	for _, m := range mailboxes {
		if m.SpecialUse != "" || strings.EqualFold(m.Path, "INBOX") || isTrash(m.Path, m.SpecialUse, mailboxes) || isArchive(m.Path, m.SpecialUse, mailboxes) {
			continue
		}
		named = append(named, m)
	}
	tiers := []func(sqlite.CachedMailbox) bool{
		func(m sqlite.CachedMailbox) bool { return strings.EqualFold(m.Path, "junk") },
		func(m sqlite.CachedMailbox) bool { return strings.EqualFold(m.Path, "spam") },
		func(m sqlite.CachedMailbox) bool {
			last := strings.ToLower(lastPathComponent(m.Path))
			return last == "junk" || last == "spam"
		},
	}
	for _, tier := range tiers {
		var matches []string
		for _, m := range named {
			if tier(m) {
				matches = append(matches, m.Path)
			}
		}
		if len(matches) == 1 {
			return matches[0]
		}
		if len(matches) > 1 {
			return ""
		}
	}
	return ""
}

// inboxPath is MailboxDirectory.inboxMailboxPath: the \Inbox-flagged folder, else INBOX.
func inboxRolePath(l mailboxList) string {
	for _, m := range l {
		if strings.EqualFold(m.SpecialUse, `\Inbox`) {
			return m.Path
		}
	}
	return "INBOX"
}

// sentPath is the account's Sent folder for the local Sent copy: the \Sent-flagged cached folder, else "Sent"
// (Swift reads accounts.sent_mailbox; the host passes it as SendDraft.sentMailbox).
func sentPath(l mailboxList) string {
	for _, m := range l.selectable() {
		if strings.EqualFold(m.SpecialUse, `\Sent`) {
			return m.Path
		}
	}
	return "Sent"
}

// SpamDestination is the folder Mark as Spam (notSpam false) or Not Spam moves accountID's message to when no
// destination is named, as PerformAction resolves it: the account's Junk folder (none: the refusal to show) or its
// Inbox. Client-runtime A4: the store-first MailboxAction journals that move through the router.
func (e *Engine) SpamDestination(ctx context.Context, accountID string, notSpam bool) (string, error) {
	cached, err := e.cachedList(ctx, accountID)
	if err != nil {
		return "", err
	}
	if notSpam {
		return inboxRolePath(cached), nil
	}
	if path := junkPath(cached); path != "" {
		return path, nil
	}
	return "", refused(noJunkMessage)
}

// NoTrashRefusal is the refusal of a delete on an account with no Trash folder (the text to show).
func NoTrashRefusal() error { return refused(noTrashMessage) }

// AccountRoles are an account's role folders as the actions resolve them from its cached mailboxes (Swift's
// InboxMailbox, ArchiveMailbox, TrashMailbox and JunkMailbox): "" for a role the cached list has no folder for. Listed
// reports whether any mailbox is cached at all (an account never synced has none, and its roles aren't known yet).
type AccountRoles struct {
	Inbox, Archive, Trash, Junk string
	Listed                      bool
}

// Roles are accountID's role folders from its cached mailboxes (the action contract's inverse and availability,
// agent-actions slice 5). It reads only the store.
func (e *Engine) Roles(ctx context.Context, accountID string) (AccountRoles, error) {
	cached, err := e.cachedList(ctx, accountID)
	if err != nil {
		return AccountRoles{}, err
	}
	return RolesFrom(cached), nil
}

// RolesFrom are the role folders of an account whose cached mailboxes are cached (Roles without an engine: a reader
// core's ActionCatalog).
func RolesFrom(cached []sqlite.CachedMailbox) AccountRoles {
	l := mailboxList(cached)
	return AccountRoles{Inbox: inboxRolePath(l), Archive: archiveDestination("", l), Trash: trashPath(l), Junk: junkPath(l),
		Listed: len(l) > 0}
}

// IsTrash says whether a move of accountID's message to path is a move to Trash, as the device's delete reads it
// (TrashDelete.isInTrash over the cached mailboxes: the \Trash-flagged folder, else the best-ranked Trash name, and
// any unflagged folder with a Trash name when none is flagged), and whether the account has cached mailboxes at all
// (listed false: nothing is known, the caller must assume it may be). It reads only the store.
func (e *Engine) IsTrash(ctx context.Context, accountID, path string) (trash, listed bool, err error) {
	cached, err := e.cachedList(ctx, accountID)
	if err != nil {
		return false, false, err
	}
	if len(cached) == 0 {
		return false, false, nil
	}
	return isInTrash(path, cached), true, nil
}
