import Foundation
import PlainpostCore

/// What a Node-only time feature is called, whichever entry point asks. Maps 1:1 to hosted
/// Sync's `PlainpostSyncFeature`.
public enum RemindMeFeature: Equatable, Sendable {
    case remindMe, sendLater, followUps

    var syncNodeFeature: SyncNodeFeature {
        switch self {
        case .remindMe: .snooze
        case .sendLater: .scheduledSend
        case .followUps: .followUp
        }
    }

    var plainpostSyncFeature: PlainpostSyncFeature {
        switch self {
        case .remindMe: .remindMe
        case .sendLater: .sendLater
        case .followUps: .followUps
        }
    }

    /// Where a Direct account would have to be for these features, mid-sentence. A build that
    /// offers Turn on names Plainpost Sync, not a server this person may not have or want.
    static func directAccountNeeds(
        _ wording: NodeWording = .current,
        turnOnOffered: Bool = PlainpostSyncAvailability.isTurnOnOffered()
    ) -> String {
        turnOnOffered ? wording.productName : wording.yourName
    }
}

/// What compose asks about its From account, so Send Later and reminders show on a Direct account
/// too and answer with the sheet.
@MainActor
public struct ComposeSchedulingRouter {
    let route: (RemindMeFeature, AccountID) -> RemindMeRoute
    let needsSync: NeedsPlainpostSyncModel
}

/// Where a Remind Me, Send Later or follow-up request goes. One resolver for every entry point:
/// an entry point is always visible, and this says what pressing it does. Nothing here ever
/// queues work (spec §12).
public enum RemindMeRoute: Equatable, Sendable {
    case picker
    /// Node-backed but not usable this moment: said, nothing is held.
    case toast(String)
    /// Whether this account is on Plainpost Sync couldn't be read: said, with a retry. Never the
    /// sheet, which would say something untrue.
    case checkFailed
    case serverNeedsUpdate(RemindMeFeature)
    /// A Direct account on a device with no Node membership.
    case needsSync(RemindMeFeature)
    /// A Direct account on a device that has a Node membership: the account was left on the device.
    case accountNotOnSync(RemindMeFeature, email: String, hosted: Bool)

    static var unreachableToast: String { ScheduleAvailabilityCopy.unreachableToast }
    static var connectingToast: String { ScheduleAvailabilityCopy.connectingToast }
    static var checkFailedToast: String { ScheduleAvailabilityCopy.checkFailedToast }

    /// The core's answer (`FeatureAvailability`, through the gate) as what pressing the entry point does: a
    /// reason-to-route map, with no mode of its own (core-account-registry design §3). The core already read the
    /// account's source, its Node's features and the device's membership.
    public static func resolve(
        feature: RemindMeFeature, answer: SyncNodeFeatureAnswer, accountEmail: String, isHosted: Bool
    ) -> RemindMeRoute {
        switch answer.availability {
        case .available, .availableOnDevice:
            // On the device (a Direct account's Remind Me, decision 19): the picker, which says it comes back on
            // this device.
            return .picker
        case .unavailable:
            return .toast(unreachableToast)
        case .hidden:
            switch answer.reason ?? .checkFailed {
            case .nodeLacksFeature: return .serverNeedsUpdate(feature)
            case .connecting: return .toast(connectingToast)
            case .checkFailed: return .checkFailed
            case .accountNotOnSync: return .accountNotOnSync(feature, email: accountEmail, hosted: isHosted)
            // `direct` is a rules or templates answer; a time feature offers Plainpost Sync.
            case .needsSync, .direct: return .needsSync(feature)
            }
        }
    }

    /// A selection across accounts: the picker only when every account can run it, otherwise
    /// the first route (in selection order) that can't.
    public static func combined(_ routes: [RemindMeRoute]) -> RemindMeRoute {
        routes.first { !$0.canRunNow } ?? .picker
    }

    /// Can run now, as opposed to merely being visible.
    public var canRunNow: Bool { self == .picker }
}
