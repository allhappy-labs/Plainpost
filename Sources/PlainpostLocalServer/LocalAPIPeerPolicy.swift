import Foundation
import PlainpostLocalAPI
import PlainpostServiceIPC

/// Who may call the Local API, decided from the connected peer before its request is read (issue #18).
///
/// Running as the same user isn't enough: any process of the user's could otherwise act as the browser extension,
/// and `reply.send` delivers mail as a user-approved send.
public struct LocalAPIPeerPolicy: Sendable {
    private let caller: @Sendable (_ descriptor: Int32) -> LocalAPICaller?

    init(caller: @escaping @Sendable (_ descriptor: Int32) -> LocalAPICaller?) {
        self.caller = caller
    }

    /// Only Plainpost's own browser native host (`PlainpostBrowserBridge`, signed by Plainpost's team as
    /// `com.marynavdovenko.Plainpost.BrowserHost`), checked by its code signature exactly as Plainpost Service
    /// checks an XPC client (`PlainpostClientValidator`). Every other peer is refused: the app's, the CLI's, and
    /// any unsigned or ad-hoc-signed build, debug builds included, as the service's XPC listener refuses them.
    public static let signedBrowserHost = Self(validator: PlainpostClientValidator())

    init(validator: PlainpostClientValidator) {
        self.init { descriptor in
            Self.caller(for: validator.capability(forUnixSocketDescriptor: descriptor))
        }
    }

    /// The caller a validated peer acts as: the browser extension for the native host, else none.
    static func caller(for capability: PlainpostClientCapability?) -> LocalAPICaller? {
        capability == .browserHost ? .browserExtension : nil
    }

    /// Every same-user peer, for tests whose client is the unsigned test process. Internal, so only
    /// `@testable` tests reach it; nothing in a shipped build can choose it.
    static let anySameUserPeerForTesting = Self { _ in .browserExtension }

    func caller(forPeer descriptor: Int32) -> LocalAPICaller? {
        caller(descriptor)
    }
}
