import Combine
import Foundation
import os
import PlainpostAccountProtocol
import PlainpostAccountRuntime

private let hostedSignInLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "hosted-sign-in")

/// The hosted sign-in sheet both apps show (email-passkey sign-in design §8): Sign in with Apple, an emailed
/// 8-digit code, or a passkey (the button, or a suggestion on the email field: AutoFill, #99); then, after a sign-in that made the account, the offer to add a passkey (Q4). Its
/// steps follow `HostedSignInFlow`, the table Protocol/hosted-session-v1 pins.
///
/// Why this isn't a core state machine (CLAUDE.md): Central owns every persisted and retried state (the
/// challenge, its tries and expiry, the ticket, holds, sessions); this model keeps nothing but the session
/// `HostedCentralClient` already stores, spans no process and has no Direct/Node branch.
///
/// `purpose` `.stepUp` is a fresh strong sign-in for a gated change, `.recentSignIn` a fresh sign-in of any kind
/// (adding a passkey: Central gates it on how recent the sign-in is, not how strong); neither creates an account
/// or offers a passkey, and both end as soon as Central answers a session. Logs carry steps and problem codes only.
///
/// `account` is the account the change started on (review B1): a session for another account, or a step-up that
/// isn't strong, is refused before the client saves it, so the stored session stays; another account ends the
/// sheet with `.otherAccount` and its notice, and the change isn't resumed.
@MainActor
public final class HostedSignInModel: ObservableObject, Identifiable {
    public enum Purpose: Equatable, Sendable { case signIn, stepUp, recentSignIn }
    public enum Outcome: Equatable, Sendable {
        case signedIn(HostedSession)
        case cancelled
        /// Another account signed in: nothing was kept, and the notice says which account is (or was) signed in.
        case otherAccount(notice: String)
    }

    public struct Dependencies {
        public var central: any HostedCentralServing
        public var platform: AccountPlatform
        /// Sign in with Apple with this nonce; the identity token.
        public var appleSignIn: @MainActor (Data) async throws -> String
        /// Nil in a build that names no passkey relying party: no passkey button and no offer.
        public var passkeys: (any HostedPasskeyAuthorizing)?

        public init(central: any HostedCentralServing, platform: AccountPlatform, appleSignIn: @escaping @MainActor (Data) async throws -> String, passkeys: (any HostedPasskeyAuthorizing)?) {
            self.central = central
            self.platform = platform
            self.appleSignIn = appleSignIn
            self.passkeys = passkeys
        }
    }

    public nonisolated let id = UUID()
    public let purpose: Purpose
    /// Whether the sheet offers an email code: always to sign in (or sign in recently); to step up only on an
    /// account with neither a passkey nor Apple (where a code is a strong sign-in), and no more once a code
    /// answered a standard session.
    @Published public private(set) var offersEmail: Bool
    /// The account a sign-in here must be (nil: any).
    public let account: HostedSignInAccount?
    public var offersPasskey: Bool { dependencies.passkeys != nil }

    @Published public private(set) var step: HostedSignInStep = .choose
    @Published public private(set) var message: String?
    @Published public private(set) var working = false
    @Published public var address = ""
    @Published public var code = ""
    /// The masked address the code went to.
    @Published public private(set) var sentTo: String?
    /// The address an email code signed in with, for the warning address's prefill (§8).
    public private(set) var provenAddress: String?

    private let dependencies: Dependencies
    private var challenge: HostedEmailSignInChallenge?
    private var noAccount: HostedEmailSignInNoAccount?
    /// The code that proved the address, for Create account.
    private var provenCode: String?
    private var session: HostedSession?
    private var outcome: Outcome?
    private var waiters: [CheckedContinuation<Outcome, Never>] = []
    /// Passkey AutoFill (#99): whether the email field is up and wants suggestions, and the request running for it.
    private var autoFillWanted = false
    private var autoFillTask: Task<Void, Never>?
    private var autoFillID: UUID?

    public init(purpose: Purpose = .signIn, offersEmail: Bool = true, account: HostedSignInAccount? = nil, dependencies: Dependencies) {
        self.purpose = purpose
        self.offersEmail = purpose != .stepUp || offersEmail
        self.account = account
        self.dependencies = dependencies
        switch purpose {
        case .signIn: break
        case .stepUp: message = HostedSignInCopy.stepUp
        case .recentSignIn: message = HostedSignInCopy.recentSignIn
        }
    }

