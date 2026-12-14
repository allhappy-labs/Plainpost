import Combine
import Foundation
import os
import PlainpostAccountProtocol
import PlainpostAccountRuntime

private let signInMethodsLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "hosted-sign-in")

/// Settings › Plainpost Sync › Sign-in methods, on both apps (email-passkey sign-in design §4, §8): the account's
/// ways in, adding a passkey, linking Apple or an email address, removing one (never the last), and the 24-hour
/// recovery hold of a passkey added from an email-only sign-in, cancellable from a strong session. Every answer
/// follows `HostedSignInFlow`'s `methods` row; a change that needs a fresh strong sign-in steps up (Apple or a
/// passkey) once and is asked again. Central owns every state; this keeps the last list it answered.
@MainActor
public final class HostedSignInMethodsModel: ObservableObject {
    public struct Dependencies {
        public var central: @MainActor () -> (any HostedCentralServing)?
        public var platform: AccountPlatform
        public var appleSignIn: @MainActor (Data) async throws -> String
        public var passkeys: (any HostedPasskeyAuthorizing)?
        /// A sign-in sheet of this purpose, bound to that account (`PlainpostSyncModel.requestSignIn`).
        public var signIn: HostedSignInGate.SignIn
        /// The account signed in now, read as a change starts (`PlainpostSyncModel.signInAccount`).
        public var account: @MainActor () async -> HostedSignInAccount?
        public var now: @MainActor () -> Date

        public init(
            central: @escaping @MainActor () -> (any HostedCentralServing)?, platform: AccountPlatform,
            appleSignIn: @escaping @MainActor (Data) async throws -> String, passkeys: (any HostedPasskeyAuthorizing)?,
            signIn: @escaping HostedSignInGate.SignIn, account: @escaping @MainActor () async -> HostedSignInAccount? = { nil },
            now: @escaping @MainActor () -> Date = Date.init
        ) {
            self.central = central
            self.platform = platform
            self.appleSignIn = appleSignIn
            self.passkeys = passkeys
            self.signIn = signIn
            self.account = account
            self.now = now
        }
    }

    /// Linking an email address: the address, then its code.
    public enum EmailLink: Equatable, Sendable {
        case address
        case code(challengeID: String)
    }

    @Published public private(set) var methods: HostedSignInMethods?
    @Published public private(set) var message: String?
    @Published public private(set) var working = false
    @Published public private(set) var emailLink: EmailLink?
    @Published public var emailAddress = ""
    @Published public var emailCode = ""
    /// The masked address the link's code went to.
    @Published public private(set) var emailSentTo: String?

    private let dependencies: Dependencies

    public init(dependencies: Dependencies) {
        self.dependencies = dependencies
    }

    public var offersPasskey: Bool { dependencies.passkeys != nil }
    public var hasApple: Bool { methods?.identities.contains { $0.provider == HostedSyncWire.providerApple } ?? false }
    public var email: HostedSignInMethods.Identity? { methods?.identities.first { $0.provider == HostedSyncWire.providerEmail } }

    /// Passkeys still on their recovery hold, for the banner.
    public var heldPasskeys: [HostedSignInMethods.Passkey] {
        let now = dependencies.now()
        return methods?.passkeys.filter { ($0.holdUntil ?? .distantPast) > now } ?? []
    }

    /// Central's rule for a removal (`RemoveMethod`, §4): never the last usable way in, nor the last strong one
    /// (Apple or a passkey off its hold) while only an email address would remain. A held passkey can always go.
    /// Nil when it may go; otherwise the words, naming what to add first (review S3).
    public func removalBlocker(identity: HostedSignInMethods.Identity) -> String? {
        blocker(removing: identity.provider, id: identity.id, strong: identity.provider == HostedSyncWire.providerApple)
    }

    public func removalBlocker(passkey: HostedSignInMethods.Passkey) -> String? {
        if isHeld(passkey) { return nil }
        return blocker(removing: HostedSyncWire.providerPasskey, id: passkey.id, strong: true)
    }

