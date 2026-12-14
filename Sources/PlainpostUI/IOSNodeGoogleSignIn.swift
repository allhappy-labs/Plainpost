#if os(iOS)
import AuthenticationServices
import Foundation
import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import UIKit

/// The Google sign-in that moves a Gmail account to the Sync Node, on iPhone. It uses the
/// Node's own Desktop OAuth client with PKCE and a loopback redirect (`GmailOAuthAuthorizer`),
/// so the code it returns is one only the Node can redeem; the phone never holds the token.
///
/// The consent page shows in an in-app browser session rather than Safari: the loopback
/// listener lives in this app, and iOS suspends an app soon after it opens Safari. The
/// session never sees a redirect to its own scheme; the listener takes the code, then the
/// sheet closes.
@MainActor
public final class IOSNodeGoogleSignIn {
    /// Never used for a callback: the loopback listener receives the code.
    static let unusedCallbackScheme = "plainpost-node-google"

    private var browser: ASWebAuthenticationSession?

    public init() {}

    public func authorize(clientID: String, loginHint: String) async throws -> GmailAuthorizationCode {
        let holder = AuthorizerHolder()
        let authorizer = GmailOAuthAuthorizer(clientID: clientID) { [weak self] url in
            guard let self else { return false }
            let session = ASWebAuthenticationSession(url: url, callbackURLScheme: Self.unusedCallbackScheme) { _, _ in
                // Closed by the user before the listener had the code: stop waiting for it.
                Task { @MainActor in holder.authorizer?.cancel() }
            }
            session.presentationContextProvider = SignInAnchor.shared
            self.browser = session
            return session.start()
        }
        holder.authorizer = authorizer
        defer {
            browser?.cancel()
            browser = nil
        }
        return try await authorizer.authorize(loginHint: loginHint, consent: .nodeMail)
    }
}

/// Google's consent for Calendar in an in-app browser session. As above, the session never sees a
/// redirect to its own scheme: the loopback receiver takes the code, then this closes.
@MainActor
final class IOSCalendarConsentBrowser {
    static let shared = IOSCalendarConsentBrowser()
    var closed: (() -> Void)?
    private var browser: ASWebAuthenticationSession?

    func open(_ url: URL) -> Bool {
        let session = ASWebAuthenticationSession(url: url, callbackURLScheme: IOSNodeGoogleSignIn.unusedCallbackScheme) { [weak self] _, _ in
            Task { @MainActor in self?.closed?() }
        }
        session.presentationContextProvider = SignInAnchor.shared
        browser = session
        return session.start()
    }

    func finish() {
        closed = nil
        browser?.cancel()
        browser = nil
    }
}

@MainActor
private final class AuthorizerHolder {
    weak var authorizer: GmailOAuthAuthorizer?
}

private final class SignInAnchor: NSObject, ASWebAuthenticationPresentationContextProviding {
    static let shared = SignInAnchor()

    func presentationAnchor(for session: ASWebAuthenticationSession) -> ASPresentationAnchor {
        MainActor.assumeIsolated {
            UIApplication.shared.connectedScenes
                .compactMap { $0 as? UIWindowScene }
                .flatMap(\.windows)
                .first { $0.isKeyWindow } ?? ASPresentationAnchor()
        }
    }
}
#endif