    /// What Central's session must be to be kept: the starting account's, and strong for a step-up.
    private var requirement: HostedSessionRequirement? {
        guard account != nil || purpose == .stepUp else { return nil }
        return HostedSessionRequirement(accountID: account?.accountID, strong: purpose == .stepUp)
    }

    /// The sheet's end: a session, or closed without one.
    public func result() async -> Outcome {
        if let outcome { return outcome }
        return await withCheckedContinuation { waiters.append($0) }
    }

    public var isFinished: Bool { outcome != nil }

    // MARK: Choose

    public func signInWithApple() async {
        guard begin() else { return }
        defer { ended() }
        let from = step
        for attempt in 0 ..< 2 {
            do {
                let challenge = try await dependencies.central.beginAppleSignIn(platform: dependencies.platform)
                let token = try await dependencies.appleSignIn(challenge.nonce)
                let session = try await dependencies.central.finishAppleSignIn(challengeID: challenge.challengeID, identityToken: token, requiring: requirement)
                return signedIn(session, from: from)
            } catch let mismatch as HostedSessionMismatch {
                return await mismatched(mismatch)
            } catch HostedCentralError.refused(.appleRefused) where attempt == 0 {
                // A stale or replayed token: one fresh sign-in.
                hostedSignInLogger.info("hosted_sign_in_refused provider=apple")
                continue
            } catch {
                return failed(error, at: from == .noAccount ? .choose : from, provider: "apple")
            }
        }
    }

    public func continueWithEmail() async {
        guard offersEmail else { return }
        let typed = address.trimmingCharacters(in: .whitespacesAndNewlines)
        guard HostedSignInText.isValidAddress(typed) else {
            message = HostedSignInCopy.checkAddress
            return
        }
        // The email code path: the field's passkey suggestions go (they come back at the choice).
        guard begin() else { return }
        defer { ended() }
        await sendCode(to: typed, from: .choose)
    }

    public func signInWithPasskey() async {
        guard let passkeys = dependencies.passkeys, begin() else { return }
        defer { ended() }
        let options: HostedPasskeyRequestOptions
        let assertion: HostedPasskeyAssertion
        do {
            options = try await dependencies.central.beginPasskeySignIn(platform: dependencies.platform)
            assertion = try await passkeys.assert(options)
        } catch {
            return failed(error, at: .choose, provider: "passkey")
        }
        await finishPasskeySignIn(options, assertion)
    }

    /// A passkey's assertion, from the button or AutoFill, to Central: the same account binding (`requirement`) and
    /// strong-session rule either way.
    private func finishPasskeySignIn(_ options: HostedPasskeyRequestOptions, _ assertion: HostedPasskeyAssertion) async {
        do {
            let session = try await dependencies.central.finishPasskeySignIn(challengeID: options.challengeID, assertion: assertion, requiring: requirement)
            signedIn(session, from: .choose)
        } catch let mismatch as HostedSessionMismatch {
            await mismatched(mismatch)
        } catch {
            // `sign_in_refused` names nothing: an unknown credential, but also a passkey on its recovery hold or an
            // expired challenge. The credential is never reported unknown on it, or the password manager would
            // hide a passkey that works (review B2); the sheet offers email.
            failed(error, at: .choose, provider: "passkey")
        }
    }

    // MARK: Passkey AutoFill (#99)

    /// Whether the email field is offering passkey suggestions now.
    public var isPasskeyAutoFillRunning: Bool { autoFillTask != nil }

    /// Whether the email field suggests passkeys: a build with passkeys on a platform with AutoFill-assisted
    /// requests (the iPhone; macOS has none, so the Mac signs in with the button).
    public var offersPasskeyAutoFill: Bool { dependencies.passkeys?.offersAutoFill == true }

    /// The email field appeared: the system suggests this build's passkeys on it (an AutoFill-assisted request on a
    /// Central challenge, as the button's) while the choice is shown. One picked there signs in exactly as the
    /// button does. The request stops while another way runs (Apple, the button, an email code) and comes back at
    /// the choice; `endPasskeyAutoFill` (the field went) and the sheet's end stop it. A build without passkeys, or a
    /// platform without AutoFill-assisted requests (`offersPasskeyAutoFill`), has none.
    public func beginPasskeyAutoFill() {
        autoFillWanted = true
        resumePasskeyAutoFill()
    }

    /// The email field went: no more suggestions.
    public func endPasskeyAutoFill() {
        autoFillWanted = false
        stopPasskeyAutoFill()
    }

