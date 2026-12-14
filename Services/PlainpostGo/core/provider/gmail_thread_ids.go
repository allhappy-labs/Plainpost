package provider

import (
	"context"
	"slices"
	"strconv"
	"strings"

	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
)

// MaxGmailThreadIDBatch bounds the UIDs one FetchGmailThreadIDs reads (one UID FETCH command line).
const MaxGmailThreadIDBatch = 1000

// GmailThreadIDFetcher reads Gmail's thread IDs of cached messages: the device's X-GM-THRID backfill (Spec A phase 5,
// decision 10) for rows it stored before it read X-GM-THRID. A Gmail session has it.
type GmailThreadIDFetcher interface {
	// FetchGmailThreadIDs is one EXAMINE of mailbox and one UID FETCH (UID X-GM-THRID) of uids (ascending, at most
	// MaxGmailThreadIDBatch): the X-GM-THRID of each UID the server still has. A mailbox whose UIDVALIDITY isn't
	// mailbox.ExpectedUIDValidity (when set) answers TagConflict; one that is gone, TagNotFound.
	FetchGmailThreadIDs(ctx context.Context, mailbox MailboxRef, uids []uint32) (map[uint32]string, error)
}

// FetchGmailThreadIDs is GmailThreadIDFetcher's read on the session's connection; a session of another provider
// answers TagUnsupported.
func (s *session) FetchGmailThreadIDs(ctx context.Context, mailbox MailboxRef, uids []uint32) (map[uint32]string, error) {
	if s.config.Provider != ProviderGmail {
		return nil, NewError(TagUnsupported, RetryNever, 0, nil)
	}
	if len(uids) > MaxGmailThreadIDBatch || mailbox.Provider.ID == "" || !slices.IsSorted(uids) {
		return nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	if len(uids) == 0 {
		return map[uint32]string{}, nil
	}
	return withSessionRuntime(s, ctx, func(runtime sessionRuntime) (map[uint32]string, error) {
		live, ok := runtime.(*liveRuntime)
		if !ok {
			return nil, NewError(TagUnsupported, RetryNever, 0, nil)
		}
		return live.fetchGmailThreadIDs(ctx, mailbox, uids)
	})
}

func (r *liveRuntime) fetchGmailThreadIDs(ctx context.Context, mailbox MailboxRef, uids []uint32) (map[uint32]string, error) {
	result := map[uint32]string{}
	err := r.imap(ctx, func(c *imapwire.Client) error {
		lines, err := c.Command(ctx, "EXAMINE "+imapwire.Quote(mailbox.Provider.ID))
		if err != nil {
			return selectError(err)
		}
		validity := parseUIDValidity(lines)
		if validity == 0 {
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		if mailbox.ExpectedUIDValidity != 0 && validity != mailbox.ExpectedUIDValidity {
			return NewError(TagConflict, RetrySafe, 0, nil)
		}
		lines, err = c.Command(ctx, "UID FETCH "+uidSet(uids)+" (UID X-GM-THRID)")
		if err != nil {
			return err
		}
		for _, line := range lines {
			attributes, isFetch, err := parseIMAPFetchResponse(line)
			if !isFetch {
				continue
			}
			if err != nil {
				return NewError(TagProtocol, RetryNever, 0, nil)
			}
			uid, uidOK := attributes["UID"]
			thread, threadOK := attributes["X-GM-THRID"]
			if !uidOK || !threadOK {
				continue // an unsolicited FETCH (a flag change) carries neither
			}
			if uid.isList || thread.isList || !canonicalSyncUID(uid.scalar) || !canonicalProviderDecimal(thread.scalar) {
				return NewError(TagProtocol, RetryNever, 0, nil)
			}
			value, _ := strconv.ParseUint(uid.scalar, 10, 32)
			if _, asked := slices.BinarySearch(uids, uint32(value)); asked {
				result[uint32(value)] = thread.scalar
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// uidSet is ascending UIDs as an IMAP sequence set, runs as ranges: "1:3,7,9:10".
func uidSet(uids []uint32) string {
	var b strings.Builder
	for index := 0; index < len(uids); {
		end := index
		for end+1 < len(uids) && uids[end+1] == uids[end]+1 {
			end++
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatUint(uint64(uids[index]), 10))
		if end > index {
			b.WriteByte(':')
			b.WriteString(strconv.FormatUint(uint64(uids[end]), 10))
		}
		index = end + 1
	}
	return b.String()
}
