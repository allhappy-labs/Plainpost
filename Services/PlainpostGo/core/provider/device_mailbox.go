package provider

import (
	"bytes"
	"context"
	"errors"
	netmail "net/mail"
	"net/textproto"
	"slices"
	"sort"
	"strconv"
	"strings"

	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
)

// DeviceMailboxOps are the two IMAP steps the apps' Direct mailbox actions take that the shared Operation
// vocabulary doesn't name (phase 4, P4-d2; core/engine/device). The Sync Node never calls them, and nothing else
// in this package changes behaviour for them.
type DeviceMailboxOps interface {
	// MailboxUIDValidity is a mailbox's current UIDVALIDITY (EXAMINE, read-only), so a move can bind a
	// destination the sync hasn't selected yet (Trash, Junk).
	MailboxUIDValidity(ctx context.Context, mailboxID string) (uint32, error)
	// EraseMessages permanently removes ref and its duplicate copies from ref's mailbox: UID STORE +FLAGS.SILENT
	// (\Deleted) then UID EXPUNGE of exactly those UIDs (the apps' IMAPClient.delete, Delete Permanently in
	// Trash). A server without UIDPLUS answers TagUnsupported before anything changes.
	EraseMessages(ctx context.Context, ref ProviderMessageRef, duplicates []string) error
}

var _ DeviceMailboxOps = (*session)(nil)

// MessageFinder finds a message in a mailbox by its Message-ID (EXAMINE, read-only, then UID SEARCH HEADER
// Message-ID): the mailbox's UIDVALIDITY and the UIDs that carry it, ascending. It is the router's verification read
// of a Direct account's change (client-runtime design §2.3).
type MessageFinder interface {
	FindMessage(ctx context.Context, mailboxID, messageID string) (uidValidity uint32, uids []string, err error)
}

var _ MessageFinder = (*session)(nil)

