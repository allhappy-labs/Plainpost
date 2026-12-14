import Foundation
import PlainpostAccountProtocol
import XCTest
@testable import PlainpostAccountRuntime
@testable import PlainpostUI

/// The shared sign-in sheet (`HostedSignInModel`) and Settings › Sign-in methods (`HostedSignInMethodsModel`),
/// one test for both apps: the steps Protocol/hosted-session-v1 pins, the passkey offer after a sign-in that made
/// the account (Q4), asking before creating one (Q6), step-up, and the errors' words.
@MainActor
final class HostedSignInModelTests: XCTestCase {
    nonisolated static let challengeID = "0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b"
    nonisolated static let ticket = "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA"

    nonisolated static func session(provider: String = "email", created: Bool = false, assurance: HostedSessionAssurance = .strong) -> HostedSession {
        HostedSession(sessionToken: "s", expiresAt: Date().addingTimeInterval(3600), refreshToken: "r", refreshExpiresAt: Date().addingTimeInterval(86400), strongAuthAt: Date(), provider: provider, accountID: "2d3e4f5a-6b7c-4d8e-9fa0-b1c2d3e4f5a6", assurance: assurance, accountCreated: created)
    }

    nonisolated static let options = HostedPasskeyRequestOptions(challengeID: challengeID, challenge: Data(repeating: 9, count: 32), rpID: "plainpost.dev", timeout: 300)
    nonisolated static let creation = HostedPasskeyCreationOptions(challengeID: challengeID, challenge: Data(repeating: 9, count: 32), rpID: "plainpost.dev", timeout: 300, userHandle: Data([1]), userName: "person@example.com", excludeCredentials: [])
    nonisolated static let assertion = HostedPasskeyAssertion(credentialID: Data(repeating: 1, count: 16), clientDataJSON: Data([1]), authenticatorData: Data(repeating: 2, count: 37), signature: Data([3]), userHandle: Data([4]))
    nonisolated static let registration = HostedPasskeyRegistration(credentialID: Data(repeating: 5, count: 16), clientDataJSON: Data([1]), attestationObject: Data([2]), transports: ["internal"])

    nonisolated static func methods(apple: Bool = true, passkeys: [HostedSignInMethods.Passkey] = []) -> HostedSignInMethods {
        HostedSignInMethods(
            identities: apple ? [.init(id: "2d3e4f5a-6b7c-4d8e-9fa0-b1c2d3e4f5a6", provider: "apple", label: nil, addedAt: Date(), lastUsedAt: Date())] : [],
            passkeys: passkeys, events: [])
    }

