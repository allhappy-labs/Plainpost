import PlainpostCore
@testable import PlainpostUI

/// Contract §1 test double. It answers the same availability for every account;
/// features it isn't given are `.hidden`.
@MainActor
final class FakeSyncNodeFeatureGate: SyncNodeFeatureGating {
    var availabilities: [SyncNodeFeature: SyncNodeFeatureAvailability]
    private(set) var asked: [(SyncNodeFeature, AccountID)] = []

    init(_ availabilities: [SyncNodeFeature: SyncNodeFeatureAvailability] = [:]) {
        self.availabilities = availabilities
    }

    func availability(of feature: SyncNodeFeature, for accountID: AccountID) -> SyncNodeFeatureAvailability {
        asked.append((feature, accountID))
        return availabilities[feature] ?? .hidden
    }
}

import PlainpostProtocolTypes

extension SyncNodeFeatureGate {
    /// The live gate over answers the test gives, as the core would send them (`FeatureAvailability`).
    static func answering(_ answer: @escaping @MainActor (SyncNodeFeature, AccountID) -> SyncNodeFeatureAnswer) -> SyncNodeFeatureGate {
        SyncNodeFeatureGate(answers: { accountID, _ in
            SyncNodeFeature.allCases.map { feature in CoreAPIV1.FeatureAnswer(answer(feature, accountID), accountID: accountID, feature: feature) }
        }, reloadInterval: 0)
    }
}

extension CoreAPIV1.FeatureAnswer {
    /// `answer` on the wire, as the core writes it.
    init(_ answer: SyncNodeFeatureAnswer, accountID: AccountID, feature: SyncNodeFeature) {
        let state: CoreAPIV1.FeatureState = switch answer.availability {
        case .available: .available
        case .availableOnDevice: .availableOnDevice
        case .unavailable: .unavailable
        case .hidden: .hidden
        }
        let reason: CoreAPIV1.FeatureReason? = switch answer.availability {
        case .unavailable: .fallback
        case .hidden:
            switch answer.reason ?? .checkFailed {
            case .direct: .direct
            case .nodeLacksFeature: .nodeLacksFeature
            case .connecting: .connecting
            case .accountNotOnSync: .accountNotOnSync
            case .needsSync: .needsSync
            case .checkFailed: .checkFailed
            }
        default: nil
        }
        self.init(accountID: accountID.rawValue, feature: feature.coreFeature, state: state, reason: reason,
                  definite: answer.availability == .hidden ? answer.definite : nil)
    }
}
