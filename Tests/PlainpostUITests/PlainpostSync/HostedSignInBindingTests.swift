import Foundation
import PlainpostAccountProtocol
import XCTest
@testable import PlainpostAccountRuntime
@testable import PlainpostUI

/// A sign-in in the middle of a change is bound to the account the change started on (email-passkey sign-in
/// review B1), with the real `HostedCentralClient` and the shared models, so one test covers both apps: another
/// account's session is never saved and the change is never asked again on it; a step-up that isn't strong is not
/// kept either; a request's retry after a refresh never goes out on another account's session.
@MainActor
final class HostedSignInBindingTests: XCTestCase {
    typealias Fake = HostedSignInClientTests

    nonisolated static let accountA = "2d3e4f5a-6b7c-4d8e-9fa0-b1c2d3e4f5a6"
    nonisolated static let accountB = "7a6b5c4d-3e2f-4a1b-9c8d-7e6f5a4b3c2d"
    nonisolated static let tokenA = "CAkKCwwNDg8QERITFBUWFxgZGhscHR4fICEiIyQlJic"
    nonisolated static let refreshA = "BwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyAhIiMkJSY"
    nonisolated static let tokenB = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
    nonisolated static let refreshB = "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA"
    nonisolated static let challenge = #"{"challengeID":"6f9c1a2e-3b4d-4e5f-8a6b-7c8d9e0f1a2b","expiresAt":"2099-10-28T12:05:00Z","kind":"hosted.session-challenge.v1","nonce":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"}"#

    nonisolated static func session(account: String, token: String, refresh: String, provider: String = "apple", assurance: String = "strong") -> String {
        #"{"accountID":"\#(account)","assurance":"\#(assurance)","expiresAt":"2099-11-22T11:00:00Z","kind":"hosted.session.v1","provider":"\#(provider)","refreshExpiresAt":"2099-12-22T10:00:00Z","refreshToken":"\#(refresh)","sessionToken":"\#(token)","strongAuthAt":"2026-11-22T10:00:00Z"}"#
    }

    nonisolated static let sessionA = session(account: accountA, token: tokenA, refresh: refreshA, provider: "email", assurance: "standard")
    nonisolated static let sessionB = session(account: accountB, token: tokenB, refresh: refreshB)

    private func client(_ answers: [AccountHTTPResponse], stored: String = HostedSignInBindingTests.sessionA) -> (HostedCentralClient, Fake.Transport, Fake.Store) {
        let transport = Fake.Transport(answers)
        let store = Fake.Store(stored)
        return (HostedCentralClient(origin: Fake.origin, sessions: store, transport: transport, now: { Date(timeIntervalSince1970: 1_795_000_000) }), transport, store)
    }

    /// The person at the sheet: taps Sign in with Apple (whichever Apple ID the test's Central answers).
    private func signIn(_ central: HostedCentralClient) -> HostedSignInGate.SignIn {
        { purpose, account in
            let sheet = HostedSignInModel(purpose: purpose, offersEmail: false, account: account, dependencies: .init(
                central: central, platform: .ios, appleSignIn: { _ in "apple.token" }, passkeys: nil))
            await sheet.signInWithApple()
            if !sheet.isFinished { sheet.cancel() }
            return await sheet.result()
        }
    }

    private func account(_ central: HostedCentralClient) -> @MainActor () async -> HostedSignInAccount? {
        { await central.signedInSession().map { HostedSignInAccount(session: $0, emailLabel: "a•••@example.com") } }
    }

    // MARK: B1

    func testAWarningAddressChangeStartedAsASteppedUpAsBSavesAndRetriesNothing() async throws {
        let (central, transport, store) = client([
            Fake.problem("recent_sign_in_required", 403),
            Fake.ok(Self.challenge),
            Fake.ok(Self.sessionB),
        ])
        let model = PlainpostSyncWarningEmailModel(central: { central }, candidates: { [] }, signIn: signIn(central), account: account(central))
        model.address = "new@example.com"
        await model.sendCode()

        XCTAssertEqual(try store.load()?.sessionToken, Self.tokenA, "B's session isn't saved: A stays signed in")
        let kept = try await central.session()
        XCTAssertEqual(kept.accountID, Self.accountA)
        XCTAssertEqual(transport.lines, ["POST /v1/hosted/email", "POST /v1/hosted/sessions/apple/begin", "POST /v1/hosted/sessions/apple/finalize"], "the change isn't asked again on B")
        XCTAssertEqual(model.message, "You signed in to a different account, so nothing changed. You’re still signed in to a•••@example.com.")
        XCTAssertEqual(model.phase, .enter)
    }

