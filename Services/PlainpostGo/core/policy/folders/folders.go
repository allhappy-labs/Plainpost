// Package folders decides which provider mailbox holds which role (Inbox, Sent, Drafts, Trash, Junk,
// Archive, All Mail), as pure functions of the mailboxes a provider lists. It is the mail core's folder
// policy: core/provider reads LIST (or Exchange's folder names) into Mailbox rows and asks these pickers.
// Protocol/folders-v1 pins them (TestVectorSpecialUseFolders in core/provider, which reads the vectors
// through LIST parsing; its Swift twin is Tests/PlainpostCoreTests/FoldersVectorTests.swift).
package folders

import "strings"

// SpecialUse is a mailbox's role.
type SpecialUse string

const (
	SpecialUseNone    SpecialUse = "none"
	SpecialUseInbox   SpecialUse = "inbox"
	SpecialUseSent    SpecialUse = "sent"
	SpecialUseDrafts  SpecialUse = "drafts"
	SpecialUseTrash   SpecialUse = "trash"
	SpecialUseJunk    SpecialUse = "junk"
	SpecialUseArchive SpecialUse = "archive"
	SpecialUseAll     SpecialUse = "all"
)

// Valid reports whether s is one of the roles above.
func (s SpecialUse) Valid() bool {
	switch s {
	case SpecialUseNone, SpecialUseInbox, SpecialUseSent, SpecialUseDrafts, SpecialUseTrash, SpecialUseJunk, SpecialUseArchive, SpecialUseAll:
		return true
	}
	return false
}

// Mailbox is one provider mailbox as the pickers see it (provider.ProviderMailboxDescriptor).
type Mailbox struct {
	ID          string
	DisplayName string
	Selectable  bool
	SpecialUse  SpecialUse
	// Delimiter is the hierarchy delimiter LIST named for it ("" for NIL, a flat namespace). Discovery only:
	// never stored, and nothing the pickers decide on.
	Delimiter string `json:"-"`
}

// googleRoles are activated when discovered; the first four are required. Gmail archive moves to
// All Mail.
var googleRoles = []struct {
	role     SpecialUse
	required bool
}{
	{SpecialUseInbox, true}, {SpecialUseSent, true}, {SpecialUseDrafts, true}, {SpecialUseTrash, true},
	{SpecialUseAll, false}, {SpecialUseArchive, false}, {SpecialUseJunk, false},
}

// GoogleRoles picks a Gmail account's role mailboxes from its selectable mailboxes: one per role, in
// googleRoles order, with INBOX as the inbox when none is flagged \Inbox (RFC 3501 names it; Gmail does
// not flag it). ok is false when a required role is missing or shares its mailbox with an earlier role.
func GoogleRoles(mailboxes []Mailbox) (selected []Mailbox, ok bool) {
	byRole := make(map[SpecialUse]Mailbox)
	var namedInbox *Mailbox
	for _, descriptor := range mailboxes {
		if !descriptor.Selectable {
			continue
		}
		if descriptor.SpecialUse != SpecialUseNone {
			byRole[descriptor.SpecialUse] = descriptor
		}
		if strings.EqualFold(descriptor.ID, "INBOX") {
			copy := descriptor
			namedInbox = &copy
		}
	}
	// RFC 3501 names the inbox; Gmail does not flag it \Inbox.
	if _, ok := byRole[SpecialUseInbox]; !ok && namedInbox != nil {
		byRole[SpecialUseInbox] = *namedInbox
	}
	selected = make([]Mailbox, 0, len(googleRoles))
	seen := make(map[string]struct{})
	for _, candidate := range googleRoles {
		descriptor, ok := byRole[candidate.role]
		if !ok {
			if candidate.required {
				return nil, false
			}
			continue
		}
		if _, duplicate := seen[descriptor.ID]; duplicate {
			if candidate.required {
				return nil, false
			}
			continue
		}
		seen[descriptor.ID] = struct{}{}
		selected = append(selected, Mailbox{ID: descriptor.ID, DisplayName: descriptor.DisplayName, Selectable: true, SpecialUse: candidate.role})
	}
	return selected, true
}

// microsoftRoleNames are Exchange's own folder names, read for a role no mailbox is flagged with.
// Whether Exchange flags them (RFC 6154) is unverified against a real account, so neither answer stops
// an import.
var microsoftRoleNames = []struct {
	role  SpecialUse
	names []string
}{
	{SpecialUseSent, []string{"Sent Items", "Sent"}},
	{SpecialUseDrafts, []string{"Drafts"}},
	{SpecialUseTrash, []string{"Deleted Items", "Deleted", "Trash"}},
	{SpecialUseJunk, []string{"Junk Email", "Junk"}},
	{SpecialUseArchive, []string{"Archive"}},
}

