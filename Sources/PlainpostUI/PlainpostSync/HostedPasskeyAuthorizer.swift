import AuthenticationServices
import Foundation
import PlainpostAccountRuntime
#if os(macOS)
import Security
#endif
#if canImport(UIKit)
import UIKit
#elseif canImport(AppKit)
import AppKit
#endif

/// Passkey ceremonies for hosted sign-in (email-passkey sign-in design §3, §8): an assertion for Central's
/// request options and a registration for its creation options, byte for byte.
@MainActor
public protocol HostedPasskeyAuthorizing: AnyObject {
    func assert(_ options: HostedPasskeyRequestOptions) async throws -> HostedPasskeyAssertion
    /// The same assertion as an AutoFill-assisted request (#99): no sheet; the system suggests the relying party's
    /// passkeys on the focused field whose content type is `.username` (the sign-in sheet's email field) and
    /// answers when the person picks one. It waits until then, or answers nil once the challenge's lifetime
    /// (`options.timeout`) ran out unused, so the caller asks Central for a fresh one. Cancelling the calling task
    /// withdraws the request. Only where `offersAutoFill`.
    func assertWithAutoFill(_ options: HostedPasskeyRequestOptions) async throws -> HostedPasskeyAssertion?
    /// Whether the platform has AutoFill-assisted passkey requests: the iPhone does; macOS has no such API
    /// (`performAutoFillAssistedRequests` is unavailable there), so the Mac's way in is the button.
    var offersAutoFill: Bool { get }
    func register(_ options: HostedPasskeyCreationOptions) async throws -> HostedPasskeyRegistration
    /// Tells the system a credential is gone, so it can drop it. Only for an answer that names the credential
    /// unknown, and Central has none today: `sign_in_refused` is also a held passkey or an expired challenge, so the
    /// sign-in sheet never calls this on it (review B2).
    func reportUnknown(credentialID: Data)
}

/// The AuthenticationServices authorizer both apps use. `relyingPartyID` is the build's (Info.plist
/// `PlainpostPasskeyRelyingPartyID`: `plainpost.dev`, or `staging.plainpost.dev` for a staging build), the
/// domain its `webcredentials` associated domain names; `anchor` is the shell's window.
@MainActor
public final class HostedPasskeyAuthorizer: HostedPasskeyAuthorizing {
    public let relyingPartyID: String
    private let anchor: @MainActor () -> ASPresentationAnchor

    public init(relyingPartyID: String, anchor: @escaping @MainActor () -> ASPresentationAnchor = HostedPasskeyAuthorizer.keyWindow) {
        self.relyingPartyID = relyingPartyID
        self.anchor = anchor
    }

    /// The authorizer for this build, or nil when it names no relying party (a build without passkeys) or, on the
    /// Mac, isn't signed with the relying party's `webcredentials` associated domain: until the Mac App ID has
    /// Associated Domains (owner step) the system would refuse every request, so the apps offer no passkey.
    public static func bundled(anchor: @escaping @MainActor () -> ASPresentationAnchor = HostedPasskeyAuthorizer.keyWindow) -> HostedPasskeyAuthorizer? {
        guard let relyingPartyID = CentralServerConfiguration.bundledPasskeyRelyingPartyID else { return nil }
        #if os(macOS)
        guard signedForWebCredentials(relyingPartyID) else { return nil }
        #endif
        return HostedPasskeyAuthorizer(relyingPartyID: relyingPartyID, anchor: anchor)
    }

    #if os(macOS)
    /// Whether this process is signed with `webcredentials:<relyingPartyID>` in its associated domains.
    static func signedForWebCredentials(_ relyingPartyID: String) -> Bool {
        guard let task = SecTaskCreateFromSelf(nil),
              let value = SecTaskCopyValueForEntitlement(task, "com.apple.developer.associated-domains" as CFString, nil),
              let domains = value as? [String]
        else { return false }
        return domains.contains("webcredentials:" + relyingPartyID)
    }
    #endif

    public func assert(_ options: HostedPasskeyRequestOptions) async throws -> HostedPasskeyAssertion {
        guard let credential = try await perform(try assertionRequest(options), autoFill: false) else { throw HostedPasskeyError.failed }
        return try assertion(from: credential)
    }

    #if os(iOS)
    public var offersAutoFill: Bool { true }
    #else
    public var offersAutoFill: Bool { false }
    #endif

    public func assertWithAutoFill(_ options: HostedPasskeyRequestOptions) async throws -> HostedPasskeyAssertion? {
        guard offersAutoFill else { throw HostedPasskeyError.failed }
        let request = try assertionRequest(options)
        guard let credential = try await perform(request, autoFill: true, expiresAfter: Self.autoFillLifetime(options.timeout)) else { return nil }
        return try assertion(from: credential)
    }

    /// How long an AutoFill request waits on one challenge: Central's timeout, less a margin for the finish to reach
    /// it in time, and never under 20 seconds.
    nonisolated static func autoFillLifetime(_ timeout: TimeInterval) -> Duration {
        .seconds(max(timeout - 15, 20))
    }

    /// The assertion request both ways share: the build's relying party only, discoverable credentials (an empty
    /// allow-list, so no address is typed), user verification required.
    private func assertionRequest(_ options: HostedPasskeyRequestOptions) throws -> ASAuthorizationRequest {
        guard options.rpID == relyingPartyID else { throw HostedPasskeyError.wrongRelyingParty }
        let provider = ASAuthorizationPlatformPublicKeyCredentialProvider(relyingPartyIdentifier: relyingPartyID)
        let request = provider.createCredentialAssertionRequest(challenge: options.challenge)
        request.userVerificationPreference = .required
        return request
    }