    /// Central for the sheet: each call answers the next of its queue (or a default).
    actor Central: HostedCentralServing {
        var calls: [String] = []
        var emailBegins: [Result<HostedEmailSignInChallenge, HostedCentralError>] = []
        var emailFinishes: [Result<HostedEmailSignInResult, HostedCentralError>] = []
        var passkeyFinishes: [Result<HostedSession, HostedCentralError>] = []
        var appleFinishes: [Result<HostedSession, HostedCentralError>] = []
        var changes: [Result<HostedSignInMethods, HostedCentralError>] = []
        var tickets: [String?] = []

        func set(emailBegins: [Result<HostedEmailSignInChallenge, HostedCentralError>]? = nil, emailFinishes: [Result<HostedEmailSignInResult, HostedCentralError>]? = nil, passkeyFinishes: [Result<HostedSession, HostedCentralError>]? = nil, appleFinishes: [Result<HostedSession, HostedCentralError>]? = nil, changes: [Result<HostedSignInMethods, HostedCentralError>]? = nil) {
            if let emailBegins { self.emailBegins = emailBegins }
            if let emailFinishes { self.emailFinishes = emailFinishes }
            if let passkeyFinishes { self.passkeyFinishes = passkeyFinishes }
            if let appleFinishes { self.appleFinishes = appleFinishes }
            if let changes { self.changes = changes }
        }

        private func next<T>(_ queue: inout [Result<T, HostedCentralError>], _ fallback: T) throws -> T {
            guard !queue.isEmpty else { return fallback }
            return try queue.removeFirst().get()
        }

        func beginAppleSignIn(platform: AccountPlatform) async throws -> HostedSessionChallenge {
            calls.append("apple-begin")
            return HostedSessionChallenge(challengeID: HostedSignInModelTests.challengeID, nonce: Data(repeating: 7, count: 32), expiresAt: Date())
        }
        func finishAppleSignIn(challengeID: String, identityToken: String) async throws -> HostedSession {
            calls.append("apple-finish")
            return try next(&appleFinishes, HostedSignInModelTests.session(provider: "apple"))
        }
        func beginEmailSignIn(platform: AccountPlatform, address: String) async throws -> HostedEmailSignInChallenge {
            calls.append("email-begin \(address)")
            return try next(&emailBegins, HostedEmailSignInChallenge(challengeID: HostedSignInModelTests.challengeID, expiresAt: Date(), codeLength: 8))
        }
        func finishEmailSignIn(challengeID: String, code: String, createTicket: String?) async throws -> HostedEmailSignInResult {
            calls.append("email-finish \(code)")
            tickets.append(createTicket)
            return try next(&emailFinishes, .session(HostedSignInModelTests.session()))
        }
        func beginPasskeySignIn(platform: AccountPlatform) async throws -> HostedPasskeyRequestOptions {
            calls.append("passkey-begin")
            return HostedSignInModelTests.options
        }
        func finishPasskeySignIn(challengeID: String, assertion: HostedPasskeyAssertion) async throws -> HostedSession {
            calls.append("passkey-finish")
            return try next(&passkeyFinishes, HostedSignInModelTests.session(provider: "passkey"))
        }
        func beginPasskeyRegistration() async throws -> HostedPasskeyCreationOptions {
            calls.append("register-begin")
            return HostedSignInModelTests.creation
        }
        func finishPasskeyRegistration(challengeID: String, registration: HostedPasskeyRegistration) async throws -> HostedSignInMethods {
            calls.append("register-finish")
            return try next(&changes, HostedSignInModelTests.methods())
        }
        func signInMethods() async throws -> HostedSignInMethods { HostedSignInModelTests.methods() }
        func removePasskey(id: String) async throws -> HostedSignInMethods {
            calls.append("remove-passkey")
            return try next(&changes, HostedSignInModelTests.methods())
        }
        func removeIdentity(id: String) async throws -> HostedSignInMethods {
            calls.append("remove-identity")
            return try next(&changes, HostedSignInModelTests.methods())
        }
        func cancelRecoveryHold(passkeyID: String) async throws -> HostedSignInMethods {
            calls.append("cancel-hold")
            return try next(&changes, HostedSignInModelTests.methods())
        }
        func beginEmailLink(platform: AccountPlatform, address: String) async throws -> HostedEmailSignInChallenge {
            calls.append("link-begin \(address)")
            return HostedEmailSignInChallenge(challengeID: HostedSignInModelTests.challengeID, expiresAt: Date(), codeLength: 8)
        }
        func finishEmailLink(challengeID: String, code: String) async throws -> HostedSignInMethods {
            calls.append("link-finish \(code)")
            return try next(&changes, HostedSignInModelTests.methods())
        }

        func hasSession() async -> Bool { true }
        func session() async throws -> HostedSession { HostedSignInModelTests.session() }
        func status() async throws -> HostedStatus { throw HostedCentralError.untrusted }
        func redeemInvite(_ code: String) async throws -> HostedStatus { throw HostedCentralError.untrusted }
        func createTenant(clientRequestID: UUID) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func tenant(id: String) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func eraseTenant(id: String, eraseAuthorization: Data?, deletionOrder: NodeSignedDocumentV1?) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func accessAudit(tenantID: String) async throws -> HostedAccessAudit { throw HostedCentralError.untrusted }
        func startOver(tenantID: String) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func signOut() async {}
    }

    final class Passkeys: HostedPasskeyAuthorizing {
        var assertErrors: [Error] = []
        var registerErrors: [Error] = []
        var unknown: [Data] = []
        /// AutoFill: the request waiting for a pick (`pick`, `expire`, `fail`), each request's challenge, and how many
        /// were withdrawn.
        private var pending: CheckedContinuation<HostedPasskeyAssertion?, Error>?
        var autoFillChallenges: [String] = []
        var autoFillWithdrawn = 0
        var isOfferingAutoFill: Bool { pending != nil }
        var offersAutoFill = true
        func assert(_ options: HostedPasskeyRequestOptions) async throws -> HostedPasskeyAssertion {
            if !assertErrors.isEmpty { throw assertErrors.removeFirst() }
            return HostedSignInModelTests.assertion
        }
        func assertWithAutoFill(_ options: HostedPasskeyRequestOptions) async throws -> HostedPasskeyAssertion? {
            autoFillChallenges.append(options.challengeID)
            return try await withTaskCancellationHandler {
                try await withCheckedThrowingContinuation { continuation in
                    if Task.isCancelled { return continuation.resume(throwing: HostedPasskeyError.cancelled) }
                    pending = continuation
                }
            } onCancel: {
                Task { @MainActor in self.answer(.failure(HostedPasskeyError.cancelled), withdrawn: true) }
            }
        }
        func pick() { answer(.success(HostedSignInModelTests.assertion)) }
        func expire() { answer(.success(nil)) }
        func fail(_ error: Error) { answer(.failure(error)) }
        private func answer(_ result: Result<HostedPasskeyAssertion?, Error>, withdrawn: Bool = false) {
            guard let pending else { return }
            self.pending = nil
            if withdrawn { autoFillWithdrawn += 1 }
            pending.resume(with: result)
        }
        func register(_ options: HostedPasskeyCreationOptions) async throws -> HostedPasskeyRegistration {
            if !registerErrors.isEmpty { throw registerErrors.removeFirst() }
            return HostedSignInModelTests.registration
        }
        func reportUnknown(credentialID: Data) { unknown.append(credentialID) }
    }

