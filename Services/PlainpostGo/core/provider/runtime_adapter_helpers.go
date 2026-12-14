package provider

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
)

func imapError(err error) error {
	var providerErr *ProviderError
	if errors.As(err, &providerErr) {
		return providerErr
	}
	switch {
	case errors.Is(err, imapwire.ErrPreconditionFailed):
		return NewError(TagConflict, RetryReconcileFirst, 0, nil)
	case transientIMAPResponse(err):
		return NewError(TagUnavailable, RetrySafe, 0, nil)
	case errors.Is(err, imapwire.ErrAuthentication):
		return NewError(TagAuthentication, RetryNever, 0, nil)
	case errors.Is(err, imapwire.ErrUnsupported):
		return NewError(TagUnsupported, RetryNever, 0, nil)
	case errors.Is(err, imapwire.ErrResourceLimit):
		return NewError(TagResourceLimit, RetryNever, 0, nil)
	case errors.Is(err, imapwire.ErrMessageMissing):
		return NewError(TagNotFound, RetryNever, 0, nil)
	case errors.Is(err, imapwire.ErrCertificate):
		return NewError(TagTLS, RetryNever, 0, ErrCertificateRefused)
	case errors.Is(err, imapwire.ErrTLS):
		return NewError(TagTLS, RetryNever, 0, nil)
	case errors.Is(err, imapwire.ErrUnavailable):
		return NewError(TagUnavailable, RetrySafe, 0, nil).withDetail(networkDetail(err))
	default:
		return NewError(TagProtocol, RetryNever, 0, nil)
	}
}

// transientIMAPResponse reports a tagged NO whose RFC 5530 code says the
// server is busy, over a limit, in use or broken: the command did not run and
// may be retried.
func transientIMAPResponse(err error) bool {
	var failure *imapwire.TaggedFailure
	if !errors.As(err, &failure) || failure.Status == "BAD" {
		return false
	}
	switch failure.Code {
	case "UNAVAILABLE", "INUSE", "LIMIT", "SERVERBUG":
		return true
	}
	return false
}

// selectError classifies a failed SELECT by its response code. A mailbox
// that no longer exists ([NONEXISTENT], or a NO without a code, which is how
// many servers say it) is not found and retried, so the account's mailboxes are
// rediscovered instead of the account being blocked; a refused mailbox is
// permission; a BAD is a protocol failure.
func selectError(err error) error {
	var failure *imapwire.TaggedFailure
	if !errors.As(err, &failure) {
		return imapError(err)
	}
	if failure.Status == "BAD" {
		return NewError(TagProtocol, RetryNever, 0, nil)
	}
	switch failure.Code {
	case "", "NONEXISTENT", "TRYCREATE", "CANNOT":
		return NewError(TagNotFound, RetrySafe, 0, nil)
	case "NOPERM", "AUTHORIZATIONFAILED":
		return NewError(TagPermission, RetryNever, 0, nil)
	}
	return imapError(err)
}

// SMTPSubmissionOutcome is the provider runtime's single mapping from one SMTP
// wire submission (result and error) to the operation outcome. appendSent
// reports an accepted generic submission whose Sent copy the runtime must
// still APPEND; the returned outcome is then not final.
func SMTPSubmissionOutcome(kind ProviderKind, policy SentPolicy, result smtpwire.Result, err error) (outcome OperationOutcome, appendSent bool, mapped error) {
	if err != nil {
		return OperationOutcome{}, false, smtpError(err)
	}
	switch result {
	case smtpwire.Accepted:
		if kind == ProviderGmail {
			return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyProviderManaged}, false, nil
		}
		if policy == SentAppendRequired {
			return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyUnknown}, true, nil
		}
		if policy == SentProviderManaged {
			return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyProviderManaged}, false, nil
		}
		return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyNotApplicable}, false, nil
	case smtpwire.DeliveryUncertain:
		return OperationOutcome{State: OutcomeDeliveryUncertain, Code: CodeAcceptanceUnknown, SentCopy: SentCopyUnknown}, false, nil
	case smtpwire.Unsupported:
		return OperationOutcome{State: OutcomeRejected, Code: CodeUnsupported, SentCopy: SentCopyNotApplicable}, false, nil
	case smtpwire.TooLarge:
		return OperationOutcome{State: OutcomeRejected, Code: CodeMessageTooLarge, SentCopy: SentCopyNotApplicable}, false, nil
	default:
		return OperationOutcome{State: OutcomeRejected, Code: CodeProviderRejected, SentCopy: SentCopyNotApplicable}, false, nil
	}
}

func smtpError(err error) error {
	var providerErr *ProviderError
	if errors.As(err, &providerErr) {
		return providerErr
	}
	switch {
	case errors.Is(err, context.Canceled):
		// The wire wraps its context error in its failure facts; the cause kept
		// is the context error itself.
		return NewError(TagUnavailable, RetrySafe, 0, context.Canceled)
	case errors.Is(err, context.DeadlineExceeded):
		return NewError(TagUnavailable, RetrySafe, 0, context.DeadlineExceeded)
	case errors.Is(err, smtpwire.ErrAuthentication), errors.Is(err, smtpwire.ErrClientAuthDisabled):
		return NewError(TagAuthentication, RetryNever, 0, nil)
	case errors.Is(err, smtpwire.ErrCertificate):
		return NewError(TagTLS, RetryNever, 0, ErrCertificateRefused)
	case errors.Is(err, smtpwire.ErrTLS):
		return NewError(TagTLS, RetryNever, 0, nil)
	case errors.Is(err, smtpwire.ErrUnavailable):
		return NewError(TagUnavailable, RetrySafe, 0, nil).withDetail(networkDetail(err))
	case errors.Is(err, smtpwire.ErrResourceLimit):
		return NewError(TagResourceLimit, RetryNever, 0, nil)
	default:
		return NewError(TagProtocol, RetryNever, 0, nil)
	}
}

