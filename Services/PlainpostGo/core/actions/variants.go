package actions

import (
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// kindOf is the action ID of the variant that is set ("" for none).
func kindOf(a mailactionsv1.Action) string {
	switch {
	case a.MarkRead != nil:
		return mailactionsv1.MarkReadKind
	case a.MarkUnread != nil:
		return mailactionsv1.MarkUnreadKind
	case a.Flag != nil:
		return mailactionsv1.FlagKind
	case a.Unflag != nil:
		return mailactionsv1.UnflagKind
	case a.Archive != nil:
		return mailactionsv1.ArchiveKind
	case a.Unarchive != nil:
		return mailactionsv1.UnarchiveKind
	case a.Move != nil:
		return mailactionsv1.MoveKind
	case a.Trash != nil:
		return mailactionsv1.TrashKind
	case a.Spam != nil:
		return mailactionsv1.SpamKind
	case a.NotSpam != nil:
		return mailactionsv1.NotSpamKind
	case a.LabelAdd != nil:
		return mailactionsv1.LabelAddKind
	case a.LabelRemove != nil:
		return mailactionsv1.LabelRemoveKind
	}
	return ""
}

// messageIDs are the action's targets, in its order.
func messageIDs(a mailactionsv1.Action) []string {
	switch {
	case a.MarkRead != nil:
		return a.MarkRead.MessageIDs
	case a.MarkUnread != nil:
		return a.MarkUnread.MessageIDs
	case a.Flag != nil:
		return a.Flag.MessageIDs
	case a.Unflag != nil:
		return a.Unflag.MessageIDs
	case a.Archive != nil:
		return a.Archive.MessageIDs
	case a.Unarchive != nil:
		return a.Unarchive.MessageIDs
	case a.Move != nil:
		return a.Move.MessageIDs
	case a.Trash != nil:
		return a.Trash.MessageIDs
	case a.Spam != nil:
		return a.Spam.MessageIDs
	case a.NotSpam != nil:
		return a.NotSpam.MessageIDs
	case a.LabelAdd != nil:
		return a.LabelAdd.MessageIDs
	case a.LabelRemove != nil:
		return a.LabelRemove.MessageIDs
	}
	return nil
}

// withMessageIDs is a copy of the action that targets ids instead (a narrowed selection, one account's share).
func withMessageIDs(a mailactionsv1.Action, ids []string) mailactionsv1.Action {
	ids = append([]string(nil), ids...)
	switch {
	case a.MarkRead != nil:
		v := *a.MarkRead
		v.MessageIDs = ids
		return mailactionsv1.Action{MarkRead: &v}
	case a.MarkUnread != nil:
		v := *a.MarkUnread
		v.MessageIDs = ids
		return mailactionsv1.Action{MarkUnread: &v}
	case a.Flag != nil:
		v := *a.Flag
		v.MessageIDs = ids
		return mailactionsv1.Action{Flag: &v}
	case a.Unflag != nil:
		v := *a.Unflag
		v.MessageIDs = ids
		return mailactionsv1.Action{Unflag: &v}
	case a.Archive != nil:
		v := *a.Archive
		v.MessageIDs = ids
		return mailactionsv1.Action{Archive: &v}
	case a.Unarchive != nil:
		v := *a.Unarchive
		v.MessageIDs = ids
		return mailactionsv1.Action{Unarchive: &v}
	case a.Move != nil:
		v := *a.Move
		v.MessageIDs = ids
		return mailactionsv1.Action{Move: &v}
	case a.Trash != nil:
		v := *a.Trash
		v.MessageIDs = ids
		return mailactionsv1.Action{Trash: &v}
	case a.Spam != nil:
		v := *a.Spam
		v.MessageIDs = ids
		return mailactionsv1.Action{Spam: &v}
	case a.NotSpam != nil:
		v := *a.NotSpam
		v.MessageIDs = ids
		return mailactionsv1.Action{NotSpam: &v}
	case a.LabelAdd != nil:
		v := *a.LabelAdd
		v.MessageIDs = ids
		return mailactionsv1.Action{LabelAdd: &v}
	case a.LabelRemove != nil:
		v := *a.LabelRemove
		v.MessageIDs = ids
		return mailactionsv1.Action{LabelRemove: &v}
	}
	return a
}

// intentKind is the mail intent router's kind for a placement, star or read action, and whether the action is one
// (labels aren't: they are a store write).
func intentKind(a mailactionsv1.Action) (sqlite.MailIntentKind, bool) {
	switch {
	case a.MarkRead != nil:
		return sqlite.MailIntentMarkRead, true
	case a.MarkUnread != nil:
		return sqlite.MailIntentMarkUnread, true
	case a.Flag != nil:
		return sqlite.MailIntentFlag, true
	case a.Unflag != nil:
		return sqlite.MailIntentUnflag, true
	case a.Archive != nil:
		return sqlite.MailIntentArchive, true
	case a.Trash != nil:
		return sqlite.MailIntentDelete, true
	case a.Unarchive != nil, a.Move != nil, a.Spam != nil, a.NotSpam != nil:
		return sqlite.MailIntentMove, true
	}
	return "", false
}
