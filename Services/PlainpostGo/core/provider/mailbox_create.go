package provider

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
)

// MailboxCreator is implemented by provider sessions that can create a mailbox (snooze's
// Plainpost/Snoozed). Callers hold the mailbox's mutation lane.
type MailboxCreator interface {
	// CreateMailbox creates the mailbox named by segments, joined by the server's hierarchy
	// delimiter, or finds it already there, and returns its provider ID (the LIST name).
	// A provider that won't create it answers a TagPermission, RetryNever error.
	CreateMailbox(ctx context.Context, segments []string) (string, error)
}

type imapCommander interface {
	Command(ctx context.Context, command string) ([]string, error)
}

func (r *liveRuntime) CreateMailbox(ctx context.Context, segments []string) (string, error) {
	var name string
	err := r.imap(ctx, func(c *imapwire.Client) error {
		var err error
		// Gmail labels have no INBOX-rooted namespace to fall back under.
		name, err = ensureIMAPMailbox(ctx, c, segments, r.s.config.Provider != ProviderGmail)
		return err
	})
	return name, err
}

// imapUnsafeSegmentCharacters are never part of a segment: line breaks and NUL, the common
// hierarchy delimiters, the quoted-string specials, the LIST wildcards and "&", which starts
// a modified UTF-7 sequence (RFC 3501 §5.1.3). Bytes from 0x80 up are refused too: this
// code sends names as plain ASCII, never encoded.
const imapUnsafeSegmentCharacters = "\r\n\x00/.\\\"*%&"

func safeIMAPSegment(segment string) bool {
	if segment == "" || strings.ContainsAny(segment, imapUnsafeSegmentCharacters) {
		return false
	}
	for index := 0; index < len(segment); index++ {
		if segment[index] >= 0x80 || segment[index] < 0x20 || segment[index] == 0x7f {
			return false
		}
	}
	return true
}

// imapRetryableCreateCodes are CREATE refusals that may pass (RFC 5530): the server is busy,
// the name is in use for now, or a limit was reached. They are retried, never a refusal.
var imapRetryableCreateCodes = map[string]bool{"UNAVAILABLE": true, "INUSE": true, "LIMIT": true}

// ensureIMAPMailbox finds or creates the mailbox at the top level, then (inboxFallback)
// under INBOX for servers whose personal namespace is INBOX-rooted (Dovecot or Courier with
// an "INBOX." prefix). It looks for every candidate before creating any, so a folder an earlier run
// made under INBOX is reused, and it never renames or deletes a mailbox. It trusts only
// LIST: a CREATE that answers NO because the folder already exists still succeeds.
func ensureIMAPMailbox(ctx context.Context, c imapCommander, segments []string, inboxFallback bool) (string, error) {
	if len(segments) == 0 {
		return "", NewError(TagInvalid, RetryNever, 0, nil)
	}
	for _, segment := range segments {
		if !safeIMAPSegment(segment) {
			return "", NewError(TagInvalid, RetryNever, 0, nil)
		}
	}
	lines, err := c.Command(ctx, `LIST "" ""`)
	if err != nil {
		return "", err
	}
	delimiter, ok := listDelimiter(lines)
	if !ok {
		return "", NewError(TagProtocol, RetryNever, 0, nil)
	}
	var candidates []string
	if delimiter == "" {
		candidates = []string{strings.Join(segments, "-")}
	} else {
		for _, segment := range segments {
			if strings.Contains(segment, delimiter) {
				return "", NewError(TagInvalid, RetryNever, 0, nil)
			}
		}
		joined := strings.Join(segments, delimiter)
		candidates = []string{joined}
		if inboxFallback {
			candidates = append(candidates, "INBOX"+delimiter+joined)
		}
	}
	for _, name := range candidates {
		if found, err := imapMailboxLookup(ctx, c, name); err != nil || found != "" {
			return found, err
		}
	}
	for _, name := range candidates {
		if _, err := c.Command(ctx, "CREATE "+imapwire.Quote(name)); err != nil {
			if imapTransportFailure(ctx, err) {
				// The CREATE may or may not have run; the next attempt finds it by LIST.
				return "", err
			}
			if imapRetryableCreateCodes[imapwire.ResponseCode(err)] {
				return "", NewError(TagUnavailable, RetrySafe, 0, nil)
			}
		}
		found, err := imapMailboxLookup(ctx, c, name)
		if err != nil {
			return "", err
		}
		if found != "" {
			subscribeIMAPMailbox(ctx, c, found)
			return found, nil
		}
	}
	return "", NewError(TagPermission, RetryNever, 0, nil)
}

// subscribeIMAPMailbox subscribes to a mailbox this call created, so a mail client that shows
// only subscribed folders shows it too. It is best-effort: the folder works unsubscribed, so a
// refusal or a lost connection is logged and ignored (the next command finds the connection).
func subscribeIMAPMailbox(ctx context.Context, c imapCommander, name string) {
	if _, err := c.Command(ctx, "SUBSCRIBE "+imapwire.Quote(name)); err != nil {
		slog.Warn("node provider mailbox subscribe", "error_class", "subscribe_failed")
	}
}

// imapTransportFailure separates a lost or unusable connection from a server's refusal
// (a tagged NO or BAD), which is only a reason to check LIST and try the next candidate.
func imapTransportFailure(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, imapwire.ErrUnavailable) || errors.Is(err, imapwire.ErrTLS) ||
		errors.Is(err, imapwire.ErrAuthentication) || errors.Is(err, imapwire.ErrResourceLimit) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// listDelimiter reads the hierarchy delimiter from `LIST "" ""`; "" means a flat namespace.
// A server that names no delimiter at all is answered with ok == false rather than a guess.
func listDelimiter(lines []string) (string, bool) {
	for _, line := range lines {
		rest, ok := strings.CutPrefix(line, "* LIST (")
		if !ok {
			continue
		}
		end := strings.IndexByte(rest, ')')
		if end < 0 {
			continue
		}
		rest = strings.TrimSpace(rest[end+1:])
		if len(rest) >= 3 && strings.EqualFold(rest[:3], "NIL") {
			return "", true
		}
		if delimiter, _, ok := parseIMAPQuoted(rest); ok && len(delimiter) == 1 {
			return delimiter, true
		}
	}
	return "", false
}

// imapMailboxLookup returns the server's name for a selectable mailbox called name, or ""
// when there is none. INBOX is case-insensitive (RFC 3501 §5.1), so a leading INBOX
// component matches in any case and the server's spelling is returned.
func imapMailboxLookup(ctx context.Context, c imapCommander, name string) (string, error) {
	lines, err := c.Command(ctx, `LIST "" `+imapwire.Quote(name))
	if err != nil {
		return "", err
	}
	for _, line := range lines {
		if row, ok := parseList(line); ok && row.Selectable && sameIMAPMailboxName(row.ID, name) {
			return row.ID, nil
		}
	}
	return "", nil
}

func sameIMAPMailboxName(listed, wanted string) bool {
	if listed == wanted {
		return true
	}
	const inbox = "INBOX"
	return len(listed) > len(inbox) && len(wanted) > len(inbox) &&
		strings.EqualFold(listed[:len(inbox)], inbox) && strings.EqualFold(wanted[:len(inbox)], inbox) &&
		listed[len(inbox):] == wanted[len(inbox):]
}
