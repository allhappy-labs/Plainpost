import Foundation
import PlainpostAI
import PlainpostAgent
import PlainpostCore

enum AgentSetupProblem: Error, Equatable {
    /// The user turned AI off: no model is built.
    case aiOff
    /// The chosen remote vendor has no key (or, without a preset, no model).
    case notConfigured(RemoteAIVendor)
    case onDeviceUnavailable(String)
    case unsupportedProvider(String)
}

enum AgentModelFactory {
    /// The model for the provider chosen in Settings, read fresh each time so a change applies to the next chat.
    /// Every model request goes through `gateway` (provider policy, usage kept on this device).
    @MainActor
    static func make(
        preferences: any AIProviderPreferenceStore = UserDefaultsAIProviderPreferenceStore(),
        remoteStore: (RemoteAIVendor) -> any RemoteAIConfigurationStoring = { KeychainRemoteAIConfigurationStore.shared(for: $0) },
        gateway: any ModelGateway = ModelGateways.device
    ) -> Result<any AgentModel, AgentSetupProblem> {
        let providerID = AIProviderSelection.resolvedProviderID(from: preferences)
        if (try? AIProviderSelection.requireEnabled(providerID)) == nil { return .failure(.aiOff) }
        #if DEBUG
        // iOS UI tests talk to a scripted agent: simulators have no model to ask.
        if let scripted = UITestAgentModel.fromEnvironment() { return .success(scripted) }
        #endif
        if let vendor = AIProviderSelection.remoteVendor(providerID) {
            // The vendor's preset counts as a model.
            guard let configuration = remoteStore(vendor).load(), configuration.filledIn(for: vendor).isComplete else {
                return .failure(.notConfigured(vendor))
            }
            return .success(RemoteAgentModel.make(vendor: vendor, configuration: configuration, gateway: gateway))
        }
        switch providerID {
        case "foundation":
            #if canImport(FoundationModels)
            switch FoundationModelsAvailability.current() {
            case .available: return .success(FoundationChatModel(gateway: gateway))
            case let other: return .failure(.onDeviceUnavailable(reason(for: other)))
            }
            #else
            return .failure(.onDeviceUnavailable(reason(for: .requiresNewerOS)))
            #endif
        default:
            return .failure(.unsupportedProvider(providerID))
        }
    }

    /// Why the on-device model can't run, in words a person reads in the setup card.
    static func reason(for availability: FoundationModelsAvailability) -> String {
        switch availability {
        case .available: "the on-device model is ready"
        case .requiresNewerOS: "this needs a newer OS version"
        case .deviceNotEligible: "this device doesn’t support Apple Intelligence"
        case .appleIntelligenceDisabled: "Apple Intelligence is turned off in Settings"
        case .modelNotReady: "the on-device model is still downloading"
        case let .unavailable(reason): reason
        }
    }
}