    /// A signed-in outcome's provider (and "created"), nil for cancelled.
    nonisolated static func signedIn(_ outcome: HostedSignInModel.Outcome) -> String? {
        guard case .signedIn(let session) = outcome else { return nil }
        return session.provider + (session.accountCreated ? " created" : "")
    }

    private var applePrompts = 0
    private var appleErrors: [Error] = []

    private func sheet(_ central: Central, purpose: HostedSignInModel.Purpose = .signIn, offersEmail: Bool = true, passkeys: Passkeys? = Passkeys()) -> HostedSignInModel {
        HostedSignInModel(purpose: purpose, offersEmail: offersEmail, dependencies: .init(central: central, platform: .ios, appleSignIn: { [unowned self] _ in
            applePrompts += 1
            if !appleErrors.isEmpty { throw appleErrors.removeFirst() }
            return "apple.token"
        }, passkeys: passkeys))
    }

    // MARK: Email

    func testAnEmailCodeSignsIn() async throws {
        let central = Central()
        let model = sheet(central)
        model.address = "  Person@Example.com "
        await model.continueWithEmail()
        XCTAssertEqual(model.step, .code)
        XCTAssertEqual(model.message, "We sent a code to p•••@example.com.")
        model.code = "1234 5678"
        await model.submitCode()
        XCTAssertEqual(model.step, .done)
        XCTAssertEqual(model.provenAddress, "Person@Example.com")
        let outcome = await model.result()
        XCTAssertEqual(Self.signedIn(outcome), "email")
        let calls = await central.calls
        XCTAssertEqual(calls, ["email-begin Person@Example.com", "email-finish 12345678"], "the address as typed (Central lower-cases it), the code normalised")
    }

    func testAnAddressThatCantBeUsedIsNeverSent() async {
        let central = Central()
        let model = sheet(central)
        model.address = "person@localhost"
        await model.continueWithEmail()
        XCTAssertEqual(model.step, .choose)
        XCTAssertEqual(model.message, "Check that address and try again.")
        let calls = await central.calls
        XCTAssertTrue(calls.isEmpty)
    }

    func testCodeErrorsKeepTheCodeStep() async {
        let central = Central()
        await central.set(emailFinishes: [.failure(.refused(.emailCodeInvalid)), .failure(.refused(.emailCodeExpired)), .failure(.refused(.rateLimited)), .failure(.unreachable(retryAfter: nil))])
        let model = sheet(central)
        model.address = "person@example.com"
        await model.continueWithEmail()
        model.code = "1234567"
        await model.submitCode()
        XCTAssertEqual(model.message, "That code doesn’t work.", "a short code is refused without sending it")
        model.code = "12345678"
        for expected in ["That code doesn’t work.", "That code has expired. Send a new one.", "Too many tries. Try again later.", "Couldn’t reach Plainpost Sync."] {
            await model.submitCode()
            XCTAssertEqual(model.step, .code)
            XCTAssertEqual(model.message, expected)
        }
        let calls = await central.calls
        XCTAssertEqual(calls.filter { $0.hasPrefix("email-finish") }.count, 4)
    }

    func testAnUnknownAddressAsksBeforeCreatingThenOffersAPasskey() async throws {
        let central = Central()
        await central.set(emailFinishes: [.success(.noAccount(HostedEmailSignInNoAccount(ticket: Self.ticket, expiresAt: Date()))), .success(.session(Self.session(created: true)))])
        let passkeys = Passkeys()
        let model = sheet(central, passkeys: passkeys)
        model.address = "new@example.com"
        await model.continueWithEmail()
        model.code = "12345678"
        await model.submitCode()
        XCTAssertEqual(model.step, .noAccount)
        XCTAssertEqual(model.message, "No Plainpost account uses this address.")
        XCTAssertFalse(model.isFinished, "nothing is created until the person says so")

        await model.createAccount()
        XCTAssertEqual(model.step, .offerPasskey)
        XCTAssertEqual(model.message, "Add a passkey so you can sign in with Face ID or Touch ID.")
        await model.addPasskey()
        XCTAssertEqual(model.step, .done)
        let outcome = await model.result()
        XCTAssertEqual(Self.signedIn(outcome), "email created")
        let calls = await central.calls
        XCTAssertEqual(calls, ["email-begin new@example.com", "email-finish 12345678", "email-finish 12345678", "register-begin", "register-finish"])
        let tickets = await central.tickets
        XCTAssertEqual(tickets, [nil, Self.ticket])
    }

