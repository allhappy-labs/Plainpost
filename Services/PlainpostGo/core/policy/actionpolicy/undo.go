package actionpolicy

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// Roles are the folders of the account that the role actions move to.
type Roles struct {
	Inbox   string `json:"inbox,omitempty"`
	Archive string `json:"archive,omitempty"`
	Trash   string `json:"trash,omitempty"`
	Junk    string `json:"junk,omitempty"`
}

// MessageState is one target as the core recorded it before the change: the folder its copy was in, its read and
// flag state and its user labels (the client-runtime design's removed_keys and was_flagged, section 2.5).
type MessageState struct {
	ID       string   `json:"id"`
	Mailbox  string   `json:"mailbox"`
	Seen     bool     `json:"seen"`
	Flagged  bool     `json:"flagged"`
	LabelIDs []string `json:"labelIDs,omitempty"`
}

// Before is the state an inverse is computed from, recorded before anything changes (design, section 3.1).
type Before struct {
	Roles    Roles          `json:"roles"`
	Messages []MessageState `json:"messages"`
}

// Undo is an undo entry's contract part (client-runtime design, section 2.5): the inverse actions, and when the entry
// stops being offered (now + the catalogue entry's undo.windowSeconds). Inverse is empty when the action changed
// nothing that can be put back: every target already as asked, or not found.
type Undo struct {
	Inverse   []mailactionsv1.Action `json:"inverse"`
	ExpiresAt time.Time              `json:"expiresAt"`
}

// ErrMissingRole: the action moves to a role folder the account's Roles don't name.
var ErrMissingRole = errors.New("mail action: the account has no folder for this role")

