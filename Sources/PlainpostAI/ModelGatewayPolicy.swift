import Foundation
import PlainpostCore

/// Which providers model calls may use (design §5.2). Standalone it comes from local settings;
/// a self-hosted Node or Central (org policy, entitlements) will supply it later. Pinned by
/// `Protocol/model-gateway-v1/fixtures/provider-policy.json`.
public struct ProviderPolicy: Codable, Sendable, Equatable {
    /// Provider IDs any call may use; nil allows every provider.
    public var allowedProviders: Set<String>?
    /// Provider IDs a call carrying mail may use, on top of `allowedProviders`; nil leaves the
    /// decision to `isPermittedMailProcessor` alone.
    public var mailContentProviders: Set<String>?
    /// Only Plainpost-provided models (and the on-device model, which sends nothing anywhere).
    public var plainpostOnly: Bool

    public init(allowedProviders: Set<String>? = nil, mailContentProviders: Set<String>? = nil, plainpostOnly: Bool = false) {
        self.allowedProviders = allowedProviders
        self.mailContentProviders = mailContentProviders
        self.plainpostOnly = plainpostOnly
    }

    /// Today's behaviour: every provider is allowed, and mail goes to any local provider or a
    /// vendor the user connected with their own key.
    public static let standalone = ProviderPolicy()

    /// The provider ID of Plainpost-provided models (the Central proxy, not built yet).
    public static let plainpostProviderID = "plainpost"

    public enum Verdict: Equatable, Sendable {
        case allow
        case deny(ModelRouteRefusal.Reason)
    }

    public func decide(_ call: ModelCall, provider: ModelProviderRef) -> Verdict {
        if plainpostOnly, !provider.runsLocally, provider.id != Self.plainpostProviderID {
            return .deny(.plainpostOnly)
        }
        if let allowedProviders, !allowedProviders.contains(provider.id) {
            return .deny(.providerNotAllowed)
        }
        if call.dataClass == .mailContent {
            guard Self.isPermittedMailProcessor(providerID: provider.id, runsLocally: provider.runsLocally) else {
                return .deny(.mailContentNotAllowed)
            }
            if let mailContentProviders, !mailContentProviders.contains(provider.id) {
                return .deny(.mailContentNotAllowed)
            }
        }
        return .allow
    }

    /// Whether a provider may receive mail content at all: local providers always may; a
    /// remote one only if it is a vendor the user connects with their own key, as such a
    /// provider exists only once the user has chosen and configured it. One input to `decide`.
    public static func isPermittedMailProcessor(providerID: String, runsLocally: Bool) -> Bool {
        runsLocally || RemoteAIVendor(providerID: providerID) != nil
    }
}