    func testThePasskeyOfferIsSkippableAndAFailedOneStillSignsIn() async {
        for skip in [true, false] {
            let central = Central()
            await central.set(appleFinishes: [.success(Self.session(provider: "apple", created: true))])
            let passkeys = Passkeys()
            passkeys.registerErrors = [HostedPasskeyError.failed]
            let model = sheet(central, passkeys: passkeys)
            await model.signInWithApple()
            XCTAssertEqual(model.step, .offerPasskey, "Apple made the account: offer a passkey (Q4)")
            if skip { model.skipPasskey() } else { await model.addPasskey() }
            XCTAssertEqual(model.step, .done)
            XCTAssertTrue(model.isFinished)
        }
    }

    func testNoPasskeyOfferInABuildWithoutPasskeys() async {
        let central = Central()
        await central.set(appleFinishes: [.success(Self.session(provider: "apple", created: true))])
        let model = sheet(central, passkeys: nil)
        XCTAssertFalse(model.offersPasskey)
        await model.signInWithApple()
        XCTAssertEqual(model.step, .done)
    }

    func testAnExpiredTicketGoesBackToTheChoice() async {
        let central = Central()
        await central.set(emailFinishes: [.success(.noAccount(HostedEmailSignInNoAccount(ticket: Self.ticket, expiresAt: Date()))), .failure(.refused(.emailCodeExpired))])
        let model = sheet(central)
        model.address = "new@example.com"
        await model.continueWithEmail()
        model.code = "12345678"
        await model.submitCode()
        await model.createAccount()
        XCTAssertEqual(model.step, .choose)
        XCTAssertEqual(model.message, "That code has expired. Send a new one.")
    }

    // MARK: Passkey and Apple

    func testAPasskeySignsIn() async {
        let central = Central()
        let model = sheet(central)
        await model.signInWithPasskey()
        XCTAssertEqual(model.step, .done)
        let calls = await central.calls
        XCTAssertEqual(calls, ["passkey-begin", "passkey-finish"])
    }

    /// Review B2: `sign_in_refused` is also a passkey on its recovery hold or an expired challenge, so the
    /// credential is never reported unknown (the password manager would hide a passkey that works).
    func testARefusedPasskeyOffersEmailAndIsNeverReportedUnknown() async {
        let central = Central()
        await central.set(passkeyFinishes: [.failure(.refused(.signInRefused))])
        let passkeys = Passkeys()
        let model = sheet(central, passkeys: passkeys)
        await model.signInWithPasskey()
        XCTAssertEqual(model.step, .choose)
        XCTAssertEqual(model.message, "That passkey doesn’t work here. Continue with email instead.")
        XCTAssertEqual(passkeys.unknown, [])
    }

    func testAClosedSystemSheetSaysSo() async {
        let central = Central()
        let passkeys = Passkeys()
        passkeys.assertErrors = [HostedPasskeyError.cancelled]
        let model = sheet(central, passkeys: passkeys)
        await model.signInWithPasskey()
        XCTAssertEqual(model.message, "Sign-in was cancelled.")
        appleErrors = [CancellationError()]
        await model.signInWithApple()
        XCTAssertEqual(model.message, "Sign-in was cancelled.")
        XCTAssertFalse(model.isFinished)
    }

    func testAFailedPasskeySheetIsNotCentralsFault() async {
        let central = Central()
        let passkeys = Passkeys()
        passkeys.assertErrors = [HostedPasskeyError.failed]
        let model = sheet(central, passkeys: passkeys)
        await model.signInWithPasskey()
        XCTAssertEqual(model.step, .choose)
        XCTAssertEqual(model.message, "That didn’t work. Try again in a little while.")
    }

    func testAppleRefusedTriesOnceMore() async {
        let central = Central()
        await central.set(appleFinishes: [.failure(.refused(.appleRefused))])
        let model = sheet(central)
        await model.signInWithApple()
        XCTAssertEqual(applePrompts, 2)
        XCTAssertEqual(model.step, .done)
    }

    // MARK: Passkey AutoFill on the email field (#99)

    /// Lets the sheet's tasks run until `condition` holds (or fails after a bounded wait).
    private func settle(_ condition: () async -> Bool, _ message: String = "", file: StaticString = #filePath, line: UInt = #line) async {
        for _ in 0 ..< 1_000 {
            if await condition() { return }
            await Task.yield()
            try? await Task.sleep(for: .milliseconds(1))
        }
        XCTFail("never settled: \(message)", file: file, line: line)
    }