    private func resumePasskeyAutoFill() {
        guard autoFillWanted, autoFillTask == nil, let passkeys = dependencies.passkeys, passkeys.offersAutoFill, offersEmail, step == .choose,
              !working, outcome == nil
        else { return }
        let id = UUID()
        autoFillID = id
        autoFillTask = Task { [weak self] in await self?.runPasskeyAutoFill(passkeys, id: id) }
    }

    private func stopPasskeyAutoFill() {
        autoFillTask?.cancel()
        autoFillTask = nil
        autoFillID = nil
    }

    private func runPasskeyAutoFill(_ passkeys: any HostedPasskeyAuthorizing, id: UUID) async {
        defer { if autoFillID == id { autoFillTask = nil; autoFillID = nil } }
        while !Task.isCancelled {
            let options: HostedPasskeyRequestOptions
            let picked: HostedPasskeyAssertion?
            do {
                options = try await dependencies.central.beginPasskeySignIn(platform: dependencies.platform)
                try Task.checkCancellation()
                picked = try await passkeys.assertWithAutoFill(options)
            } catch {
                // Withdrawn (the sheet moved on), or the suggestions can't be offered (Central away, no passkey
                // support): quietly none; the button is still the way in.
                if !Task.isCancelled, !(error is CancellationError), (error as? HostedPasskeyError) != .cancelled {
                    hostedSignInLogger.info("hosted_passkey_autofill_ended code=\(HostedSignInFlow.answer(for: error), privacy: .public)")
                }
                return
            }
            // The challenge ran out unused: a fresh one.
            guard let assertion = picked else { continue }
            guard !Task.isCancelled, autoFillID == id else { return }
            // This request is done: detach it first, so the action's start doesn't cancel the sign-in it runs.
            autoFillTask = nil
            autoFillID = nil
            guard begin() else { return }
            hostedSignInLogger.info("hosted_passkey_autofill_picked")
            await finishPasskeySignIn(options, assertion)
            ended()
            return
        }
    }

    // MARK: Code

    public func submitCode() async {
        guard step == .code, let challenge else { return }
        guard let normalized = HostedSignInText.normalizedCode(code) else {
            message = HostedSignInCopy.codeInvalid
            return
        }
        guard begin() else { return }
        defer { ended() }
        do {
            switch try await dependencies.central.finishEmailSignIn(challengeID: challenge.challengeID, code: normalized, createTicket: nil, requiring: requirement) {
            case .session(let session):
                signedIn(session, from: .code)
            case .noAccount(let answer):
                guard purpose == .signIn else {
                    // A step-up never makes an account.
                    return show(.choose, HostedSignInCopy.noAccount)
                }
                noAccount = answer
                provenCode = normalized
                apply(.code, answer: HostedSignInFlow.noAccountAnswer)
            }
        } catch let mismatch as HostedSessionMismatch {
            await mismatched(mismatch)
        } catch {
            failed(error, at: .code, provider: "email")
        }
    }

    /// A new code to the same address (the older one stops working).
    public func sendNewCode() async {
        guard step == .code || step == .noAccount, let address = lastAddress, begin() else { return }
        defer { ended() }
        await sendCode(to: address, from: .choose)
    }

    /// Back to the choice, keeping the address typed.
    public func useAnotherWay() {
        guard !working else { return }
        challenge = nil
        noAccount = nil
        provenCode = nil
        code = ""
        show(.choose, nil)
        resumePasskeyAutoFill()
    }

    // MARK: No account

    public func createAccount() async {
        guard step == .noAccount, let challenge, let noAccount, let provenCode, begin() else { return }
        defer { ended() }
        do {
            switch try await dependencies.central.finishEmailSignIn(challengeID: challenge.challengeID, code: provenCode, createTicket: noAccount.ticket) {
            case .session(let session): signedIn(session, from: .noAccount)
            case .noAccount: failed(HostedCentralError.untrusted, at: .noAccount, provider: "email")
            }
        } catch {
            failed(error, at: .noAccount, provider: "email")
        }
    }

    // MARK: Offer a passkey

    public func addPasskey() async {
        guard step == .offerPasskey, let passkeys = dependencies.passkeys, begin() else { return }
        defer { ended() }
        do {
            let options = try await dependencies.central.beginPasskeyRegistration()
            let registration = try await passkeys.register(options)
            _ = try await dependencies.central.finishPasskeyRegistration(challengeID: options.challengeID, registration: registration)
            hostedSignInLogger.info("hosted_passkey_added")
            apply(.offerPasskey, answer: HostedSignInFlow.methodsAnswer)
        } catch {
            hostedSignInLogger.info("hosted_passkey_offer_ended code=\(HostedSignInFlow.answer(for: error), privacy: .public)")
            apply(.offerPasskey, answer: HostedSignInFlow.answer(for: error))
        }
    }

