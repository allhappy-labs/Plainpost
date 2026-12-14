import Foundation
import PlainpostCore

/// Why compose AI refused before asking the model, or had nothing to give back.
public enum ComposeAIRewriteError: Error, Equatable, Sendable {
    case textTooLong(limit: Int)
    /// The Translate to language code isn't one the prompt accepts.
    case invalidLanguage
    /// The model answered with nothing.
    case noResult

    public var message: String {
        switch self {
        case .invalidLanguage:
            "AI can't translate into that language."
        case .noResult:
            "AI didn't return any text. Your text is unchanged."
        case let .textTooLong(limit):
            "This text is too long for AI to change at once (more than \(limit) characters). Shorten it, or on Mac select part of it."
        }
    }
}

/// Rewrites text the person is writing, for one writing-menu action (spec D1). It works on
/// text on screen, so an unsaved draft works too. `LocalAIService.rewriteDraft` keeps its
/// draft-ID callers.
public struct ComposeAIRewriter: Sendable {
    private let provider: any AIProvider
    private let profile: WriterProfile?

    /// `profile` is who the user writes as; every rewrite prompt carries it.
    public init(provider: any AIProvider, profile: WriterProfile? = nil) {
        self.provider = provider
        self.profile = profile
    }

    /// The most text one request may carry. The answer needs about as much room again, so
    /// this is 1.5 characters per token of context: 6,144 for Apple's on-device model.
    public var characterLimit: Int {
        max(2_000, provider.capabilities.maxContextTokens * 3 / 2)
    }

    /// `text` is only what the person wrote, never quoted mail; callers split that off. Returns
    /// the text to put in its place.
    public func rewriteText(_ text: String, action: ComposeAIAction, actor: Actor) async throws -> String {
        try AIUsagePolicy.validateDraftReply(actor: actor)
        if case let .translate(code) = action, !ComposeAIPrompts.isValidLanguageCode(code) {
            throw ComposeAIRewriteError.invalidLanguage
        }
        // The Adjust instruction travels in the same request, so it counts toward the limit.
        var carried = text.count
        if case let .adjust(instruction) = action { carried += instruction.count }
        guard carried <= characterLimit else {
            throw ComposeAIRewriteError.textTooLong(limit: characterLimit)
        }
        let response = try await provider.generate(
            AIGenerationRequest(prompt: ComposeAIPrompts.prompt(for: action, text: text, profile: profile), feature: .writingHelp)
        )
        let result = ComposeAIPrompts.cleaned(response.text, input: text)
        guard !result.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            throw ComposeAIRewriteError.noResult
        }
        return result
    }
}