// MicrosoftRolesFromNames gives each role no selectable mailbox is flagged with to the first
// unflagged selectable mailbox with one of Exchange's names for it (case-insensitive). It returns a
// copy; mailboxes is unchanged.
func MicrosoftRolesFromNames(mailboxes []Mailbox) []Mailbox {
	flagged := make(map[SpecialUse]bool)
	for _, mailbox := range mailboxes {
		if mailbox.Selectable && mailbox.SpecialUse != SpecialUseNone {
			flagged[mailbox.SpecialUse] = true
		}
	}
	result := append([]Mailbox(nil), mailboxes...)
	for _, candidate := range microsoftRoleNames {
		if flagged[candidate.role] {
			continue
		}
	names:
		for _, name := range candidate.names {
			for index := range result {
				mailbox := &result[index]
				if mailbox.Selectable && mailbox.SpecialUse == SpecialUseNone && strings.EqualFold(mailbox.ID, name) {
					mailbox.SpecialUse = candidate.role
					break names
				}
			}
		}
	}
	return result
}

// ApplyImportedRoles makes a generic account's imported Sent and Trash paths (empty: none imported)
// authoritative over the server's flags (Purelymail flags none; another server may flag a different
// mailbox), and reads INBOX as the inbox when no mailbox is flagged \Inbox (RFC 3501 names it). It
// rewrites mailboxes in place.
func ApplyImportedRoles(mailboxes []Mailbox, sentID, trashID string) {
	imported := make(map[SpecialUse]string, 2)
	if sentID != "" {
		imported[SpecialUseSent] = sentID
	}
	if trashID != "" {
		imported[SpecialUseTrash] = trashID
	}
	flaggedInbox := false
	for _, mailbox := range mailboxes {
		if mailbox.Selectable && mailbox.SpecialUse == SpecialUseInbox {
			flaggedInbox = true
		}
	}
	for index := range mailboxes {
		mailbox := &mailboxes[index]
		for role, id := range imported {
			if mailbox.SpecialUse == role && mailbox.ID != id {
				mailbox.SpecialUse = SpecialUseNone
			}
		}
		for role, id := range imported {
			if mailbox.ID == id {
				mailbox.SpecialUse = role
			}
		}
		if !flaggedInbox && mailbox.SpecialUse == SpecialUseNone && strings.EqualFold(mailbox.ID, "INBOX") {
			mailbox.SpecialUse = SpecialUseInbox
		}
	}
}

// JunkMailbox picks a generic IMAP account's Junk mailbox from the discovered mailboxes, so Node-run
// rules (Move to Junk, Block) have a destination. The import request names no Junk path, so it comes
// from the provider, in this order: the mailbox flagged \Junk, one named exactly Junk, one named
// exactly Spam (both case-insensitive), then one whose last path component is Junk or Spam. More than
// one candidate in the first tier that has any leaves the account without a Junk role. A mailbox
// already holding a requested role (roles), or named like another role, is never taken.
func JunkMailbox(mailboxes []Mailbox, roles []Mailbox) (Mailbox, bool) {
	taken := make(map[string]bool, len(roles))
	for _, role := range roles {
		taken[role.ID] = true
	}
	var flagged, junk, spam, nested []Mailbox
	for _, descriptor := range mailboxes {
		if !descriptor.Selectable || taken[descriptor.ID] || otherRoleName(descriptor.ID) {
			continue
		}
		switch {
		case descriptor.SpecialUse == SpecialUseJunk:
			flagged = append(flagged, descriptor)
		case descriptor.SpecialUse != SpecialUseNone:
			continue
		case strings.EqualFold(descriptor.ID, "junk"):
			junk = append(junk, descriptor)
		case strings.EqualFold(descriptor.ID, "spam"):
			spam = append(spam, descriptor)
		case junkName(lastIMAPPathComponent(descriptor.ID)):
			nested = append(nested, descriptor)
		}
	}
	for _, candidates := range [][]Mailbox{flagged, junk, spam, nested} {
		if len(candidates) == 1 {
			return Mailbox{ID: candidates[0].ID, DisplayName: candidates[0].DisplayName, Selectable: true, SpecialUse: SpecialUseJunk}, true
		}
		if len(candidates) > 1 {
			return Mailbox{}, false
		}
	}
	return Mailbox{}, false
}

func junkName(name string) bool {
	return strings.EqualFold(name, "junk") || strings.EqualFold(name, "spam")
}

// otherRoleName mirrors the generic mailbox names the Node already reads as another role (postgres
// genericMailboxFacts), so a Junk role never contradicts them.
func otherRoleName(name string) bool {
	switch strings.ToLower(name) {
	case "inbox", "sent", "drafts", "trash", "deleted", "deleted messages", "archive", "all mail", "all":
		return true
	}
	return false
}

func lastIMAPPathComponent(name string) string {
	if index := strings.LastIndexAny(name, "./"); index >= 0 {
		return name[index+1:]
	}
	return name
}
