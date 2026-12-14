/// A remote AI service the user connects with their own API key. Mail content leaves the
/// device only for one of these, and only once the user has chosen it and entered a key.
/// The raw value is the provider ID stored in Settings and on AI results.
public enum RemoteAIVendor: String, CaseIterable, Sendable, Codable {
    case anthropic
    case openAI = "openai"
    case openRouter = "openrouter"

    public var providerID: String { rawValue }

    /// The vendor a stored provider ID names, or nil for a local provider ("foundation",
    /// "ollama", …) and for "off".
    public init?(providerID: String) {
        self.init(rawValue: providerID)
    }

    public var displayName: String {
        switch self {
        case .anthropic: "Anthropic"
        case .openAI: "OpenAI"
        case .openRouter: "OpenRouter"
        }
    }
}