func (s *session) FindMessage(ctx context.Context, mailboxID, messageID string) (uint32, []string, error) {
	if !bounded(mailboxID, maxIdentifierBytes, true) || messageID == "" || len(messageID) > 998 {
		return 0, nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	type found struct {
		validity uint32
		uids     []string
	}
	answer, err := withSessionRuntime(s, ctx, func(runtime sessionRuntime) (found, error) {
		finder, ok := runtime.(MessageFinder)
		if !ok {
			return found{}, NewError(TagUnsupported, RetryNever, 0, nil)
		}
		validity, uids, err := finder.FindMessage(ctx, mailboxID, messageID)
		return found{validity, uids}, err
	})
	return answer.validity, answer.uids, err
}

// HeaderFinder finds a mailbox's messages by Message-ID, as MessageFinder, and reads one more header field of each
// (UID FETCH BODY.PEEK[HEADER.FIELDS (MESSAGE-ID field)]): a Direct draft save reads its server copies'
// X-Plainpost-Draft-Revision this way (Protocol/draft-sync-v1). A message whose own Message-ID isn't messageID (UID
// SEARCH HEADER matches substrings) is left out; at most maxFoundHeaders of the highest UIDs are read. also are UIDs
// to read as well, whatever the search found (a copy the caller recorded: a server whose search index lags still
// finds it); one the mailbox no longer has is left out.
type HeaderFinder interface {
	FindMessageHeader(ctx context.Context, mailboxID, messageID, field string, also []string) (uidValidity uint32, found []FoundHeader, err error)
}

// FoundHeader is one message HeaderFinder found: its UID and the field's first value (Present false without one).
type FoundHeader struct {
	UID     string
	Value   string
	Present bool
}

const (
	maxFoundHeaders     = 32
	maxFoundHeaderBytes = 4096
)

var _ HeaderFinder = (*session)(nil)

func (s *session) FindMessageHeader(ctx context.Context, mailboxID, messageID, field string, also []string) (uint32, []FoundHeader, error) {
	if !bounded(mailboxID, maxIdentifierBytes, true) || messageID == "" || len(messageID) > 998 || !headerFieldName(field) || len(also) > maxFoundHeaders {
		return 0, nil, NewError(TagInvalid, RetryNever, 0, nil)
	}
	for _, uid := range also {
		if n, err := strconv.ParseUint(uid, 10, 32); err != nil || n == 0 || strconv.FormatUint(n, 10) != uid {
			return 0, nil, NewError(TagInvalid, RetryNever, 0, nil)
		}
	}
	type answer struct {
		validity uint32
		found    []FoundHeader
	}
	got, err := withSessionRuntime(s, ctx, func(runtime sessionRuntime) (answer, error) {
		finder, ok := runtime.(HeaderFinder)
		if !ok {
			return answer{}, NewError(TagUnsupported, RetryNever, 0, nil)
		}
		validity, found, err := finder.FindMessageHeader(ctx, mailboxID, messageID, field, also)
		return answer{validity, found}, err
	})
	return got.validity, got.found, err
}

// headerFieldName: an RFC 5322 field name (printable ASCII but colon), at most 64 bytes.
func headerFieldName(field string) bool {
	if field == "" || len(field) > 64 {
		return false
	}
	for i := 0; i < len(field); i++ {
		if field[i] <= ' ' || field[i] > '~' || field[i] == ':' || field[i] == '(' || field[i] == ')' || field[i] == '"' || field[i] == '\\' {
			return false
		}
	}
	return true
}

func (s *session) MailboxUIDValidity(ctx context.Context, mailboxID string) (uint32, error) {
	if !bounded(mailboxID, maxIdentifierBytes, true) {
		return 0, NewError(TagInvalid, RetryNever, 0, nil)
	}
	return withSessionRuntime(s, ctx, func(runtime sessionRuntime) (uint32, error) {
		ops, ok := runtime.(DeviceMailboxOps)
		if !ok {
			return 0, NewError(TagUnsupported, RetryNever, 0, nil)
		}
		return ops.MailboxUIDValidity(ctx, mailboxID)
	})
}

func (s *session) EraseMessages(ctx context.Context, ref ProviderMessageRef, duplicates []string) error {
	if !validProviderMessageRef(ref) || !validDuplicates(ref, duplicates) || ref.Mailbox.Validate() != nil {
		return NewError(TagInvalid, RetryNever, 0, nil)
	}
	_, err := withSessionRuntime(s, ctx, func(runtime sessionRuntime) (struct{}, error) {
		ops, ok := runtime.(DeviceMailboxOps)
		if !ok {
			return struct{}{}, NewError(TagUnsupported, RetryNever, 0, nil)
		}
		return struct{}{}, ops.EraseMessages(ctx, ref, duplicates)
	})
	return err
}

func (r *liveRuntime) MailboxUIDValidity(ctx context.Context, mailboxID string) (uint32, error) {
	var validity uint32
	err := r.imap(ctx, func(c *imapwire.Client) error {
		lines, err := c.Command(ctx, "EXAMINE "+imapwire.Quote(mailboxID))
		if err != nil {
			// As every other SELECT: a folder the server no longer has is not found, not a failed connection.
			return selectError(err)
		}
		validity = parseUIDValidity(lines)
		if validity == 0 {
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		return nil
	})
	return validity, err
}

func (r *liveRuntime) FindMessage(ctx context.Context, mailboxID, messageID string) (uint32, []string, error) {
	var validity uint32
	var uids []string
	err := r.imap(ctx, func(c *imapwire.Client) error {
		var err error
		validity, uids, err = examineAndFind(ctx, c, mailboxID, messageID)
		return err
	})
	return validity, uids, err
}

// examineAndFind is FindMessage on one connection: EXAMINE, then UID SEARCH HEADER Message-ID.
func examineAndFind(ctx context.Context, c *imapwire.Client, mailboxID, messageID string) (uint32, []string, error) {
	lines, err := c.Command(ctx, "EXAMINE "+imapwire.Quote(mailboxID))
	if err != nil {
		// As every other SELECT: a folder the server no longer has is not found, not a failed connection.
		return 0, nil, selectError(err)
	}
	validity := parseUIDValidity(lines)
	if validity == 0 {
		return 0, nil, NewError(TagProtocol, RetryNever, 0, nil)
	}
	lines, err = c.Command(ctx, "UID SEARCH HEADER Message-ID "+imapwire.Quote(messageID))
	if err != nil {
		return 0, nil, err
	}
	var uids []string
	for _, line := range lines {
		if !strings.HasPrefix(line, "* SEARCH") {
			continue
		}
		for _, field := range strings.Fields(strings.TrimPrefix(line, "* SEARCH")) {
			if uid, err := strconv.ParseUint(field, 10, 32); err == nil && uid > 0 {
				uids = append(uids, strconv.FormatUint(uid, 10))
			}
		}
	}
	return validity, uids, nil
}

func (r *liveRuntime) FindMessageHeader(ctx context.Context, mailboxID, messageID, field string, also []string) (uint32, []FoundHeader, error) {
	var validity uint32
	var found []FoundHeader
	err := r.imap(ctx, func(c *imapwire.Client) error {
		var uids []string
		var err error
		validity, uids, err = examineAndFind(ctx, c, mailboxID, messageID)
		if err != nil {
			return err
		}
		sort.Slice(uids, func(i, j int) bool { return uidLess(uids[i], uids[j]) })
		if len(uids) > maxFoundHeaders-len(also) {
			uids = uids[len(uids)-(maxFoundHeaders-len(also)):]
		}
		for _, uid := range also {
			if !slices.Contains(uids, uid) {
				uids = append(uids, uid)
			}
		}
		sort.Slice(uids, func(i, j int) bool { return uidLess(uids[i], uids[j]) })
		for _, uid := range uids {
			fields, err := syncFetchLiteral(c, ctx, "UID FETCH "+uid+" (BODY.PEEK[HEADER.FIELDS (MESSAGE-ID "+field+")])", maxFoundHeaderBytes)
			if errors.Is(err, imapwire.ErrMessageMissing) {
				// Gone since the search (or a recorded copy gone already).
				continue
			}
			if err != nil {
				return err
			}
			parsed, err := netmail.ReadMessage(bytes.NewReader(append(bytes.TrimRight(fields, "\r\n"), "\r\n\r\n"...)))
			if err != nil || !strings.EqualFold(strings.TrimSpace(parsed.Header.Get("Message-ID")), messageID) {
				continue
			}
			values := parsed.Header[textproto.CanonicalMIMEHeaderKey(field)]
			header := FoundHeader{UID: uid}
			if len(values) > 0 {
				header.Value, header.Present = values[0], true
			}
			found = append(found, header)
		}
		return nil
	})
	return validity, found, err
}

func (r *liveRuntime) EraseMessages(ctx context.Context, ref ProviderMessageRef, duplicates []string) error {
	return r.imap(ctx, func(c *imapwire.Client) error {
		if !c.Capabilities().UIDPlus {
			return NewError(TagUnsupported, RetryNever, 0, nil)
		}
		if err := selectMutationMailbox(ctx, c, ref.Mailbox); err != nil {
			return err
		}
		set := copiesUIDSet(ref, duplicates)
		if _, err := c.Command(ctx, "UID STORE "+set+" +FLAGS.SILENT (\\Deleted)"); err != nil {
			return err
		}
		_, err := c.Command(ctx, "UID EXPUNGE "+set)
		return err
	})
}

func uidLess(a, b string) bool {
	x, _ := strconv.ParseUint(a, 10, 32)
	y, _ := strconv.ParseUint(b, 10, 32)
	return x < y
}
