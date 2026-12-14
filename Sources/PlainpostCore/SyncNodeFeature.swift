import Foundation
import PlainpostProtocolTypes

/// A feature whose availability depends on the account's mode (spec D5). The core decides it
/// (`FeatureAvailability`, core-account-registry design §3); a case here is a feature the app asks about.
public enum SyncNodeFeature: String, CaseIterable, Sendable {
    case rules, templates, scheduledSend, followUp, snooze

    /// The string the Node lists in `GET /v1/capabilities` `features` (the Sync Node page's feature list).
    public var capability: String {
        switch self {
        case .rules: "rules.v1"
        case .templates: "templates.v1"
        case .scheduledSend: "scheduled_send.v1"
        case .followUp: "follow_up.v1"
        case .snooze: "snooze.v1"
        }
    }

    /// The core's name for it (`featureName`). Snooze and Remind Me share one answer: the same worker runs both.
    public var coreFeature: CoreAPIV1.FeatureName {
        switch self {
        case .rules: .rules
        case .templates: .templates
        case .scheduledSend: .sendLater
        case .followUp: .followUp
        case .snooze: .snooze
        }
    }
}

public enum SyncNodeFeatureAvailability: Equatable, Sendable {
    case hidden                       // not here: `SyncNodeFeatureAnswer.reason` says why
    case unavailable(reason: String)  // Node-backed, but the account is in fallback (Node unreachable)
    case available
    /// A Direct account whose jobs this device runs itself (the core's `availableOnDevice`): usable, and it
    /// comes back or sends on this device alone.
    case availableOnDevice

    /// Usable now: on the Node, or on this device.
    public var isUsable: Bool { self == .available || self == .availableOnDevice }

    public static var unreachableReason: String { "\(PlainpostNodeWording.process.yourNameCapitalized) isn't reachable" }
}

/// Why a feature is hidden, as the core says (`featureReason`). The shells map it to copy (`RemindMeRoute`,
/// `ScheduleAvailabilityCopy`); it is never shown as is.
public enum SyncNodeFeatureHiddenReason: Equatable, Sendable {
    /// A Direct account, for a feature with no device form and no Sync offer (rules, templates).
    case direct
    /// The Node's capabilities were read and don't list it: the server needs an update.
    case nodeLacksFeature
    /// Node-backed, but the Node's capabilities haven't been read yet.
    case connecting
    /// A Direct account on a device with a Node membership: the account was left on the device.
    case accountNotOnSync
    /// A Direct account on a device without a membership: offer Plainpost Sync.
    case needsSync
    /// What decides it couldn't be read (the source, the memberships, or the core itself).
    case checkFailed
}

/// The core's answer for one account and one feature (`FeatureAnswer`), as the gate keeps it.
public struct SyncNodeFeatureAnswer: Equatable, Sendable {
    public let availability: SyncNodeFeatureAvailability
    /// Set exactly when `availability` is `.hidden`.
    public let reason: SyncNodeFeatureHiddenReason?
    /// Hidden for certain (a known Direct source, or a Node whose list was read): only then may a shell move user
    /// data, such as taking a held scheduled message back. A transient unknown is never definite.
    public let definite: Bool

    public init(availability: SyncNodeFeatureAvailability, reason: SyncNodeFeatureHiddenReason? = nil, definite: Bool = false) {
        self.availability = availability
        self.reason = availability == .hidden ? reason ?? .checkFailed : nil
        self.definite = availability == .hidden && definite
    }

    public static let available = SyncNodeFeatureAnswer(availability: .available)
    public static let availableOnDevice = SyncNodeFeatureAnswer(availability: .availableOnDevice)
    public static let fallback = SyncNodeFeatureAnswer(availability: .unavailable(reason: SyncNodeFeatureAvailability.unreachableReason))
    /// What a failed or missing answer reads as: hidden, not definite, so nothing moves on it.
    public static let checkFailed = SyncNodeFeatureAnswer(availability: .hidden, reason: .checkFailed)

    public static func hidden(_ reason: SyncNodeFeatureHiddenReason, definite: Bool) -> SyncNodeFeatureAnswer {
        SyncNodeFeatureAnswer(availability: .hidden, reason: reason, definite: definite)
    }

    /// The core's answer. A state or reason this build doesn't know reads as a failed check: hidden, not definite.
    public init(_ answer: CoreAPIV1.FeatureAnswer) {
        switch answer.state {
        case .available: self = .available
        case .availableOnDevice: self = .availableOnDevice
        case .unavailable: self = .fallback
        case .hidden:
            let definite = answer.definite ?? false
            switch answer.reason {
            case .direct?: self = .hidden(.direct, definite: definite)
            case .nodeLacksFeature?: self = .hidden(.nodeLacksFeature, definite: definite)
            case .connecting?: self = .hidden(.connecting, definite: definite)
            case .accountNotOnSync?: self = .hidden(.accountNotOnSync, definite: definite)
            case .needsSync?: self = .hidden(.needsSync, definite: definite)
            case .checkFailed?: self = .hidden(.checkFailed, definite: definite)
            // A reason this build doesn't read: nothing certain follows from it.
            case .fallback?, .unknown?, nil: self = .checkFailed
            }
        case .unknown:
            self = .checkFailed
        }
    }
}