    public func canRemove(identity: HostedSignInMethods.Identity) -> Bool { removalBlocker(identity: identity) == nil }
    public func canRemove(passkey: HostedSignInMethods.Passkey) -> Bool { removalBlocker(passkey: passkey) == nil }

    private func isHeld(_ passkey: HostedSignInMethods.Passkey) -> Bool { (passkey.holdUntil ?? .distantPast) > dependencies.now() }

    private func blocker(removing provider: String, id: String, strong: Bool) -> String? {
        guard let methods else { return nil }
        let identities = methods.identities.filter { $0.id != id }
        let passkeys = methods.passkeys.filter { $0.id != id && !isHeld($0) }
        let remaining = identities.count + passkeys.count
        let strongLeft = identities.filter { $0.provider == HostedSyncWire.providerApple }.count + passkeys.count
        guard remaining == 0 || (strong && strongLeft == 0) else { return nil }
        // What can be added: another passkey (where this build makes them), Apple unless the account has it, and
        // (for the last way in) an email address unless it has one. Only a strong one stands in for a strong one.
        var additions: [String] = []
        if offersPasskey { additions.append(provider == HostedSyncWire.providerPasskey ? "another passkey" : "a passkey") }
        if !hasApple { additions.append(HostedSignInCopy.signInWithApple) }
        if remaining == 0, email == nil { additions.append("an email address") }
        return HostedSignInCopy.addBeforeRemoving(additions)
    }

    // MARK: Reading

    /// Without a session it asks nothing (it never prompts by itself).
    public func load() async {
        guard let central = dependencies.central(), await central.hasSession() else {
            methods = nil
            return
        }
        do {
            methods = try await central.signInMethods()
        } catch {
            // Central without email and passkey sign-in: the section stays away.
            if case HostedCentralError.refused(.notFound) = error { methods = nil; return }
            signInMethodsLogger.info("hosted_sign_in_methods_unreadable code=\(HostedSignInFlow.answer(for: error), privacy: .public)")
        }
    }

    // MARK: Changes

    /// Central gates adding a passkey on a recent sign-in of any kind (a standard one adds it on its recovery
    /// hold), so a sign-in that has aged steps up with any way in, an email code included (review S2).
    public func addPasskey() async {
        guard let passkeys = dependencies.passkeys else { return }
        await change(stepUp: .recentSignIn) { central in
            let options = try await central.beginPasskeyRegistration()
            let registration = try await passkeys.register(options)
            return try await central.finishPasskeyRegistration(challengeID: options.challengeID, registration: registration)
        }
    }

    public func linkApple() async {
        await change { [dependencies] central in
            let challenge = try await central.beginAppleLink(platform: dependencies.platform)
            let token = try await dependencies.appleSignIn(challenge.nonce)
            return try await central.finishAppleLink(challengeID: challenge.challengeID, identityToken: token)
        }
    }

    public func remove(identity: HostedSignInMethods.Identity) async {
        await change { try await $0.removeIdentity(id: identity.id) }
    }

    public func remove(passkey: HostedSignInMethods.Passkey) async {
        await change { try await $0.removePasskey(id: passkey.id) }
    }

    /// The recovery hold's Cancel: the held passkey goes.
    public func cancelHold(_ passkey: HostedSignInMethods.Passkey) async {
        await change { try await $0.cancelRecoveryHold(passkeyID: passkey.id) }
    }

    // MARK: Linking an email address

    public func startEmailLink() {
        guard !working else { return }
        emailLink = .address
        emailAddress = ""
        emailCode = ""
        message = nil
    }

    public func cancelEmailLink() {
        emailLink = nil
        emailCode = ""
        message = nil
    }