    func testAPasskeyPickedFromTheEmailFieldSignsInAsTheButtonDoes() async {
        let central = Central()
        let passkeys = Passkeys()
        let model = sheet(central, passkeys: passkeys)
        model.beginPasskeyAutoFill()
        XCTAssertTrue(model.isPasskeyAutoFillRunning)
        await settle({ passkeys.isOfferingAutoFill }, "the field offers passkeys")
        XCTAssertEqual(passkeys.autoFillChallenges, [Self.challengeID], "on a challenge from Central")
        passkeys.pick()
        let outcome = await model.result()
        XCTAssertEqual(Self.signedIn(outcome), "passkey")
        XCTAssertEqual(model.step, .done)
        XCTAssertFalse(model.isPasskeyAutoFillRunning)
        let calls = await central.calls
        XCTAssertEqual(calls, ["passkey-begin", "passkey-finish"])
    }

    func testAnAutoFillPasskeyKeepsTheAccountBindingAndTheStrongRule() async {
        // Another account's passkey, picked on a sheet bound to account A: nothing kept, the change stops.
        let central = Central()
        await central.set(passkeyFinishes: [.success(Self.session(provider: "passkey"))])
        let passkeys = Passkeys()
        let other = HostedSignInAccount(accountID: "9f8e7d6c-5b4a-4c3d-8e2f-1a0b9c8d7e6f", label: "o•••@example.com")
        let bound = HostedSignInModel(purpose: .signIn, account: other, dependencies: .init(
            central: central, platform: .ios, appleSignIn: { _ in "apple.token" }, passkeys: passkeys))
        bound.beginPasskeyAutoFill()
        await settle({ passkeys.isOfferingAutoFill })
        passkeys.pick()
        let outcome = await bound.result()
        guard case .otherAccount = outcome else { return XCTFail("\(outcome)") }

        // A step-up the passkey answered with a session that isn't strong: back at the choice, without email, and
        // so without the field's suggestions.
        await central.set(passkeyFinishes: [.success(Self.session(provider: "passkey", assurance: .standard))])
        let stepUpKeys = Passkeys()
        let stepUp = sheet(central, purpose: .stepUp, offersEmail: true, passkeys: stepUpKeys)
        stepUp.beginPasskeyAutoFill()
        await settle({ stepUpKeys.isOfferingAutoFill })
        stepUpKeys.pick()
        await settle({ !stepUp.offersEmail })
        XCTAssertFalse(stepUp.offersEmail)
        XCTAssertFalse(stepUp.isFinished)
        XCTAssertFalse(stepUp.isPasskeyAutoFillRunning, "no email field, no suggestions")
    }

    func testTheEmailCodePathAndClosingWithdrawTheSuggestions() async {
        let central = Central()
        let passkeys = Passkeys()
        let model = sheet(central, passkeys: passkeys)
        model.beginPasskeyAutoFill()
        await settle({ passkeys.isOfferingAutoFill })

        model.address = "person@example.com"
        await model.continueWithEmail()
        XCTAssertEqual(model.step, .code)
        await settle({ passkeys.autoFillWithdrawn == 1 }, "the email code path withdraws the request")
        XCTAssertFalse(model.isPasskeyAutoFillRunning, "none at the code step")

        model.useAnotherWay()
        XCTAssertTrue(model.isPasskeyAutoFillRunning, "back at the choice, the field offers passkeys again")
        await settle({ passkeys.isOfferingAutoFill })

        model.cancel()
        await settle({ passkeys.autoFillWithdrawn == 2 }, "closing the sheet withdraws it")
        XCTAssertFalse(model.isPasskeyAutoFillRunning)
        let outcome = await model.result()
        XCTAssertEqual(outcome, .cancelled)
        let calls = await central.calls
        XCTAssertEqual(calls, ["passkey-begin", "email-begin person@example.com", "passkey-begin"])
    }

    func testTheButtonAndAppleWithdrawTheSuggestionsAndTheFieldGoingEndsThem() async {
        let central = Central()
        let passkeys = Passkeys()
        passkeys.assertErrors = [HostedPasskeyError.cancelled]
        let model = sheet(central, passkeys: passkeys)
        model.beginPasskeyAutoFill()
        await settle({ passkeys.isOfferingAutoFill })
        await model.signInWithPasskey() // the person closed the system sheet
        XCTAssertEqual(model.message, "Sign-in was cancelled.")
        await settle({ passkeys.autoFillWithdrawn == 1 }, "the button withdraws the field's request")
        XCTAssertTrue(model.isPasskeyAutoFillRunning, "the choice again: suggestions back")
        await settle({ passkeys.isOfferingAutoFill })

        model.endPasskeyAutoFill()
        await settle({ passkeys.autoFillWithdrawn == 2 })
        XCTAssertFalse(model.isPasskeyAutoFillRunning)
        XCTAssertFalse(model.isFinished)
    }

