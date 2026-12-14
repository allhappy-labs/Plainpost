import CryptoKit
import Foundation
import PlainpostAccounts

/// Microsoft sign-in for Outlook, Hotmail, Live and Microsoft 365 mail on the
/// Mac: the public Entra client, PKCE S256 and an RFC 8252 loopback redirect on
/// `http://127.0.0.1:<port>/oauth/mail/microsoft`.
///
/// Consent opens in the default browser. The authorizer only captures the code
/// with its verifier and exact redirect; the service exchanges it and is the
/// only holder of the refresh token. One sign-in at a time: a second
/// `authorize` while one is open is refused with `busy`.
@MainActor
public final class MicrosoftLoopbackAuthorizer {
    public typealias Error = GmailOAuthAuthorizer.Error

    private let client: MicrosoftOAuthPublicClient
    private let timeout: TimeInterval
    private let openBrowser: @MainActor (URL) -> Bool
    private var receiver: CalendarLoopbackReceiver?
    private var active = false
    public var hasPendingAuthorization: Bool { active }

    public init(
        client: MicrosoftOAuthPublicClient,
        timeout: TimeInterval = CalendarLoopbackReceiver.defaultTimeout,
        openBrowser: @escaping @MainActor (URL) -> Bool
    ) {
        self.client = client
        self.timeout = timeout
        self.openBrowser = openBrowser
    }

    /// Opens Microsoft consent for `loginHint` and returns the captured code. `scope` defaults
    /// to the apps' own consent; a sign-in for the Node's client passes the Node's scopes. A
    /// refusal naming the organization's approval throws `MicrosoftConsentBlocked`; any other error
    /// Microsoft returns throws `MicrosoftAuthorizationRefused`.
    public func authorize(loginHint: String, scope: String? = nil) async throws -> MicrosoftAuthorizationCode {
        guard !active else { throw Error.busy }
        guard case .loopback(let path) = client.redirect, GmailOAuthAuthorizer.validLoginHint(loginHint) else {
            throw Error.invalidConfiguration
        }
        let state = Self.random(), verifier = Self.random()
        let receiver = CalendarLoopbackReceiver(expectedState: state, callbackPath: path, timeout: timeout)
        active = true
        self.receiver = receiver
        defer {
            receiver.cancel()
            if self.receiver === receiver { self.receiver = nil }
            active = false
        }
        return try await withTaskCancellationHandler {
            do {
                let port = try await receiver.start()
                try Task.checkCancellation()
                let redirectURI = MicrosoftOAuthPublicClient.loopbackRedirectURI(port: port, path: path)
                let url: URL
                do {
                    url = try MicrosoftMailOAuthProvider.authorizationURL(
                            client: client, state: state, codeChallenge: Self.urlSafe(Data(SHA256.hash(data: Data(verifier.utf8)))),
                            loginHint: loginHint, redirectURI: redirectURI, scope: scope)
                } catch { throw Error.invalidConfiguration }
                guard openBrowser(url) else { throw Error.cannotStart }
                let code = try await receiver.callback()
                return MicrosoftAuthorizationCode(code: code, verifier: verifier, redirectURI: redirectURI)
            } catch let CalendarLoopbackReceiver.Failure.consentBlocked(tenant) {
                throw MicrosoftConsentBlocked(tenant: tenant)
            } catch let CalendarLoopbackReceiver.Failure.refused(refused) {
                throw refused
            } catch let failure as CalendarLoopbackReceiver.Failure {
                throw Self.map(failure)
            } catch is CancellationError {
                throw Error.cancelled
            }
        } onCancel: {
            receiver.cancel()
        }
    }

    /// Stops a pending authorization; its `authorize` call throws `cancelled`.
    public func cancel() {
        receiver?.cancel()
    }

    private static func map(_ failure: CalendarLoopbackReceiver.Failure) -> Error {
        switch failure {
        case .cannotStart: .cannotStart
        case .invalidCallback: .invalidCallback
        case .denied, .consentBlocked, .refused: .denied
        case .timedOut: .timedOut
        case .cancelled: .cancelled
        }
    }

    private static func random() -> String { urlSafe(Data((0..<32).map { _ in UInt8.random(in: .min ... .max) })) }
    private static func urlSafe(_ data: Data) -> String {
        data.base64EncodedString().replacingOccurrences(of: "+", with: "-")
            .replacingOccurrences(of: "/", with: "_").replacingOccurrences(of: "=", with: "")
    }
}
