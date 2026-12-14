package provider

import (
	"context"
	"strconv"
	"strings"

	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
)

// MailboxUnseen is a mailbox's server count of unseen messages (IMAP STATUS UNSEEN) in its UIDVALIDITY: what a
// device that holds only the mailbox's newest mail shows as the folder's unread number (the scroll-past-window
// design, decision 11).
type MailboxUnseen struct {
	UIDValidity uint32
	Unseen      uint32
}

// MailboxUnseenReader is implemented by provider sessions that can read a mailbox's unseen count without opening it.
type MailboxUnseenReader interface {
	// MailboxUnseen is one STATUS (UIDVALIDITY UNSEEN) of the mailbox. A runtime without it answers TagUnsupported.
	MailboxUnseen(ctx context.Context, mailbox MailboxRef) (MailboxUnseen, error)
}

func (s *session) MailboxUnseen(ctx context.Context, mailbox MailboxRef) (MailboxUnseen, error) {
	if err := s.validateMailbox(mailbox); err != nil {
		return MailboxUnseen{}, err
	}
	return withSessionRuntime(s, ctx, func(runtime sessionRuntime) (MailboxUnseen, error) {
		reader, ok := runtime.(MailboxUnseenReader)
		if !ok {
			return MailboxUnseen{}, NewError(TagUnsupported, RetryNever, 0, nil)
		}
		return reader.MailboxUnseen(ctx, mailbox)
	})
}

var _ MailboxUnseenReader = (*session)(nil)

func (r *liveRuntime) MailboxUnseen(ctx context.Context, mailbox MailboxRef) (MailboxUnseen, error) {
	var status MailboxUnseen
	err := r.imap(ctx, func(c *imapwire.Client) error {
		lines, err := c.Command(ctx, "STATUS "+imapwire.Quote(mailbox.Provider.ID)+" (UIDVALIDITY UNSEEN)")
		if err != nil {
			return err
		}
		var ok bool
		if status, ok = parseStatusUnseen(lines); !ok {
			return NewError(TagProtocol, RetryNever, 0, nil)
		}
		return nil
	})
	return status, err
}

// parseStatusUnseen reads "* STATUS <mailbox> (UIDVALIDITY n UNSEEN m)" (RFC 3501 section 7.2.4, in any order and
// case); false without both, or with a UIDVALIDITY of 0. The attribute list is the line's last parenthesis: a
// mailbox name may hold one too.
func parseStatusUnseen(lines []string) (MailboxUnseen, bool) {
	for _, line := range lines {
		if len(line) < 9 || !strings.EqualFold(line[:9], "* STATUS ") {
			continue
		}
		open, end := strings.LastIndex(line, "("), strings.LastIndex(line, ")")
		if open < 0 || end < open {
			continue
		}
		fields := strings.Fields(line[open+1 : end])
		var status MailboxUnseen
		validity, unseen := false, false
		for index := 0; index+1 < len(fields); index += 2 {
			value, err := strconv.ParseUint(fields[index+1], 10, 32)
			if err != nil {
				continue
			}
			switch strings.ToUpper(fields[index]) {
			case "UIDVALIDITY":
				status.UIDValidity, validity = uint32(value), value > 0
			case "UNSEEN":
				status.Unseen, unseen = uint32(value), true
			}
		}
		if validity && unseen {
			return status, true
		}
	}
	return MailboxUnseen{}, false
}
