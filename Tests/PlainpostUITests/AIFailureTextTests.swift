import Foundation
import PlainpostAI
import PlainpostCore
import PlainpostServiceIPC
@testable import PlainpostUI
import XCTest

final class AIFailureTextTests: XCTestCase {
    private let fallback = "Summary unavailable. Try again."

    func testJobFailureShowsTheProviderReason() {
        let error = PlainpostError.validationFailed(AIProviderFailure.unauthorized.message(for: .openRouter))
        XCTAssertEqual(AIFailureText.message(for: error, fallback: fallback), AIProviderFailure.unauthorized.message(for: .openRouter))
    }

    func testDirectOpenRouterErrorShowsTheReason() {
        let error = RemoteAIError(.openRouter, .requestFailed(status: 402, message: "Insufficient credits"))
        XCTAssertEqual(AIFailureText.message(for: error, fallback: fallback), AIProviderFailure.paymentRequired.message(for: .openRouter))
    }

    func testServiceClientErrorShowsTheReason() {
        let error = PlainpostServiceClientError.aiProviderFailed(.rateLimited)
        XCTAssertEqual(AIFailureText.message(for: error, fallback: fallback, vendor: nil), AIProviderFailure.rateLimited.message)
    }

    /// Only the failure code crosses from the Mac's background service; the screen names the
    /// vendor chosen in Settings.
    func testServiceClientErrorNamesTheSelectedVendor() {
        let error = PlainpostServiceClientError.aiProviderFailed(.unauthorized)
        XCTAssertEqual(AIFailureText.message(for: error, fallback: fallback, vendor: .anthropic),
                       "Anthropic rejected the API key. Check it in Settings.")
        XCTAssertEqual(AIFailureText.message(for: error, fallback: fallback, vendor: .openAI),
                       "OpenAI rejected the API key. Check it in Settings.")
        let direct = RemoteAIError(.openAI, .requestFailed(status: 429, message: ""))
        XCTAssertEqual(AIFailureText.message(for: direct, fallback: fallback, vendor: .anthropic),
                       AIProviderFailure.rateLimited.message(for: .openAI), "a direct error names its own vendor")
    }

    func testSelectedRemoteVendorFollowsThePreference() throws {
        let suite = "AIFailureVendor.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        let preferences = UserDefaultsAIProviderPreferenceStore(defaults: defaults)
        preferences.saveSelectedProviderID("openai")
        XCTAssertEqual(AIProviderSelection.selectedRemoteVendor(from: preferences), .openAI)
        preferences.saveSelectedProviderID("foundation")
        XCTAssertNil(AIProviderSelection.selectedRemoteVendor(from: preferences))
    }

    func testOtherFailuresUseTheFallback() {
        XCTAssertEqual(AIFailureText.message(for: PlainpostError.validationFailed("Local operation did not complete."), fallback: fallback), fallback)
        XCTAssertEqual(AIFailureText.message(for: AIProviderError.unavailable, fallback: fallback), fallback)
        XCTAssertEqual(AIFailureText.message(for: URLError(.badURL), fallback: fallback), fallback)
    }

    func testExistingProviderMessagesAreKept() {
        XCTAssertEqual(
            AIFailureText.message(for: AIProviderError.remoteEndpointDisallowed, fallback: fallback),
            "Remote AI is disabled. Choose a local AI provider."
        )
        XCTAssertEqual(
            AIFailureText.message(for: AIProviderError.unsupportedLanguageOrLocale, fallback: fallback),
            "This language is not supported by the selected AI provider. Try another language or provider."
        )
    }
}