// appendUniqueSent resolves the unique special-use Sent mailbox before the
// one allowed post-acceptance APPEND. An unavailable final response remains a
// Sent-copy unknown, never an SMTP delivery ambiguity.
func (r *liveRuntime) appendUniqueSent(ctx context.Context, submission SubmitOperation) (OperationOutcome, error) {
	catalog, err := r.DiscoverMailboxes(ctx)
	if err != nil {
		return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyUnknown}, nil
	}
	var sent string
	for _, mailbox := range catalog.Mailboxes {
		if mailbox.SpecialUse == SpecialUseSent && mailbox.Selectable {
			if sent != "" {
				return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyMissing}, nil
			}
			sent = mailbox.ID
		}
	}
	if sent == "" {
		return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyMissing}, nil
	}
	observed, err := r.sentContainsMessageID(ctx, sent, submission.MessageID)
	if err != nil {
		// A failed observation is not evidence that a prior uncertain APPEND
		// was absent. Preserve SMTP acceptance, report Sent-copy uncertainty,
		// and require explicit reconciliation before any retry can append.
		return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyUnknown}, nil
	}
	if observed {
		return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyObserved}, nil
	}
	err = r.imap(ctx, func(c *imapwire.Client) error { return c.Append(ctx, sent, submission.Message) })
	if err == nil {
		return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyAppended}, nil
	}
	if strings.Contains(err.Error(), "unavailable") {
		// APPEND crossed the provider-restart boundary on the cached session.
		// Reopen once and search before deciding whether the uncertain command
		// took effect; only an absent copy permits the one reconciled APPEND.
		observed, observeErr := r.sentContainsMessageID(ctx, sent, submission.MessageID)
		if observeErr == nil {
			if observed {
				return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyObserved}, nil
			}
			retryErr := r.imap(ctx, func(c *imapwire.Client) error { return c.Append(ctx, sent, submission.Message) })
			if retryErr == nil {
				return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyAppended}, nil
			}
		}
		return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyUnknown}, nil
	}
	return OperationOutcome{State: OutcomeApplied, Code: CodeAccepted, SentCopy: SentCopyMissing}, nil
}

func (r *liveRuntime) sentContainsMessageID(ctx context.Context, mailbox, messageID string) (bool, error) {
	var lines []string
	err := r.imap(ctx, func(c *imapwire.Client) error {
		if _, err := c.Command(ctx, "SELECT "+imapwire.Quote(mailbox)); err != nil {
			return err
		}
		var err error
		lines, err = c.Command(ctx, "UID SEARCH HEADER Message-ID "+imapwire.Quote(messageID))
		return err
	})
	if err != nil {
		return false, err
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "* SEARCH ") && strings.TrimSpace(strings.TrimPrefix(line, "* SEARCH ")) != "" {
			return true, nil
		}
	}
	return false, nil
}

func parseUIDValidity(lines []string) uint32 {
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) >= 3 && strings.EqualFold(fields[1], "OK") && strings.Contains(line, "UIDVALIDITY") {
			for _, value := range fields {
				if n, err := strconv.ParseUint(strings.Trim(value, "[]"), 10, 32); err == nil && n > 0 {
					return uint32(n)
				}
			}
		}
	}
	return 0
}

// parseIMAPQuoted reads one quoted string from the start of value and returns
// its unescaped content and the remainder after the closing quote.
func parseIMAPQuoted(value string) (string, string, bool) {
	if !strings.HasPrefix(value, `"`) {
		return "", "", false
	}
	var unquoted strings.Builder
	for index := 1; index < len(value); index++ {
		switch character := value[index]; character {
		case '"':
			return unquoted.String(), value[index+1:], true
		case '\\':
			index++
			if index == len(value) || value[index] != '"' && value[index] != '\\' {
				return "", "", false
			}
			unquoted.WriteByte(value[index])
		default:
			unquoted.WriteByte(character)
		}
	}
	return "", "", false
}
func imapFlags(flags []MessageFlag) string {
	out := make([]string, 0, len(flags))
	for _, flag := range flags {
		switch flag {
		case FlagSeen:
			out = append(out, "\\Seen")
		case FlagAnswered:
			out = append(out, "\\Answered")
		case FlagFlagged:
			out = append(out, "\\Flagged")
		case FlagDraft:
			out = append(out, "\\Draft")
		case FlagDeleted:
			out = append(out, "\\Deleted")
		}
	}
	return strings.Join(out, " ")
}

func imapFlagAtoms(flags []MessageFlag) []string {
	value := imapFlags(flags)
	if value == "" {
		return nil
	}
	return strings.Fields(value)
}
func imapLabels(labels []ProviderLabel) string {
	out := make([]string, 0, len(labels))
	for _, label := range labels {
		out = append(out, imapwire.Quote(label.ID))
	}
	return strings.Join(out, " ")
}
func isContextUnavailable(err error) bool { return strings.Contains(fmt.Sprint(err), "unavailable") }

// nodeSMTPSecurity is the wire security of a session endpoint: implicit TLS
// or STARTTLS, nothing else. Every Node path checks the endpoint is one of the
// two first; anything else maps to STARTTLS, which never sends in the clear.
// It never yields smtpwire.SecurityOnThisMac: loopback plaintext is only for
// the apps' stateless SubmitSMTP request.
func nodeSMTPSecurity(security TransportSecurity) smtpwire.Security {
	if security == TransportImplicitTLS {
		return smtpwire.SecurityImplicitTLS
	}
	return smtpwire.SecuritySTARTTLS
}
