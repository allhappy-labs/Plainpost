import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// The words for where a time feature runs and why a schedule did nothing, one presenter for both apps
/// (core-account-registry design §3.1). The core decides (`FeatureAvailability`, `ScheduleMail`'s outcome); this says
/// it. Remind Me's entry points read the answer's reason (`RemindMeRoute`), and the Snoozed list, Send Later and
/// follow-ups read each outcome here. A Direct account's Send Later and follow-ups on a device that runs them (the Mac,
/// `PlainpostDevicePlatform`) say so here too (CR-12); where the device doesn't (the iPhone), the core answers
/// `needsSync` and the Needs Plainpost Sync sheet speaks (`NeedsPlainpostSyncModel`), unchanged.
public enum ScheduleAvailabilityCopy {
    /// Which feature is speaking: the same outcome reads differently for a reminder and a message.
    public enum Feature: Equatable, Sendable {
        case remindMe, sendLater, followUps
    }

    // MARK: Availability (the route's toasts)

    /// Node-backed, in fallback: said, nothing is held.
    public static let unreachableToast = "Plainpost Sync isn't reachable right now. Try again in a moment."
    /// Node-backed, the Node's features not read yet.
    public static let connectingToast = "Plainpost Sync is still connecting."
    /// What decides it couldn't be read: said, with a retry, never the sheet (which would say something untrue).
    public static let checkFailedToast = "Couldn't check Plainpost Sync for this account."

    /// A Direct account's reminder, which this device runs (decision 19): it is this device's alone.
    public static let comesBackOnThisDevice = "Comes back on this device."

    // MARK: On this device (CR-12)

    /// Send Later's footnote for a Direct account this device sends for: where it sends from, and what happens when
    /// the device is asleep or off at the time.
    public static func sendLaterOnDevice(_ platform: PlainpostDevicePlatform = .current) -> String {
        "Sends from \(platform.thisDevice). If it's asleep or off then, it sends when it wakes or you log in."
    }

    /// A follow-up's footnote for a Direct account this device watches.
    public static func followUpOnDevice(_ platform: PlainpostDevicePlatform = .current) -> String {
        "Reminds you on \(platform.thisDevice) if nobody replies."
    }

    /// The footnote for a Send Later or follow-up in compose's menu and send options: the device line where this
    /// device runs it (`availableOnDevice`), the reason while it can't run now, nothing on a Node.
    public static func footnote(_ feature: Feature, availability: SyncNodeFeatureAvailability,
                                platform: PlainpostDevicePlatform = .current) -> String? {
        switch availability {
        case let .unavailable(reason): return reason
        case .hidden, .available: return nil
        case .availableOnDevice:
            switch feature {
            case .sendLater: return sendLaterOnDevice(platform)
            case .followUps: return followUpOnDevice(platform)
            case .remindMe: return comesBackOnThisDevice
            }
        }
    }

    /// The Scheduled list's line for a message this device sends (a Direct account's): the iPhone won't send it.
    public static func scheduledOrigin(onDevice: Bool, platform: PlainpostDevicePlatform = .current) -> String? {
        onDevice ? "From \(platform.thisDevice)" : nil
    }

    /// A Send Later this device didn't send because it was asleep or off for a day past its time (`JobFailed`
    /// `missed`): the draft is in Drafts.
    public static func missedSend(at dueAt: Date, platform: PlainpostDevicePlatform = .current,
                                  timeText: (Date) -> String) -> String {
        DeviceJobAlertCopy.missedSendReason(at: dueAt, platform: platform, timeText: timeText)
    }

    /// Why a Send Later this device ran ended without sending (the core's `CoreJobFailure`), for the draft's Not Sent
    /// row; nil for an outcome that may have gone out (`sendUncertain`), which reads as May Have Been Sent.
    public static func deviceSendNotSentReason(_ failure: CoreAPIV1.CoreJobFailure?, dueAt: Date,
                                               platform: PlainpostDevicePlatform = .current,
                                               timeText: (Date) -> String) -> String? {
        switch failure {
        case .sendUncertain?: return nil
        case .missed?: return missedSend(at: dueAt, platform: platform, timeText: timeText)
        case .sourceChanged?, .notHandedOff?: return "Not sent: this account moved to \(NodeWording.current.productName)."
        case .draftChanged?: return "Not sent: the draft changed after it was scheduled."
        case .draftMissing?: return "Not sent: the draft was deleted."
        case .refused?: return "Not sent: the mail server refused it."
        case .sendFailed?: return "Not sent: couldn't reach the mail server."
        case .unsupportedKind?, .unknown?, nil: return "Not sent."
        }
    }

    // MARK: Alerts for this device's jobs (CR-12)

    // The Mac service posts them (#95): their words are `DeviceJobAlertCopy`, in PlainpostCore.

    // MARK: Outcomes

    /// What a schedule, change or cancel that did nothing says (`mailScheduleOutcome` other than applied, and the
    /// core's refusals). A hosted pause or suspension is also noted for the Plainpost Sync page.
    public static func message(for error: ScheduledMailError, feature: Feature) -> String {
        let wording = NodeWording.current
        switch error {
        case .nodeUnreachable:
            return SyncNodeFeatureAvailability.unreachableReason
        case .needsSync:
            return "\(feature.name) \(feature == .followUps ? "need" : "needs") an account on \(RemindMeFeature.directAccountNeeds())."
        case .nodeLacksFeature:
            return "Your server needs an update for \(feature.lowercaseName)."
        case .rejected:
            return feature == .remindMe ? reminderRefused : scheduleRefused
        case let .refused(message):
            return message.isEmpty ? (feature == .remindMe ? reminderRefused : scheduleRefused) : message
        case .sendingLimitReached:
            // The sending cap counts scheduled sends only; a reminder never meets it.
            guard feature != .remindMe else { return reminderRefused }
            return PlainpostSyncCopy.sendingLimitMessage(reason: PlainpostSyncCopy.sendingLimitReason, context: .scheduling) ?? scheduleRefused
        case .hostedPaused:
            PlainpostSyncPausedRefusal.note()
            return PlainpostSyncCopy.paused
        case .hostedSuspended:
            PlainpostSyncPausedRefusal.note()
            return PlainpostSyncCopy.accountSuspended
        case .invalid:
            return feature == .remindMe
                ? "\(wording.yourNameCapitalized) couldn't set that reminder. Try again."
                : "\(wording.yourNameCapitalized) couldn't do that. Try again."
        }
    }

    /// A reminder the Node or this device turned down; it gives no reason.
    public static let reminderRefused = "A reminder can't be set on this conversation now."
    /// A scheduled message the Node turned down; it sends no reason, and the times are checked first.
    public static let scheduleRefused = "Couldn't schedule this message. Check the send and reminder times."
}

extension ScheduleAvailabilityCopy.Feature {
    var name: String {
        switch self {
        case .remindMe: "Remind Me"
        case .sendLater: "Send Later"
        case .followUps: "Follow-up reminders"
        }
    }

    var lowercaseName: String {
        switch self {
        case .remindMe: "Remind Me"
        case .sendLater: "Send Later"
        case .followUps: "follow-up reminders"
        }
    }
}