    func testAnUnusedChallengeIsReplacedAndAFailedRequestEndsQuietly() async {
        let central = Central()
        let passkeys = Passkeys()
        let model = sheet(central, passkeys: passkeys)
        model.beginPasskeyAutoFill()
        await settle({ passkeys.isOfferingAutoFill })
        passkeys.expire()
        await settle({ passkeys.autoFillChallenges.count == 2 && passkeys.isOfferingAutoFill }, "a fresh challenge")
        var calls = await central.calls
        XCTAssertEqual(calls, ["passkey-begin", "passkey-begin"])

        passkeys.fail(HostedPasskeyError.failed)
        await settle({ !model.isPasskeyAutoFillRunning })
        XCTAssertNil(model.message, "no error for suggestions that couldn't be offered; the button is still there")
        XCTAssertEqual(model.step, .choose)
        calls = await central.calls
        XCTAssertEqual(calls.count, 2)
    }

    func testNoSuggestionsWithoutPasskeysOrWithoutTheEmailField() async {
        let central = Central()
        let noPasskeys = sheet(central, passkeys: nil)
        noPasskeys.beginPasskeyAutoFill()
        XCTAssertFalse(noPasskeys.isPasskeyAutoFillRunning, "a build without passkeys (the Mac without the entitlement)")
        let passkeyOnly = sheet(central, purpose: .stepUp, offersEmail: false)
        passkeyOnly.beginPasskeyAutoFill()
        XCTAssertFalse(passkeyOnly.isPasskeyAutoFillRunning, "a step-up without email shows no field")
        let mac = Passkeys()
        mac.offersAutoFill = false
        let noAutoFill = sheet(central, passkeys: mac)
        XCTAssertTrue(noAutoFill.offersPasskey, "the button stays")
        XCTAssertFalse(noAutoFill.offersPasskeyAutoFill)
        noAutoFill.beginPasskeyAutoFill()
        XCTAssertFalse(noAutoFill.isPasskeyAutoFillRunning, "a platform without AutoFill-assisted requests (macOS)")
        let calls = await central.calls
        XCTAssertEqual(calls, [])
    }

    // MARK: Step-up and closing

    func testAStepUpEndsAtTheSessionAndNeverCreatesAnAccount() async {
        let central = Central()
        await central.set(emailFinishes: [.success(.noAccount(HostedEmailSignInNoAccount(ticket: Self.ticket, expiresAt: Date())))], appleFinishes: [.success(Self.session(provider: "apple", created: true))])
        let stepUp = sheet(central, purpose: .stepUp, offersEmail: true)
        XCTAssertEqual(stepUp.message, "Sign in again with a passkey or Apple to do this.")
        stepUp.address = "other@example.com"
        await stepUp.continueWithEmail()
        stepUp.code = "12345678"
        await stepUp.submitCode()
        XCTAssertEqual(stepUp.step, .choose)
        XCTAssertEqual(stepUp.message, "No Plainpost account uses this address.")
        await stepUp.signInWithApple()
        XCTAssertTrue(stepUp.isFinished, "no passkey offer in a step-up")
        let passkeyOnly = sheet(central, purpose: .stepUp, offersEmail: false)
        XCTAssertFalse(passkeyOnly.offersEmail)
        XCTAssertTrue(sheet(central, purpose: .signIn, offersEmail: false).offersEmail, "a sign-in always offers email")
    }

    func testClosingTheSheet() async {
        let central = Central()
        let model = sheet(central)
        model.cancel()
        let cancelled = await model.result()
        XCTAssertEqual(cancelled, .cancelled)
        await central.set(appleFinishes: [.success(Self.session(provider: "apple", created: true))])
        let offered = sheet(central)
        await offered.signInWithApple()
        offered.cancel()
        let signedIn = await offered.result()
        XCTAssertEqual(Self.signedIn(signedIn), "apple created", "closed at the passkey offer: signed in all the same")
    }

    // MARK: Sign-in methods

    private var stepUps: [HostedSignInModel.Purpose] = []
    private var stepUpAccounts: [String?] = []
    private var stepUpSucceeds = true
    private static let accountA = HostedSignInAccount(accountID: "2d3e4f5a-6b7c-4d8e-9fa0-b1c2d3e4f5a6", label: "p•••@example.com")