    public func sendEmailLinkCode() async {
        let typed = emailAddress.trimmingCharacters(in: .whitespacesAndNewlines)
        guard HostedSignInText.isValidAddress(typed) else {
            message = HostedSignInCopy.checkAddress
            return
        }
        await run { [dependencies] central in
            let challenge = try await central.beginEmailLink(platform: dependencies.platform, address: typed)
            self.emailLink = .code(challengeID: challenge.challengeID)
            self.emailCode = ""
            self.emailSentTo = HostedSignInText.maskedAddress(typed)
            return HostedSignInFlow.emailChallengeAnswer
        }
    }

    public func verifyEmailLink() async {
        guard case .code(let challengeID) = emailLink else { return }
        guard let code = HostedSignInText.normalizedCode(emailCode) else {
            message = HostedSignInCopy.codeInvalid
            return
        }
        // The code was asked for from this session within its sign-in window; a sign-in since makes another
        // session, which can't finish it: after one, the link starts again at Send code (review S2).
        await change(afterSignIn: { [weak self] in
            self?.emailLink = .address
            self?.emailCode = ""
            return HostedSignInCopy.sendLinkCodeAgain
        }) { try await $0.finishEmailLink(challengeID: challengeID, code: code) }
        if message == nil { emailLink = nil }
    }

    // MARK: Helpers

    /// A change that answers the methods.
    private func change(
        stepUp: HostedSignInModel.Purpose = .stepUp, afterSignIn: (@MainActor () -> String)? = nil,
        _ request: @escaping @MainActor (any HostedCentralServing) async throws -> HostedSignInMethods
    ) async {
        await run(stepUp: stepUp, afterSignIn: afterSignIn) { central in
            self.methods = try await request(central)
            return HostedSignInFlow.methodsAnswer
        }
    }

    /// One request and its answer through the `methods` row; a step-up (`stepUp`, or signing in again) and one
    /// more try when Central asks for it, on the account signed in when the change started (review B1).
    /// `afterSignIn` replaces that try: it resets the change and gives its words.
    private func run(
        stepUp: HostedSignInModel.Purpose = .stepUp, afterSignIn: (@MainActor () -> String)? = nil,
        _ request: @escaping @MainActor (any HostedCentralServing) async throws -> String
    ) async {
        guard !working, let central = dependencies.central() else { return }
        working = true
        defer { working = false }
        message = nil
        let account = await dependencies.account()
        var steppedUp = false
        while true {
            let answer: String
            do {
                answer = try await request(central)
            } catch {
                if let notice = HostedSignInGate.notice(for: error) {
                    message = notice
                    return
                }
                answer = HostedSignInFlow.answer(for: error)
            }
            var next = HostedSignInFlow.next(from: .methods, answer: answer)
            if next.step == .stepUp, !steppedUp {
                steppedUp = true
                let purpose: HostedSignInModel.Purpose = answer == HostedProblemCode.unauthenticated.rawValue ? .signIn : stepUp
                switch await dependencies.signIn(purpose, account) {
                case .signedIn:
                    signInMethodsLogger.info("hosted_sign_in_methods_stepped_up")
                    if let afterSignIn {
                        message = afterSignIn()
                        return
                    }
                    continue
                case .otherAccount(let notice):
                    message = notice
                    return
                case .cancelled:
                    next = HostedSignInFlow.next(from: .stepUp, answer: HostedSignInFlow.cancelledAnswer)
                }
            } else if next.step == .stepUp, stepUp == .recentSignIn, answer == HostedProblemCode.recentSignInRequired.rawValue {
                // Any fresh sign-in would do here, not only a passkey or Apple.
                next.message = HostedSignInCopy.recentSignIn
            }
            if answer != HostedSignInFlow.methodsAnswer, answer != HostedSignInFlow.emailChallengeAnswer {
                signInMethodsLogger.info("hosted_sign_in_methods_refused code=\(answer, privacy: .public)")
            }
            message = HostedSignInFlow.message(next.message, address: emailSentTo)
            return
        }
    }
}
