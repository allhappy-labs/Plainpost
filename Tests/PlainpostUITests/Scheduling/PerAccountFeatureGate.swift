import Combine
import PlainpostCore
@testable import PlainpostUI

/// A feature gate whose answer depends on the account: Send Later is per From account (D2),
/// which the contract's same-for-every-account `FakeSyncNodeFeatureGate` can't express.
@MainActor
final class PerAccountFeatureGate: SyncNodeFeatureGating {
    private let answer: (SyncNodeFeature, AccountID) -> SyncNodeFeatureAvailability
    private let changeSubject = PassthroughSubject<Void, Never>()
    private(set) var refreshCount = 0
    var changes: AnyPublisher<Void, Never> { changeSubject.eraseToAnyPublisher() }

    func refresh() { refreshCount += 1 }

    /// The answers moved (the Node went to fallback): tells whoever watches.
    func announceChange() { changeSubject.send() }

    init(_ answer: @escaping (SyncNodeFeature, AccountID) -> SyncNodeFeatureAvailability) {
        self.answer = answer
    }

    func availability(of feature: SyncNodeFeature, for accountID: AccountID) -> SyncNodeFeatureAvailability {
        answer(feature, accountID)
    }
}