    private func methodsModel(_ central: Central, now: Date = Date(), passkeys: Passkeys? = Passkeys()) -> HostedSignInMethodsModel {
        HostedSignInMethodsModel(dependencies: .init(
            central: { central }, platform: .macos, appleSignIn: { _ in "apple.token" }, passkeys: passkeys,
            signIn: { [unowned self] purpose, account in
                stepUps.append(purpose)
                stepUpAccounts.append(account?.accountID)
                return stepUpSucceeds ? .signedIn(Self.session()) : .cancelled
            }, account: { Self.accountA }, now: { now }))
    }

    func testAChangeThatNeedsARecentSignInStepsUpOnceAndAsksAgain() async {
        let central = Central()
        await central.set(changes: [.failure(.refused(.recentSignInRequired)), .success(Self.methods(passkeys: []))])
        let model = methodsModel(central)
        await model.load()
        let passkey = HostedSignInMethods.Passkey(id: "6f1e2d3c-4b5a-4968-8776-a5b4c3d2e1f0", name: "Passkey from Mac", synced: true, addedAt: Date(), lastUsedAt: nil, holdUntil: nil)
        await model.remove(passkey: passkey)
        XCTAssertEqual(stepUps, [.stepUp])
        XCTAssertEqual(stepUpAccounts, [Self.accountA.accountID], "the step-up is bound to the account the change started on")
        XCTAssertNil(model.message)
        let calls = await central.calls
        XCTAssertEqual(calls, ["remove-passkey", "remove-passkey"])
    }

    func testACancelledStepUpSaysSo() async {
        let central = Central()
        await central.set(changes: [.failure(.refused(.recentSignInRequired))])
        stepUpSucceeds = false
        let model = methodsModel(central)
        await model.remove(passkey: HostedSignInMethods.Passkey(id: "6f1e2d3c-4b5a-4968-8776-a5b4c3d2e1f0", name: "Passkey from Mac", synced: true, addedAt: Date(), lastUsedAt: nil, holdUntil: nil))
        XCTAssertEqual(model.message, "Sign-in was cancelled.")
    }

    /// Review S2: Central gates adding a passkey on a recent sign-in of any kind, so the sheet that asks for it
    /// offers an email code too (a standard session adds it on its recovery hold).
    func testAddingAPasskeyLongAfterSigningInAsksForAnyFreshSignIn() async {
        let central = Central()
        await central.set(changes: [.failure(.refused(.recentSignInRequired)), .success(Self.methods())])
        let model = methodsModel(central)
        await model.addPasskey()
        XCTAssertEqual(stepUps, [.recentSignIn])
        XCTAssertNil(model.message)
        let calls = await central.calls
        XCTAssertEqual(calls, ["register-begin", "register-finish", "register-begin", "register-finish"])
        let sheet = sheet(central, purpose: .recentSignIn, offersEmail: false)
        XCTAssertTrue(sheet.offersEmail, "any way in, an email code included")
        XCTAssertEqual(sheet.message, "Sign in again to do this.")
    }

    /// Review S2: the sign-in window closed between Send code and Continue: after signing in again the link
    /// starts over at Send code (the code belonged to the old session), with the address kept.
    func testAnEmailLinkWhoseWindowClosedStartsAgainAtSendCode() async {
        let central = Central()
        await central.set(changes: [.failure(.refused(.recentSignInRequired))])
        let model = methodsModel(central)
        model.startEmailLink()
        model.emailAddress = "new@example.com"
        await model.sendEmailLinkCode()
        model.emailCode = "12345678"
        await model.verifyEmailLink()
        XCTAssertEqual(stepUps, [.stepUp])
        XCTAssertEqual(model.emailLink, .address)
        XCTAssertEqual(model.emailAddress, "new@example.com")
        XCTAssertEqual(model.emailCode, "")
        XCTAssertEqual(model.message, "You’re signed in again. Send a new code to add this address.")
        let calls = await central.calls
        XCTAssertEqual(calls, ["link-begin new@example.com", "link-finish 12345678"], "the spent code isn't sent again")
    }

    func testAnEndedSessionSignsInAgain() async {
        let central = Central()
        await central.set(changes: [.failure(.signInRequired), .success(Self.methods())])
        let model = methodsModel(central)
        await model.addPasskey()
        XCTAssertEqual(stepUps, [.signIn], "401 unauthenticated: sign in again, not a step-up")
        XCTAssertNil(model.message)
    }

