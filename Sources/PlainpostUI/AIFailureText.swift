import Foundation
import PlainpostAI
import PlainpostCore
import PlainpostServiceIPC

/// What to tell the person when an AI action fails: the provider's real reason when it is
/// known, otherwise `fallback`. iPhone jobs and Mac service calls both surface a failed AI
/// job as `validationFailed(message)` carrying an `AIProviderFailure` message.
enum AIFailureText {
    /// `vendor` is the remote vendor chosen in Settings: a failure that crossed from the Mac's
    /// background service carries only its code, so this names the vendor for it.
    static func message(
        for error: Error, fallback: String,
        vendor: RemoteAIVendor? = AIProviderSelection.selectedRemoteVendor()
    ) -> String {
        switch error {
        case AIProviderError.unsupportedLanguageOrLocale:
            "This language is not supported by the selected AI provider. Try another language or provider."
        case AIProviderError.guardrailViolation:
            "The selected AI provider could not complete this request. Edit the request and try again."
        case AIProviderError.remoteEndpointDisallowed:
            "Remote AI is disabled. Choose a local AI provider."
        case let error as RemoteAIError:
            error.failureMessage
        case PlainpostServiceClientError.aiProviderFailed(let failure):
            failure.message(for: vendor)
        case PlainpostError.validationFailed(let message):
            // The stored message already names the vendor, when it came from one.
            AIProviderFailure(message: message) == nil ? fallback : message
        default:
            fallback
        }
    }
}