    private func assertion(from credential: ASAuthorizationCredential) throws -> HostedPasskeyAssertion {
        guard let assertion = credential as? ASAuthorizationPlatformPublicKeyCredentialAssertion,
              let signature = assertion.signature, let authenticatorData = assertion.rawAuthenticatorData, let userID = assertion.userID
        else { throw HostedPasskeyError.failed }
        return HostedPasskeyAssertion(
            credentialID: assertion.credentialID, clientDataJSON: assertion.rawClientDataJSON,
            authenticatorData: authenticatorData, signature: signature, userHandle: userID
        )
    }

    public func register(_ options: HostedPasskeyCreationOptions) async throws -> HostedPasskeyRegistration {
        guard options.rpID == relyingPartyID else { throw HostedPasskeyError.wrongRelyingParty }
        let provider = ASAuthorizationPlatformPublicKeyCredentialProvider(relyingPartyIdentifier: relyingPartyID)
        let request = provider.createCredentialRegistrationRequest(challenge: options.challenge, name: options.userName, userID: options.userHandle)
        request.userVerificationPreference = .required
        request.attestationPreference = .none
        request.excludedCredentials = options.excludeCredentials.map { ASAuthorizationPlatformPublicKeyCredentialDescriptor(credentialID: $0) }
        let credential = try await perform(request, autoFill: false)
        guard let registration = credential as? ASAuthorizationPlatformPublicKeyCredentialRegistration,
              let attestation = registration.rawAttestationObject
        else { throw HostedPasskeyError.failed }
        // A platform passkey: on this device, and across devices through the phone (iCloud Keychain).
        return HostedPasskeyRegistration(credentialID: registration.credentialID, clientDataJSON: registration.rawClientDataJSON, attestationObject: attestation, transports: ["hybrid", "internal"])
    }

    public func reportUnknown(credentialID: Data) {
        let relyingPartyID = relyingPartyID
        Task { try? await ASCredentialUpdater().reportUnknownPublicKeyCredential(relyingPartyIdentifier: relyingPartyID, credentialID: credentialID) }
    }

    /// Runs `request` modally, or as an AutoFill-assisted request (suggestions on the focused `.username` field).
    /// Cancelling the calling task cancels the controller, which answers `.canceled`. With `expiresAfter`, the
    /// request is withdrawn after that long and answers nil.
    private func perform(_ request: ASAuthorizationRequest, autoFill: Bool, expiresAfter: Duration? = nil) async throws -> ASAuthorizationCredential? {
        let delegate = Delegate(anchor: anchor())
        let controller = ASAuthorizationController(authorizationRequests: [request])
        controller.delegate = delegate
        controller.presentationContextProvider = delegate
        let running = Running(controller)
        let expiry = expiresAfter.map { lifetime in
            Task { @MainActor in
                try? await Task.sleep(for: lifetime)
                guard !Task.isCancelled else { return }
                running.expired = true
                running.controller.cancel()
            }
        }
        defer { expiry?.cancel() }
        do {
            let authorization: ASAuthorization = try await withTaskCancellationHandler {
                try await withCheckedThrowingContinuation { continuation in
                    guard !Task.isCancelled else { return continuation.resume(throwing: CancellationError()) }
                    delegate.continuation = continuation
                    #if os(iOS)
                    if autoFill { return controller.performAutoFillAssistedRequests() }
                    #endif
                    controller.performRequests()
                }
            } onCancel: {
                Task { @MainActor in running.controller.cancel() }
            }
            _ = delegate
            return authorization.credential
        } catch let error as ASAuthorizationError where error.code == .canceled {
            if running.expired { return nil }
            throw HostedPasskeyError.cancelled
        } catch is CancellationError {
            throw HostedPasskeyError.cancelled
        } catch {
            throw HostedPasskeyError.failed
        }
    }

    public static func keyWindow() -> ASPresentationAnchor {
        #if canImport(UIKit)
        let scenes = UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }
        return scenes.flatMap(\.windows).first(where: \.isKeyWindow) ?? scenes.first.map { UIWindow(windowScene: $0) } ?? ASPresentationAnchor()
        #else
        return NSApplication.shared.keyWindow ?? NSApplication.shared.windows.first ?? ASPresentationAnchor()
        #endif
    }

    /// The running controller, for the cancellation handler (which may run on any thread; it cancels on the main
    /// actor) and the expiry. `expired` is read and written on the main actor only.
    private final class Running: @unchecked Sendable {
        let controller: ASAuthorizationController
        var expired = false
        init(_ controller: ASAuthorizationController) { self.controller = controller }
    }

    private final class Delegate: NSObject, ASAuthorizationControllerDelegate, ASAuthorizationControllerPresentationContextProviding {
        let anchor: ASPresentationAnchor
        var continuation: CheckedContinuation<ASAuthorization, Error>?

        init(anchor: ASPresentationAnchor) { self.anchor = anchor }

        func authorizationController(controller: ASAuthorizationController, didCompleteWithAuthorization authorization: ASAuthorization) {
            continuation?.resume(returning: authorization)
            continuation = nil
        }

        func authorizationController(controller: ASAuthorizationController, didCompleteWithError error: Error) {
            continuation?.resume(throwing: error)
            continuation = nil
        }

        func presentationAnchor(for controller: ASAuthorizationController) -> ASPresentationAnchor { anchor }
    }
}