    func testASignInMethodChangeSteppedUpAsAnotherAccountStops() async throws {
        let (central, transport, store) = client([
            Fake.problem("recent_sign_in_required", 403),
            Fake.ok(Self.challenge),
            Fake.ok(Self.sessionB),
        ])
        let model = HostedSignInMethodsModel(dependencies: .init(
            central: { central }, platform: .ios, appleSignIn: { _ in "apple.token" }, passkeys: nil,
            signIn: signIn(central), account: account(central)))
        await model.remove(identity: .init(id: "1c2d3e4f-5a6b-4c7d-8e9f-a0b1c2d3e4f5", provider: "email", label: "a•••@example.com", addedAt: Date(), lastUsedAt: Date()))

        XCTAssertEqual(try store.load()?.sessionToken, Self.tokenA)
        XCTAssertEqual(transport.lines.filter { $0.hasPrefix("DELETE") }.count, 1, "the removal isn't asked again on B")
        XCTAssertEqual(model.message, "You signed in to a different account, so nothing changed. You’re still signed in to a•••@example.com.")
    }

    func testAStepUpOfTheSameAccountIsKeptAndTheChangeAskedAgain() async throws {
        let strongA = Self.session(account: Self.accountA, token: Self.tokenB, refresh: Self.refreshB)
        let email = #"{"address":"new@example.com","kind":"hosted.email.v1","state":"verified"}"#
        let (central, transport, store) = client([
            Fake.problem("recent_sign_in_required", 403),
            Fake.ok(Self.challenge),
            Fake.ok(strongA),
            AccountHTTPResponse(statusCode: 202, headers: ["Content-Type": "application/json"], body: Data(email.utf8)),
        ])
        let model = PlainpostSyncWarningEmailModel(central: { central }, candidates: { [] }, signIn: signIn(central), account: account(central))
        model.address = "new@example.com"
        await model.sendCode()
        XCTAssertEqual(try store.load()?.sessionToken, Self.tokenB, "A's strong session replaces A's standard one")
        XCTAssertEqual(transport.lines.last, "POST /v1/hosted/email")
        XCTAssertEqual(transport.authorization(3), "PlainpostHosted \(Self.tokenB)")
        XCTAssertNil(model.message)
    }

    func testTheClientKeepsAStepUpOnlyForTheSameAccountStrongly() async throws {
        let requirement = HostedSessionRequirement(accountID: Self.accountA, strong: true)
        let standardA = Self.session(account: Self.accountA, token: Self.tokenB, refresh: Self.refreshB, provider: "email", assurance: "standard")
        let (central, _, store) = client([Fake.ok(Self.sessionB), Fake.ok(standardA)])
        do {
            _ = try await central.finishAppleSignIn(challengeID: Fake.challengeID, identityToken: "t", requiring: requirement)
            XCTFail("another account's session")
        } catch let mismatch as HostedSessionMismatch {
            XCTAssertEqual(mismatch, .otherAccount)
        }
        XCTAssertEqual(try store.load()?.sessionToken, Self.tokenA)
        do {
            _ = try await central.finishEmailSignIn(challengeID: Fake.challengeID, code: "12345678", createTicket: nil, requiring: requirement)
            XCTFail("a standard session")
        } catch let mismatch as HostedSessionMismatch {
            XCTAssertEqual(mismatch, .notStrong)
        }
        XCTAssertEqual(try store.load()?.sessionToken, Self.tokenA, "nothing saved for either")
    }