    func testRefusalsAreNamed() async {
        let central = Central()
        await central.set(changes: [.failure(.refused(.identityInUse)), .failure(.refused(.lastSignInMethod)), .failure(.refused(.signInRefused))])
        let model = methodsModel(central)
        model.startEmailLink()
        model.emailAddress = "taken@example.com"
        await model.sendEmailLinkCode()
        XCTAssertEqual(model.message, "We sent a code to t•••@example.com.")
        model.emailCode = "12345678"
        await model.verifyEmailLink()
        XCTAssertEqual(model.message, "This sign-in method already belongs to another Plainpost account.")
        await model.remove(identity: Self.methods().identities[0])
        XCTAssertEqual(model.message, "Add another way to sign in before you remove this one.")
        await model.addPasskey()
        XCTAssertEqual(model.message, "That didn’t work. Try again.", "a passkey stored already names nothing")
    }

    func testTheLastWayInHasNoRemoveAndAHoldIsListed() async {
        let now = Date()
        let central = Central()
        let held = HostedSignInMethods.Passkey(id: "0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b", name: "Passkey from iPhone", synced: false, addedAt: now, lastUsedAt: nil, holdUntil: now.addingTimeInterval(86400))
        await central.set(changes: [.success(Self.methods(apple: true, passkeys: [held])), .success(Self.methods(apple: true))])
        let model = methodsModel(central, now: now)
        await model.addPasskey()
        XCTAssertEqual(model.heldPasskeys, [held])
        XCTAssertFalse(model.canRemove(identity: Self.methods().identities[0]), "Apple is the only usable way in; the held passkey can't sign in yet")
        XCTAssertEqual(model.removalBlocker(identity: Self.methods().identities[0]), "Add a passkey or an email address before you remove this one.")
        XCTAssertTrue(model.canRemove(passkey: held))
        await model.cancelHold(held)
        XCTAssertEqual(model.heldPasskeys, [])
        let calls = await central.calls
        XCTAssertEqual(calls.last, "cancel-hold")
    }

    /// Review S3: Central's rule, not a count: never the last usable way in, nor the last strong one (Apple, or a
    /// passkey off its hold) while an email address would remain; the refusal names what to add.
    func testRemovalMirrorsCentralsLastStrongMethodRule() async {
        let now = Date()
        let email = HostedSignInMethods.Identity(id: "1c2d3e4f-5a6b-4c7d-8e9f-a0b1c2d3e4f5", provider: "email", label: "p•••@example.com", addedAt: now, lastUsedAt: now)
        let apple = HostedSignInMethods.Identity(id: "2d3e4f5a-6b7c-4d8e-9fa0-b1c2d3e4f5a6", provider: "apple", label: nil, addedAt: now, lastUsedAt: now)
        let passkey = HostedSignInMethods.Passkey(id: "6f1e2d3c-4b5a-4968-8776-a5b4c3d2e1f0", name: "Passkey from Mac", synced: true, addedAt: now, lastUsedAt: nil, holdUntil: nil)
        let held = HostedSignInMethods.Passkey(id: "0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b", name: "Passkey from iPhone", synced: false, addedAt: now, lastUsedAt: nil, holdUntil: now.addingTimeInterval(86400))
        func model(_ identities: [HostedSignInMethods.Identity], _ passkeys: [HostedSignInMethods.Passkey], passkeysOffered: Bool = true) async -> HostedSignInMethodsModel {
            let central = Central()
            await central.set(changes: [.success(HostedSignInMethods(identities: identities, passkeys: passkeys, events: []))])
            let made = methodsModel(central, now: now, passkeys: passkeysOffered ? Passkeys() : nil)
            await made.cancelHold(held) // answers the list above
            return made
        }

        // Apple and an email address: Apple is the last strong way in.
        var methods = await model([apple, email], [])
        XCTAssertEqual(methods.removalBlocker(identity: apple), "Add a passkey before you remove this one.")
        XCTAssertNil(methods.removalBlocker(identity: email), "Apple stays strong")
        // A passkey and an email address: the passkey is.
        methods = await model([email], [passkey])
        XCTAssertEqual(methods.removalBlocker(passkey: passkey), "Add another passkey or Sign in with Apple before you remove this one.")
        XCTAssertNil(methods.removalBlocker(identity: email))
        // A held passkey can't sign in yet, so it stands in for nothing, and it can always go.
        methods = await model([email, apple], [held])
        XCTAssertNotNil(methods.removalBlocker(identity: apple))
        XCTAssertNil(methods.removalBlocker(passkey: held))
        // Two strong ways in and an email address: either strong one may go.
        methods = await model([email, apple], [passkey])
        XCTAssertNil(methods.removalBlocker(identity: apple))
        XCTAssertNil(methods.removalBlocker(passkey: passkey))
        // Only an email address: the last way in, in a build without passkeys.
        methods = await model([email], [], passkeysOffered: false)
        XCTAssertEqual(methods.removalBlocker(identity: email), "Add Sign in with Apple before you remove this one.")
        XCTAssertFalse(methods.canRemove(identity: email))
    }
}
