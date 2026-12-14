package notification

// Kind is what a push is about (spec sync-node-platform §4.5). New mail keeps
// content format 0xA2, or 0xA4 with classifier hints (ContentHints); every other
// kind uses 0xA3 followed by the kind byte. An app that doesn't know a format
// fails closed to the generic APNs alert.
type Kind uint8

const (
	KindNewMail Kind = iota
	KindFollowUpDue
	KindSnoozeReturned
	KindScheduledSendSent
	KindScheduledSendFailed
	KindScheduledSendLate
	// KindServiceNotice is about the account's Plainpost Sync service (the
	// erase warnings), not about any mail.
	KindServiceNotice
	// KindRecoveryKeyUsed says a recovery key added a device: the owner's warning,
	// since nothing delays a recovery.
	KindRecoveryKeyUsed
)

var kindNames = [...]string{"new_mail", "follow_up_due", "snooze_returned", "scheduled_send_sent", "scheduled_send_failed", "scheduled_send_late", "service_notice", "recovery_key_used"}

var kindGenericText = [...]string{
	"New mail is available.",
	"A follow-up reminder is due.",
	"A reminder is back.",
	"A scheduled message was sent.",
	"A scheduled message couldn't be sent.",
	"A scheduled message was sent late.",
	"Plainpost Sync will erase your data soon. Open Plainpost to keep it.",
	"A recovery key added a device to your account. If this wasn't you, open Plainpost now.",
}

func (k Kind) Valid() bool { return int(k) < len(kindNames) }

func (k Kind) String() string {
	if !k.Valid() {
		return ""
	}
	return kindNames[k]
}

// GenericText is the push text under the Generic privacy policy.
func (k Kind) GenericText() string {
	if !k.Valid() {
		return kindGenericText[KindNewMail]
	}
	return kindGenericText[k]
}

// AlwaysDelivered says a mailbox's "off" doesn't silence this kind: it is about
// the account itself, not about any mail.
func (k Kind) AlwaysDelivered() bool { return k == KindServiceNotice || k == KindRecoveryKeyUsed }

func ParseKind(value string) (Kind, bool) {
	for index, name := range kindNames {
		if name == value {
			return Kind(index), true
		}
	}
	return 0, false
}
