// Package unreadtest decodes the Protocol/unread-v1 vector cases for the Go readers: the pure reader in
// core/policy/unread and the live-Postgres reader in internal/node/postgres. Only tests import it.
package unreadtest

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/allhappy-labs/plainpost/services/core/policy/unread"
)

// Folder is one folder of a case: a provider mailbox epoch, its special use and whether the epoch is current.
// The same path listed at two epochs is a UIDVALIDITY change: the older epoch is retired.
type Folder struct {
	Path   string  `json:"path"`
	Role   string  `json:"role"`
	Epoch  *uint64 `json:"epoch"`
	Active *bool   `json:"active"`
}

// IsActive is false only for a folder the case marks retired.
func (folder Folder) IsActive() bool { return folder.Active == nil || *folder.Active }

// EpochNumber is the folder's epoch, 1 when the case doesn't say.
func (folder Folder) EpochNumber() uint64 {
	if folder.Epoch == nil {
		return 1
	}
	return *folder.Epoch
}

// Place is one membership of a message: a folder path, and the epoch when the case names one (a bare path in
// the vectors, or {"path", "epoch"}).
type Place struct {
	Path  string  `json:"path"`
	Epoch *uint64 `json:"epoch"`
}

// UnmarshalJSON reads a bare path or {"path", "epoch"}.
func (place *Place) UnmarshalJSON(data []byte) error {
	var path string
	if err := json.Unmarshal(data, &path); err == nil {
		*place = Place{Path: path}
		return nil
	}
	type plain Place
	var value plain
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	*place = Place(value)
	return nil
}

// Membership is one resolved membership: the listed folder's path and the epoch.
type Membership struct {
	Path  string
	Epoch uint64
}

// Move is one queued ingest action of a message.
type Move struct {
	Source string `json:"source"`
	State  string `json:"state"`
}

// Message is one message of a case and the folders it is listed in.
type Message struct {
	ID      string  `json:"id"`
	In      []Place `json:"in"`
	Seen    bool    `json:"seen"`
	Deleted bool    `json:"deleted"`
	Flagged bool    `json:"flagged"`
	// Removal is "", "none", "requested" (a tombstone the provider hasn't confirmed) or "confirmed".
	Removal string `json:"removal"`
	Moves   []Move `json:"moves"`
	// Conversation names the message's conversation within the case ("": none, it counts alone).
	Conversation string `json:"conversation"`
}

// Flags are the membership flags the message's states give every one of its memberships.
func (message Message) Flags() []string {
	var flags []string
	if message.Seen {
		flags = append(flags, "seen")
	}
	if message.Deleted {
		flags = append(flags, "deleted")
	}
	if message.Flagged {
		flags = append(flags, "flagged")
	}
	return flags
}

// Input is a case's input.
type Input struct {
	Folders  []Folder  `json:"folders"`
	Messages []Message `json:"messages"`
}

// Expect is a case's expect: every listed folder's count, every inbox folder's unread conversations, and their
// sum (the push badge).
type Expect struct {
	Unread        map[string]uint64 `json:"unread"`
	Conversations map[string]uint64 `json:"conversations"`
	Badge         uint64            `json:"badge"`
}

// Rows turns a case into the Node's rows: one membership per listed folder, carrying the message's flags,
// tombstone and queued moves. Memberships resolves each place.
func (in Input) Rows() ([]unread.Mailbox, []unread.Membership, error) {
	if err := in.checkFolders(); err != nil {
		return nil, nil, err
	}
	var mailboxes []unread.Mailbox
	for _, folder := range in.Folders {
		mailboxes = append(mailboxes, unread.Mailbox{ID: folder.Path, Epoch: folder.EpochNumber(), Inbox: folder.Role == "inbox", Active: folder.IsActive()})
	}
	var memberships []unread.Membership
	for _, message := range in.Messages {
		var moves []unread.Move
		for _, move := range message.Moves {
			moves = append(moves, unread.Move{Source: move.Source, State: move.State})
		}
		places, err := in.Memberships(message)
		if err != nil {
			return nil, nil, err
		}
		for _, place := range places {
			memberships = append(memberships, unread.Membership{
				MessageID: message.ID, Mailbox: place.Path, Epoch: place.Epoch, Flags: message.Flags(),
				RemovalConfirmed: message.Removal == "confirmed", Moves: moves, ConversationKey: message.Conversation,
			})
		}
	}
	return mailboxes, memberships, nil
}

