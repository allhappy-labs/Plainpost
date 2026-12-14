#if os(iOS)
import Foundation
import PlainpostAccounts

/// The Microsoft sign-in that moves an Outlook account to the Sync Node, on iPhone. It uses the
/// Node's own Microsoft client with PKCE and this app's registered custom scheme, so the code it
/// returns is one only the Node can redeem; the phone never holds the token. The Node's app
/// registration lists the same redirect (`Deploy/sync-node/runbooks/microsoft-app-registration.md`).
@MainActor
public final class IOSNodeMicrosoftSignIn {
    private let session: IOSMailOAuthSession
    private let appClient: MicrosoftOAuthPublicClient?

    public init(session: IOSMailOAuthSession? = nil, appClient: MicrosoftOAuthPublicClient? = .resolve(from: .main)) {
        self.session = session ?? IOSMailOAuthSession()
        self.appClient = appClient
    }

    public func authorize(clientID: String, loginHint: String, scopes: [String]) async throws -> MicrosoftAuthorizationCode {
        guard let appClient, let scheme = URLComponents(string: appClient.redirectURI)?.scheme,
              let client = MicrosoftOAuthPublicClient(
                  clientID: clientID, redirectURI: appClient.redirectURI, registeredSchemes: [scheme], supportsPersonalAccounts: true
              ) else { throw IOSMailOAuthSession.Failure.invalidConfiguration }
        return try await session.authorize(client: client, loginHint: loginHint, scope: scopes.joined(separator: " "))
    }
}

#endif
