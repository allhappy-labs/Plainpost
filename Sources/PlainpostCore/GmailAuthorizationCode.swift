import Foundation

/// A Google authorization code captured on the RFC 8252 loopback redirect,
/// with the PKCE verifier and the exact redirect URI it was issued for.
///
/// The code and verifier are single-use secrets: they are redeemed once and
/// never reach logs, so every textual rendering is redacted. The Mac's own
/// Gmail sign-in exchanges them in the app process. A Gmail move to the Sync
/// Node is the one case where they cross XPC: the app hands the code for the
/// Node's client to the service, which passes it to the Node to redeem.
public struct GmailAuthorizationCode: Equatable, Sendable, CustomStringConvertible,
    CustomDebugStringConvertible, CustomReflectable
{
    public let code: String
    public let verifier: String
    public let redirectURI: String

    public init(code: String, verifier: String, redirectURI: String) {
        self.code = code
        self.verifier = verifier
        self.redirectURI = redirectURI
    }

    public var description: String {
        "GmailAuthorizationCode(redirectURI: \(redirectURI), code: <redacted>, verifier: <redacted>)"
    }

    public var debugDescription: String { description }

    public var customMirror: Mirror {
        Mirror(self, children: ["redirectURI": redirectURI, "code": "<redacted>", "verifier": "<redacted>"],
               displayStyle: .struct)
    }
}
