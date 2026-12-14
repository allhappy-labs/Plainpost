import Foundation

/// What a push is about (same byte values as the Go `protocolnotification.Kind`).
/// New mail uses content format 0xA2; every other kind uses 0xA3 plus this byte.
public enum PlainpostNotificationKind: UInt8, CaseIterable, Codable, Hashable, Sendable {
    case newMail = 0
    case followUpDue = 1
    case snoozeReturned = 2
    case scheduledSendSent = 3
    case scheduledSendFailed = 4
    case scheduledSendLate = 5
    case serviceNotice = 6
    /// A recovery key added a device. Nothing delays a recovery, so this is the owner's warning.
    case recoveryKeyUsed = 7

    /// About the account, not about mail: no setting silences it (matches Go `Kind.AlwaysDelivered`).
    public var alwaysDelivered: Bool { self == .serviceNotice || self == .recoveryKeyUsed }

    public var categoryIdentifier: String {
        switch self {
        case .newMail: "PLAINPOST_MAIL"
        case .followUpDue: "PLAINPOST_FOLLOW_UP"
        case .snoozeReturned: "PLAINPOST_SNOOZE"
        case .scheduledSendSent, .scheduledSendFailed, .scheduledSendLate: "PLAINPOST_SCHEDULED_SEND"
        case .serviceNotice, .recoveryKeyUsed: "PLAINPOST_SERVICE"
        }
    }

    /// The push text under the Generic privacy policy (matches Go `Kind.GenericText`).
    public var genericText: String {
        switch self {
        case .newMail: "New mail is available."
        case .followUpDue: "A follow-up reminder is due."
        case .snoozeReturned: "A reminder is back."
        case .scheduledSendSent: "A scheduled message was sent."
        case .scheduledSendFailed: "A scheduled message couldn't be sent."
        case .scheduledSendLate: "A scheduled message was sent late."
        case .serviceNotice: "Plainpost Sync will erase your data soon. Open Plainpost to keep it."
        case .recoveryKeyUsed: "A recovery key added a device to your account. If this wasn't you, open Plainpost now."
        }
    }

    public var wireName: String {
        switch self {
        case .newMail: "new_mail"
        case .followUpDue: "follow_up_due"
        case .snoozeReturned: "snooze_returned"
        case .scheduledSendSent: "scheduled_send_sent"
        case .scheduledSendFailed: "scheduled_send_failed"
        case .scheduledSendLate: "scheduled_send_late"
        case .serviceNotice: "service_notice"
        case .recoveryKeyUsed: "recovery_key_used"
        }
    }
}

/// Kinds the user turned off on this device. The extension blanks an authenticated
/// push of a disabled kind; the app writes this through the shared keychain.
public struct NotificationKindPreferences: Codable, Equatable, Sendable {
    public var disabled: Set<PlainpostNotificationKind>
    public init(disabled: Set<PlainpostNotificationKind> = []) { self.disabled = disabled }
}