    public func skipPasskey() {
        guard step == .offerPasskey, !working else { return }
        apply(.offerPasskey, answer: HostedSignInFlow.cancelledAnswer)
    }

    /// The sheet closed: signed in when a session came (the passkey offer is skippable), else cancelled.
    public func cancel() {
        finish(session.map(Outcome.signedIn) ?? .cancelled)
    }

    // MARK: Helpers

    /// The address the last code went to, for Send a new code.
    private var lastAddress: String?

    /// Starts an action: nothing else runs meanwhile, the passkey suggestions included.
    private func begin() -> Bool {
        guard !working, outcome == nil else { return false }
        working = true
        message = nil
        stopPasskeyAutoFill()
        return true
    }

    /// An action ended: back at the choice, the email field's passkey suggestions come back.
    private func ended() {
        working = false
        resumePasskeyAutoFill()
    }

    /// `from` is the step whose table row the challenge answer follows (`choose` → `code`).
    private func sendCode(to typed: String, from: HostedSignInStep) async {
        do {
            let challenge = try await dependencies.central.beginEmailSignIn(platform: dependencies.platform, address: typed)
            self.challenge = challenge
            lastAddress = typed
            noAccount = nil
            provenCode = nil
            code = ""
            sentTo = HostedSignInText.maskedAddress(typed)
            apply(from, answer: HostedSignInFlow.emailChallengeAnswer)
        } catch {
            // A new code asked for from the code step stays there; anything else is back at the choice.
            failed(error, at: step == .code ? .code : .choose, provider: "email")
        }
    }

    private func signedIn(_ session: HostedSession, from: HostedSignInStep) {
        self.session = session
        if from == .code || from == .noAccount { provenAddress = lastAddress }
        hostedSignInLogger.info("hosted_signed_in provider=\(session.provider, privacy: .public) created=\(session.accountCreated, privacy: .public)")
        guard purpose == .signIn else { return finish(.signedIn(session)) }
        var next = HostedSignInFlow.next(from: from, answer: HostedSignInFlow.sessionAnswer, accountCreated: session.accountCreated)
        // A build without passkeys has nothing to offer.
        if next.step == .offerPasskey, !offersPasskey { next = (.done, nil) }
        show(next.step, next.message)
    }

    /// Central answered a session the requirement refused; the client kept none of it. Another account ends the
    /// sheet and its change; a sign-in that isn't strong enough leaves the choice, without email.
    private func mismatched(_ mismatch: HostedSessionMismatch) async {
        switch mismatch {
        case .otherAccount:
            hostedSignInLogger.info("hosted_sign_in_other_account purpose=\(String(describing: self.purpose), privacy: .public)")
            let notice = HostedSignInCopy.otherAccount(account?.label, stillSignedIn: await dependencies.central.hasSession())
            message = notice
            finish(.otherAccount(notice: notice))
        case .notStrong:
            hostedSignInLogger.info("hosted_step_up_not_strong")
            offersEmail = false
            challenge = nil
            code = ""
            show(.choose, HostedSignInCopy.stepUpNotStrong)
        }
    }

    private func failed(_ error: Error, at step: HostedSignInStep, provider: String) {
        let answer = HostedSignInFlow.answer(for: error)
        hostedSignInLogger.info("hosted_sign_in_failed provider=\(provider, privacy: .public) code=\(answer, privacy: .public)")
        apply(step, answer: answer)
    }

    private func apply(_ step: HostedSignInStep, answer: String) {
        let next = HostedSignInFlow.next(from: step, answer: answer)
        show(next.step, next.message)
    }

    private func show(_ next: HostedSignInStep, _ template: String?) {
        if next == .choose {
            challenge = nil
            noAccount = nil
            provenCode = nil
        }
        step = next
        message = HostedSignInFlow.message(template, address: sentTo)
        if next == .done, let session { finish(.signedIn(session)) }
    }

    private func finish(_ value: Outcome) {
        guard outcome == nil else { return }
        outcome = value
        autoFillWanted = false
        stopPasskeyAutoFill()
        if case .signedIn = value { step = .done }
        let waiting = waiters
        waiters = []
        waiting.forEach { $0.resume(returning: value) }
    }
}
