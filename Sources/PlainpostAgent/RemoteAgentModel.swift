import Foundation
import PlainpostAI
import PlainpostCore

public extension RemoteAgentModel {
    /// The Ask Mail model for `vendor`, from its stored configuration: the vendor's preset
    /// fills an empty model, and Ask Mail's own model is used when one is set.
    /// Every request goes through `gateway`.
    static func make(vendor: RemoteAIVendor, configuration: RemoteAIConfiguration,
                     gateway: any ModelGateway = ModelGateways.device) -> any AgentModel {
        let configuration = configuration.filledIn(for: vendor).forAskMail
        return switch vendor {
        case .anthropic: AnthropicChatModel(configuration: configuration, gateway: gateway)
        case .openAI: OpenAIChatModel(configuration: configuration, gateway: gateway)
        case .openRouter: OpenRouterChatModel(configuration: configuration, gateway: gateway)
        }
    }
}
