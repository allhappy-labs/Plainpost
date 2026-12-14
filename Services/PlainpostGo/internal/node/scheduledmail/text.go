package scheduledmail

import (
	"errors"
	"fmt"
	netmail "net/mail"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
)

// recipientLabel names who a message went to in a push: the first recipient's first name
// (or address) and how many others. Never empty (Event.Sender is required).
func recipientLabel(to []mail.Address) string {
	if len(to) == 0 {
		return "your recipients"
	}
	first := strings.TrimSpace(to[0].DisplayName)
	if fields := strings.Fields(first); len(fields) > 0 {
		first = fields[0]
	} else {
		first = to[0].Mailbox
	}
	if strings.TrimSpace(first) == "" {
		first = "your recipients"
	}
	switch len(to) {
	case 1:
		return first
	case 2:
		return first + " and 1 other"
	default:
		return fmt.Sprintf("%s and %d others", first, len(to)-1)
	}
}

// payloadRecipients reads the scheduled_send payload's display recipients ("Ada <a@x>"),
// used for a push when the draft itself is already gone.
func payloadRecipients(to []string) []mail.Address {
	addresses := make([]mail.Address, 0, len(to))
	for _, value := range to {
		if parsed, err := netmail.ParseAddress(value); err == nil {
			addresses = append(addresses, mail.Address{DisplayName: parsed.Name, Mailbox: parsed.Address})
		} else {
			addresses = append(addresses, mail.Address{Mailbox: value})
		}
	}
	return addresses
}

// lateText is how late a send ran: minutes under an hour, hours under two days, else days.
func lateText(late time.Duration) string {
	switch {
	case late < time.Hour:
		minutes := int(late.Round(time.Minute) / time.Minute)
		if minutes < 1 {
			minutes = 1
		}
		return fmt.Sprintf("%d min", minutes)
	case late < 48*time.Hour:
		return fmt.Sprintf("%d h", int(late.Round(time.Hour)/time.Hour))
	default:
		return fmt.Sprintf("%d days", int(late.Round(24*time.Hour)/(24*time.Hour)))
	}
}

func sentPreview(to []mail.Address, late time.Duration) string {
	if late > 0 {
		return "Sent " + lateText(late) + " late to " + recipientLabel(to)
	}
	return "Sent to " + recipientLabel(to)
}

func subjectLine(subject string) string {
	if strings.TrimSpace(subject) == "" {
		return "(No subject)"
	}
	return subject
}

// uncertainPreview is the push for a send that may have reached the provider: it is not a
// "Not sent", because it may well have gone.
const uncertainPreview = "May have been sent. Check Sent before sending it again."

// failurePreview is a failed job's push text for a user-facing reason.
func failurePreview(reason string) string {
	if reason == uncertainReason {
		return uncertainPreview
	}
	return "Not sent: " + reason
}

// The failure reasons below are user-facing: a permanent error's text becomes the job's
// last_error, and OnFailed puts it in the push ("Not sent: <reason>").
const (
	uncertainReason     = "It may have been sent. Check Sent before sending it again."
	savingReason        = "It was still being saved. Open it in Drafts and send it again."
	unreachableReason   = "Your mail provider couldn't be reached."
	genericReason       = "It couldn't be sent."
	recipientReason     = "A recipient's address was refused."
	refusedReason       = "Your mail provider refused to send it."
	tooLargeReason      = "It's too large for your mail provider."
	changedReason       = "It was changed on another device. Open it in Drafts and send it again."
	signInReason        = "Your mail account's sign-in needs attention."
	noRecipientsReason  = "It has no recipients."
	unschedulableReason = "That message can't be scheduled."
	// smtpAuthDisabledReason: a Microsoft account with SMTP AUTH turned off, and a
	// message too large for Graph, the only other way it can go.
	smtpAuthDisabledReason = "Your Microsoft account doesn't allow sending from mail apps over SMTP, and this message is too large to send another way. Remove an attachment and try again."
	// HeldSendReason is a send that fell due while the hosted tenant was
	// paused or suspended. The Node fails it at resume instead of sending it.
	HeldSendReason = postgres.HeldSendReason
)

// userFacingReasons are the only texts a failure push may carry. Anything else reaching
// OnFailed (a database error after the last retry, the scheduler's own "lease expired"
// text) is internal and is shown as genericReason.
var userFacingReasons = map[string]bool{
	uncertainReason: true, savingReason: true, unreachableReason: true, genericReason: true,
	recipientReason: true, refusedReason: true, tooLargeReason: true, changedReason: true, signInReason: true, noRecipientsReason: true,
	unschedulableReason: true, HeldSendReason: true, smtpAuthDisabledReason: true,
}

func userReason(reason string) string {
	if userFacingReasons[reason] {
		return reason
	}
	return genericReason
}

// outcomeReason explains a definitive provider refusal in one sentence.
func outcomeReason(outcome provider.OperationOutcome) string {
	switch outcome.Code {
	case provider.CodeRecipientRejected:
		return recipientReason
	case provider.CodePermissionDenied, provider.CodeProviderRejected:
		return refusedReason
	case provider.CodeMessageTooLarge:
		return tooLargeReason
	case provider.CodeAcceptanceUnknown:
		return uncertainReason
	default:
		return genericReason
	}
}

// errorReason explains a RetryNever provider error.
func errorReason(err error) string {
	var providerError *provider.ProviderError
	if errors.As(err, &providerError) {
		if providerError.Detail == provider.DetailSMTPAuthDisabled {
			return smtpAuthDisabledReason
		}
		switch providerError.Tag {
		case provider.TagAuthentication:
			return signInReason
		case provider.TagPermission:
			return refusedReason
		}
	}
	return genericReason
}