    func testAStepUpThatIsntStrongKeepsTheSheetOpenWithoutEmail() async throws {
        let standardA = Self.session(account: Self.accountA, token: Self.tokenB, refresh: Self.refreshB, provider: "email", assurance: "standard")
        let (central, _, store) = client([Fake.ok(#"{"challengeID":"0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b","codeLength":8,"expiresAt":"2099-11-22T10:10:00Z","kind":"hosted.email-sign-in-challenge.v1"}"#), Fake.ok(standardA)])
        let sheet = HostedSignInModel(purpose: .stepUp, offersEmail: true, account: HostedSignInAccount(accountID: Self.accountA, label: "a•••@example.com"), dependencies: .init(
            central: central, platform: .ios, appleSignIn: { _ in "apple.token" }, passkeys: nil))
        sheet.address = "a@example.com"
        await sheet.continueWithEmail()
        sheet.code = "12345678"
        await sheet.submitCode()
        XCTAssertEqual(try store.load()?.sessionToken, Self.tokenA)
        XCTAssertFalse(sheet.isFinished)
        XCTAssertEqual(sheet.step, .choose)
        XCTAssertFalse(sheet.offersEmail)
        XCTAssertEqual(sheet.message, "An email code can’t approve this. Use a passkey or Sign in with Apple.")
    }

    /// A refused refresh forgets the session; signing in again for the change is still bound to its account.
    func testSigningInAgainAfterTheSessionEndedIsBoundToTheAccountTooAndSaysSo() async throws {
        let (central, transport, store) = client([
            Fake.problem("unauthenticated", 401),
            Fake.problem("unauthenticated", 401), // the refresh: the session was revoked
            Fake.ok(Self.challenge),
            Fake.ok(Self.sessionB),
        ])
        let model = PlainpostSyncWarningEmailModel(central: { central }, candidates: { [] }, signIn: signIn(central), account: account(central))
        model.address = "new@example.com"
        await model.sendCode()
        XCTAssertNil(try store.load(), "B's session isn't saved; A's ended")
        XCTAssertEqual(transport.lines.filter { $0 == "POST /v1/hosted/email" }.count, 1)
        XCTAssertEqual(model.message, "You signed in to a different account, so nothing changed. Sign in to a•••@example.com to do this.")
    }

    /// Review S4: a revoked session whose refresh is refused prompts once; closed, it says to sign in again.
    func testARevokedSessionPromptsOnceAndSaysSignInAgain() async throws {
        let (central, transport, _) = client([
            Fake.problem("unauthenticated", 401),
            Fake.problem("unauthenticated", 401),
        ])
        var prompts: [HostedSignInModel.Purpose] = []
        let model = PlainpostSyncWarningEmailModel(central: { central }, candidates: { [] }, signIn: { purpose, _ in
            prompts.append(purpose)
            return .cancelled
        }, account: account(central))
        model.address = "new@example.com"
        await model.sendCode()
        XCTAssertEqual(prompts, [.signIn])
        XCTAssertEqual(transport.lines, ["POST /v1/hosted/email", "POST /v1/hosted/sessions/refresh"])
        XCTAssertEqual(model.message, "Your sign-in has ended. Sign in again to do this.")
    }

    /// A 401's retry after a refresh: when another sign-in replaced the session meanwhile, the request isn't
    /// repeated on that account's session.
    func testARetryAfterARefreshNeverGoesOutOnAnotherAccount() async throws {
        let transport = HookTransport()
        let store = Fake.Store(Self.sessionA)
        let central = HostedCentralClient(origin: Fake.origin, sessions: store, transport: transport, now: { Date(timeIntervalSince1970: 1_795_000_000) })
        transport.handler = { request in
            switch request.url?.path {
            case "/v1/hosted/status":
                // While it is in flight, B signs in on this device.
                _ = try await central.finishAppleSignIn(challengeID: Fake.challengeID, identityToken: "t")
                return Fake.problem("unauthenticated", 401)
            case "/v1/hosted/sessions/apple/finalize":
                return Fake.ok(Self.sessionB)
            default:
                throw URLError(.badURL)
            }
        }
        do {
            _ = try await central.status()
            XCTFail("the status read went out on B")
        } catch let mismatch as HostedSessionMismatch {
            XCTAssertEqual(mismatch, .otherAccount)
        }
        XCTAssertEqual(transport.paths.filter { $0 == "/v1/hosted/status" }.count, 1)
        XCTAssertEqual(HostedSignInGate.notice(for: HostedSessionMismatch.otherAccount), "The account signed in on this device changed, so nothing changed. Try again.")
    }

    final class HookTransport: AccountHTTPTransport, @unchecked Sendable {
        private let lock = NSLock()
        private var seen: [String] = []
        var handler: (@Sendable (URLRequest) async throws -> AccountHTTPResponse)?
        var paths: [String] { lock.withLock { seen } }
        func send(_ request: URLRequest) async throws -> AccountHTTPResponse { try await send(request, maximumResponseBytes: 64 * 1024) }
        func send(_ request: URLRequest, maximumResponseBytes: Int) async throws -> AccountHTTPResponse {
            lock.withLock { seen.append(request.url?.path ?? "") }
            guard let handler else { throw URLError(.notConnectedToInternet) }
            return try await handler(request)
        }
    }

    // MARK: The missing assurance (review nit)

    func testOnlyALegacyAppleSessionIsStrongWithoutAssurance() throws {
        func decoded(_ provider: String) throws -> HostedSession {
            try HostedSyncWire.decodeSession(Data(#"{"accountID":"\#(Self.accountA)","expiresAt":"2026-11-22T11:00:00Z","kind":"hosted.session.v1","provider":"\#(provider)","refreshExpiresAt":"2026-12-22T10:00:00Z","refreshToken":"\#(Self.refreshA)","sessionToken":"\#(Self.tokenA)","strongAuthAt":"2026-11-22T10:00:00Z"}"#.utf8))
        }
        XCTAssertTrue(try decoded("apple").isStrong)
        XCTAssertEqual(try decoded("email").assurance, .standard)
        XCTAssertFalse(try decoded("email").isStrong)
        XCTAssertFalse(try decoded("passkey").isStrong)
    }

    // MARK: The gate (review S4)

    /// The warning address, the billing portal and Settings share it: an ended session signs in again once (not a
    /// step-up) and the request is asked again; closed, Central's refusal comes back for the caller's words.
    func testTheGateSignsInAgainOnceForAnEndedSession() async throws {
        var asked = 0
        var prompts: [HostedSignInModel.Purpose] = []
        let account = HostedSignInAccount(accountID: Self.accountA, label: "a•••@example.com")
        let answer = try await HostedSignInGate.run(account: account, signIn: { purpose, bound in
            prompts.append(purpose)
            XCTAssertEqual(bound, account)
            return .signedIn(HostedSignInModelTests.session())
        }) { () async throws -> Int in
            asked += 1
            if asked == 1 { throw HostedCentralError.signInRequired }
            return 7
        }
        XCTAssertEqual(answer, 7)
        XCTAssertEqual(prompts, [.signIn])
        do {
            _ = try await HostedSignInGate.run(account: account, stepUp: .recentSignIn, signIn: { purpose, _ in
                prompts.append(purpose)
                return .cancelled
            }) { () async throws -> Int in throw HostedCentralError.refused(.recentSignInRequired) }
            XCTFail("closed")
        } catch {
            XCTAssertEqual(error as? HostedCentralError, .refused(.recentSignInRequired))
        }
        XCTAssertEqual(prompts, [.signIn, .recentSignIn])
    }

    #if os(macOS)
    /// The Mac's billing portal says to sign in again, or which account, instead of the generic words.
    func testTheBillingPortalKeepsTheSignInWords() {
        XCTAssertEqual(PlainpostSyncModel.portalMessage(HostedCentralError.signInRequired), "Your sign-in has ended. Sign in again to do this.")
        XCTAssertEqual(PlainpostSyncModel.portalMessage(HostedSignInStopped.otherAccount(notice: "n")), "n")
        XCTAssertEqual(PlainpostSyncModel.portalMessage(HostedCentralError.unreachable(retryAfter: nil)), PlainpostSyncCopy.purchaseFailed)
    }
    #endif
}