// Inverse returns how to undo action, given the targets' state before it. Each inverse acts only on the targets
// the action changed, in the action's order:
//
//   - mark_read ↔ mark_unread, flag ↔ unflag, label_add ↔ label_remove: on the targets whose state differed;
//   - archive, unarchive, move, trash, spam, not_spam: a mail.move per folder the copies left (in the order of each
//     folder's first target), back to it, shownIn the folder they went to; a copy already there is left out.
//
// A target the state doesn't list (not found) has no inverse. Undo cancels the queued change while it hasn't
// begun dispatching and journals these inverses after (client-runtime design, section 2.5); that choice is the
// journal's, not this function's.
func Inverse(action mailactionsv1.Action, before Before, now time.Time) (Undo, error) {
	kind, err := kindOf(action)
	if err != nil {
		return Undo{}, err
	}
	entry, ok := Entry(kind)
	if !ok {
		return Undo{}, fmt.Errorf("mail action: %q is not in this build's catalogue", kind)
	}
	if entry.Undo.Kind != mailactionsv1.ActionUndoKindInverse {
		return Undo{}, fmt.Errorf("mail action: %q has no inverse (undo %q)", kind, entry.Undo.Kind)
	}
	state := make(map[string]MessageState, len(before.Messages))
	for _, message := range before.Messages {
		state[message.ID] = message
	}
	pick := func(ids []string, changed func(MessageState) bool) []string {
		var picked []string
		for _, id := range ids {
			if message, ok := state[id]; ok && changed(message) {
				picked = append(picked, id)
			}
		}
		return picked
	}
	var inverse []mailactionsv1.Action
	add := func(ids []string, build func([]string) mailactionsv1.Action) {
		if len(ids) > 0 {
			inverse = append(inverse, build(ids))
		}
	}
	moveBack := func(ids []string, destination string) error {
		if destination == "" {
			return ErrMissingRole
		}
		var sources []string
		groups := map[string][]string{}
		for _, id := range pick(ids, func(m MessageState) bool { return m.Mailbox != destination }) {
			source := state[id].Mailbox
			if _, ok := groups[source]; !ok {
				sources = append(sources, source)
			}
			groups[source] = append(groups[source], id)
		}
		for _, source := range sources {
			shownIn := destination
			inverse = append(inverse, mailactionsv1.Action{Move: &mailactionsv1.Move{
				MessageIDs: groups[source], Destination: source, ShownIn: &shownIn}})
		}
		return nil
	}

	switch {
	case action.MarkRead != nil:
		add(pick(action.MarkRead.MessageIDs, func(m MessageState) bool { return !m.Seen }), func(ids []string) mailactionsv1.Action {
			return mailactionsv1.Action{MarkUnread: &mailactionsv1.MarkUnread{MessageIDs: ids}}
		})
	case action.MarkUnread != nil:
		add(pick(action.MarkUnread.MessageIDs, func(m MessageState) bool { return m.Seen }), func(ids []string) mailactionsv1.Action {
			return mailactionsv1.Action{MarkRead: &mailactionsv1.MarkRead{MessageIDs: ids}}
		})
	case action.Flag != nil:
		add(pick(action.Flag.MessageIDs, func(m MessageState) bool { return !m.Flagged }), func(ids []string) mailactionsv1.Action {
			return mailactionsv1.Action{Unflag: &mailactionsv1.Unflag{MessageIDs: ids}}
		})
	case action.Unflag != nil:
		add(pick(action.Unflag.MessageIDs, func(m MessageState) bool { return m.Flagged }), func(ids []string) mailactionsv1.Action {
			return mailactionsv1.Action{Flag: &mailactionsv1.Flag{MessageIDs: ids}}
		})
	case action.LabelAdd != nil:
		label := action.LabelAdd.LabelID
		add(pick(action.LabelAdd.MessageIDs, func(m MessageState) bool { return !slices.Contains(m.LabelIDs, label) }), func(ids []string) mailactionsv1.Action {
			return mailactionsv1.Action{LabelRemove: &mailactionsv1.LabelRemove{MessageIDs: ids, LabelID: label}}
		})
	case action.LabelRemove != nil:
		label := action.LabelRemove.LabelID
		add(pick(action.LabelRemove.MessageIDs, func(m MessageState) bool { return slices.Contains(m.LabelIDs, label) }), func(ids []string) mailactionsv1.Action {
			return mailactionsv1.Action{LabelAdd: &mailactionsv1.LabelAdd{MessageIDs: ids, LabelID: label}}
		})
	case action.Archive != nil:
		err = moveBack(action.Archive.MessageIDs, before.Roles.Archive)
	case action.Unarchive != nil:
		err = moveBack(action.Unarchive.MessageIDs, before.Roles.Inbox)
	case action.Move != nil:
		err = moveBack(action.Move.MessageIDs, action.Move.Destination)
	case action.Trash != nil:
		err = moveBack(action.Trash.MessageIDs, before.Roles.Trash)
	case action.Spam != nil:
		err = moveBack(action.Spam.MessageIDs, before.Roles.Junk)
	case action.NotSpam != nil:
		err = moveBack(action.NotSpam.MessageIDs, before.Roles.Inbox)
	}
	if err != nil {
		return Undo{}, err
	}
	if inverse == nil {
		inverse = []mailactionsv1.Action{}
	}
	expires := now.Add(time.Duration(entry.Undo.WindowSeconds) * time.Second).UTC()
	return Undo{Inverse: inverse, ExpiresAt: expires}, nil
}

// kindOf returns the action ID of the variant that is set.
func kindOf(a mailactionsv1.Action) (string, error) {
	switch {
	case a.MarkRead != nil:
		return mailactionsv1.MarkReadKind, nil
	case a.MarkUnread != nil:
		return mailactionsv1.MarkUnreadKind, nil
	case a.Flag != nil:
		return mailactionsv1.FlagKind, nil
	case a.Unflag != nil:
		return mailactionsv1.UnflagKind, nil
	case a.Archive != nil:
		return mailactionsv1.ArchiveKind, nil
	case a.Unarchive != nil:
		return mailactionsv1.UnarchiveKind, nil
	case a.Move != nil:
		return mailactionsv1.MoveKind, nil
	case a.Trash != nil:
		return mailactionsv1.TrashKind, nil
	case a.Spam != nil:
		return mailactionsv1.SpamKind, nil
	case a.NotSpam != nil:
		return mailactionsv1.NotSpamKind, nil
	case a.LabelAdd != nil:
		return mailactionsv1.LabelAddKind, nil
	case a.LabelRemove != nil:
		return mailactionsv1.LabelRemoveKind, nil
	}
	return "", errors.New("mail action: no variant set")
}
