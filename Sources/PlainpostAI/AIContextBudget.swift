import Foundation

/// How many prompt characters fit a provider's context window.
public enum AIContextBudget {
    /// Characters left for the prompt once `reservedOutputTokens` are kept for the answer. Three
    /// characters per token is deliberately conservative, so German and Cyrillic text still fit.
    public static func characters(maxContextTokens: Int, reservedOutputTokens: Int) -> Int {
        max(2_000, (maxContextTokens - reservedOutputTokens) * 3)
    }
}