// checkFolders refuses what no provider lists: a folder epoch listed twice, two spellings of INBOX (RFC 3501
// section 5.1: INBOX is case-insensitive, so a server lists it once), a retired epoch left active beside a later
// one (a UIDVALIDITY change retires the older epoch), or one path with two roles.
func (in Input) checkFolders() error {
	type key struct {
		path  string
		epoch uint64
	}
	seen := map[key]bool{}
	inbox := ""
	byPath := map[string][]Folder{}
	for _, folder := range in.Folders {
		at := key{folder.Path, folder.EpochNumber()}
		if seen[at] {
			return fmt.Errorf("folder %q epoch %d listed twice", folder.Path, at.epoch)
		}
		seen[at] = true
		if strings.EqualFold(folder.Path, "INBOX") {
			if inbox != "" && inbox != folder.Path {
				return fmt.Errorf("INBOX listed as %q and %q", inbox, folder.Path)
			}
			inbox = folder.Path
		}
		byPath[folder.Path] = append(byPath[folder.Path], folder)
	}
	for path, folders := range byPath {
		sort.Slice(folders, func(left, right int) bool { return folders[left].EpochNumber() < folders[right].EpochNumber() })
		for index, folder := range folders {
			if folder.Role != folders[0].Role {
				return fmt.Errorf("folder %q has two roles", path)
			}
			if index < len(folders)-1 && folder.IsActive() {
				return fmt.Errorf("folder %q epoch %d is active beside a later epoch", path, folder.EpochNumber())
			}
		}
	}
	return nil
}

// Memberships resolves a message's places to listed folders. A bare path names the folder's only listed epoch
// (a path listed at several epochs needs its epoch named). INBOX in any case is the listed INBOX, as the Node's
// import keeps the server's spelling (provider/import.go). A place no folder lists is refused.
func (in Input) Memberships(message Message) ([]Membership, error) {
	var result []Membership
	for _, place := range message.In {
		path := place.Path
		var epochs []uint64
		for _, folder := range in.Folders {
			if folder.Path == path || (strings.EqualFold(path, "INBOX") && strings.EqualFold(folder.Path, "INBOX")) {
				path = folder.Path
				epochs = append(epochs, folder.EpochNumber())
			}
		}
		if len(epochs) == 0 {
			return nil, fmt.Errorf("message %s is in %q, which the case doesn't list", message.ID, place.Path)
		}
		switch {
		case place.Epoch != nil:
			found := false
			for _, epoch := range epochs {
				found = found || epoch == *place.Epoch
			}
			if !found {
				return nil, fmt.Errorf("message %s is in %q epoch %d, which the case doesn't list", message.ID, place.Path, *place.Epoch)
			}
			result = append(result, Membership{Path: path, Epoch: *place.Epoch})
		case len(epochs) == 1:
			result = append(result, Membership{Path: path, Epoch: epochs[0]})
		default:
			return nil, fmt.Errorf("message %s is in %q, listed at several epochs: name one", message.ID, place.Path)
		}
	}
	return result, nil
}

// CountMap is counts by mailbox, the shape of Expect.Unread.
func CountMap(counts []unread.Count) map[string]uint64 {
	result := make(map[string]uint64, len(counts))
	for _, count := range counts {
		result[count.Mailbox] = count.Unread
	}
	return result
}

// ConversationMap is the inbox rows' unread conversations by mailbox, the shape of Expect.Conversations.
func ConversationMap(counts []unread.Count) map[string]uint64 {
	result := map[string]uint64{}
	for _, count := range counts {
		if count.Inbox {
			result[count.Mailbox] = count.Conversations
		}
	}
	return result
}

// SameCounts reports whether two count maps list the same folders with the same numbers.
func SameCounts(left, right map[string]uint64) bool {
	if len(left) != len(right) {
		return false
	}
	for mailbox, count := range left {
		if other, ok := right[mailbox]; !ok || other != count {
			return false
		}
	}
	return true
}
