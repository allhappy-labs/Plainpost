import Foundation
import PlainpostAccounts
import PlainpostCore
import PlainpostServiceIPC

/// Handlers for Microsoft sign-in on the Mac. The app sends only the
/// authorization code, its PKCE verifier and the exact loopback redirect over
/// the validated XPC connection; the service exchanges the code, checks the
/// Graph identity, verifies IMAP and SMTP and is the only holder of the
/// refresh token.
extension PlainpostServiceOperations {
    static func performMicrosoftAccountAdd(
        _ input: PlainpostMicrosoftAccountSetupPayload,
        runtime: AccountSetupService
    ) async throws -> PlainpostForegroundOperationResult {
        let result = try await keepingMicrosoftReason {
            try await runtime.addMicrosoftAccount(
                displayName: input.displayName, email: EmailAddress(input.email),
                authorization: MicrosoftAuthorizationCode(
                    code: input.code, verifier: input.verifier, redirectURI: input.redirectURI),
                progress: { _ in })
        }
        return .microsoftAccountAdd(
            PlainpostAccountSetupSemanticResult(
                accountID: result.account.id.rawValue, email: result.account.email.rawValue,
                isIMAPVerified: result.imapVerified, isSMTPVerified: result.smtpVerified,
                syncedMessageCount: result.syncedMessageCount))
    }

    static func performReplaceMicrosoftAccountCredential(
        _ input: PlainpostMicrosoftCredentialReplacementPayload,
        runtime: AccountSetupService
    ) async throws -> PlainpostForegroundOperationResult {
        try await keepingMicrosoftReason {
            try await runtime.replaceMicrosoftCredential(
                accountID: AccountID(input.accountID),
                authorization: MicrosoftAuthorizationCode(
                    code: input.code, verifier: input.verifier, redirectURI: input.redirectURI))
        }
        return .replaceMicrosoftAccountCredential
    }

    /// A Microsoft refusal keeps its reason across XPC, so the Mac shows the iPhone's words.
    private static func keepingMicrosoftReason<T>(_ body: () async throws -> T) async throws -> T {
        do { return try await body() }
        catch {
            guard let failure = MicrosoftSetupFailure(error: error) else { throw error }
            throw PlainpostServiceClientError.microsoftSetupFailed(failure)
        }
    }
}
