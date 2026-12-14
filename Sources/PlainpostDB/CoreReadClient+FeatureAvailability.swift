import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// Which features each account has and where they run (CR-7's `FeatureAvailability`; core-account-registry design
/// §3): the core answers over the account's source, its Node's last read capabilities and the platform's device jobs.
/// A read, so both apps ask their own reader core (the Mac app's answers from the service's store).
extension CoreReadClient {
    public func featureAvailability(
        accountIDs: [AccountID], features: [CoreAPIV1.FeatureName], membership: CoreAPIV1.FeatureMembership? = nil
    ) throws -> [CoreAPIV1.FeatureAnswer] {
        guard !accountIDs.isEmpty, !features.isEmpty else { return [] }
        guard case .featureAvailabilityResult(let result) = try call(.featureAvailability(.init(
            accountIDs: accountIDs.map(\.rawValue), features: features, membership: membership
        ))) else { throw ReadError.unexpectedResult }
        return result.answers
    }
}
