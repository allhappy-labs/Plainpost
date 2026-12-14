import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostUI

/// P2-13 Task 6: the warning address, in the turn-on flow and in Settings. The whole flow's tests,
/// on its harness, are in `PlainpostSyncModelTests`.
@MainActor
final class PlainpostSyncWarningEmailTests: XCTestCase {
    private final class Central: HostedCentralServing, @unchecked Sendable {
        var email: HostedEmail? = HostedEmail(state: .none, address: nil, pendingAddress: nil)
        var beginError: HostedCentralError?
        /// Refusals before the answer, one per call (`recent_sign_in_required` until a step-up).
        var beginRefusals: [HostedCentralError] = []
        /// Central's §8 skip: the address this session's email sign-in proved verifies without a code.
        var provenBySignIn: String?
        var verifyError: HostedCentralError?
        var deleteError: HostedCentralError?
        var began: [String] = []
        var verified: [String] = []
        var deletes = 0

        func beginAppleSignIn(platform: AccountPlatform) async throws -> HostedSessionChallenge { throw HostedCentralError.untrusted }
        func finishAppleSignIn(challengeID: String, identityToken: String) async throws -> HostedSession { throw HostedCentralError.untrusted }
        func hasSession() async -> Bool { true }
        func session() async throws -> HostedSession { throw HostedCentralError.untrusted }
        func status() async throws -> HostedStatus { HostedStatus(account: .trial, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil, email: email) }
        func redeemInvite(_ code: String) async throws -> HostedStatus { throw HostedCentralError.untrusted }
        func createTenant(clientRequestID: UUID) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func tenant(id: String) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func eraseTenant(id: String, eraseAuthorization: Data?, deletionOrder: NodeSignedDocumentV1?) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func accessAudit(tenantID: String) async throws -> HostedAccessAudit { throw HostedCentralError.untrusted }
        func startOver(tenantID: String) async throws -> HostedTenant { throw HostedCentralError.untrusted }
        func signOut() async {}

        func beginEmail(address: String) async throws -> HostedEmail {
            began.append(address)
            if !beginRefusals.isEmpty { throw beginRefusals.removeFirst() }
            if let beginError { throw beginError }
            if address == provenBySignIn {
                email = HostedEmail(state: .verified, address: address, pendingAddress: nil)
                return email!
            }
            let next = HostedEmail(state: email?.address == nil ? .pending : .verified, address: email?.address, pendingAddress: address)
            email = next
            return next
        }

        func verifyEmail(code: String) async throws -> HostedEmail {
            verified.append(code)
            if let verifyError { throw verifyError }
            let next = HostedEmail(state: .verified, address: email?.pendingAddress, pendingAddress: nil)
            email = next
            return next
        }

        func deleteEmail() async throws {
            deletes += 1
            if let deleteError { throw deleteError }
            email = HostedEmail(state: .none, address: nil, pendingAddress: nil)
        }
    }

    private func made(_ central: Central = Central(), candidates: [String] = [], stepUp: @escaping @MainActor () async -> Bool = { false }) -> PlainpostSyncWarningEmailModel {
        PlainpostSyncWarningEmailModel(central: { central }, candidates: { candidates }, signIn: { _, _ in
            await stepUp() ? .signedIn(HostedSignInModelTests.session()) : .cancelled
        })
    }

    // MARK: Step-up and the sign-in address (email-passkey sign-in design §5, §8)

    func testAStandardSessionStepsUpOnceAndSendsTheCode() async {
        let central = Central()
        central.beginRefusals = [.refused(.recentSignInRequired)]
        var stepUps = 0
        let model = made(central, stepUp: { stepUps += 1; return true })
        model.address = "me@example.com"
        await model.sendCode()
        XCTAssertEqual(stepUps, 1)
        XCTAssertEqual(central.began, ["me@example.com", "me@example.com"])
        XCTAssertEqual(model.phase, .code)
        XCTAssertNil(model.message)
    }

    func testAStepUpClosedSaysWhatItNeeds() async {
        let central = Central()
        central.beginRefusals = [.refused(.recentSignInRequired)]
        let model = made(central, stepUp: { false })
        model.address = "me@example.com"
        await model.sendCode()
        XCTAssertEqual(central.began, ["me@example.com"])
        XCTAssertEqual(model.message, "Sign in again with a passkey or Apple to do this.")
    }

    func testTheSignInAddressIsOfferedFirstAndNeedsNoSecondCode() async {
        let central = Central()
        central.provenBySignIn = "me@example.com"
        let model = made(central, candidates: ["me@example.com", "other@example.com"])
        await model.load()
        XCTAssertEqual(model.address, "me@example.com", "the address the sign-in proved, prefilled")
        await model.sendCode()
        XCTAssertTrue(model.hasAddress)
        XCTAssertEqual(model.phase, .enter)
        XCTAssertEqual(central.verified, [], "no second code")
    }

    // MARK: The router

    private func status(email: HostedEmail?) -> HostedStatus {
        let tenant = HostedTenant(id: "t", state: .ready, step: nil, failure: nil, origin: nil, nodeID: "n", bootstrap: nil, erase: nil, eraseScheduledAt: nil, createdAt: Date(timeIntervalSince1970: 0))
        return HostedStatus(account: .trial, entitlements: [], tenant: tenant, trialEndsAt: nil, renewsAt: nil, email: email)
    }

    private func route(email: HostedEmail?, journal given: PlainpostSyncJournal) -> PlainpostSyncRoute {
        var journal = given
        journal.recoveryKeyAsked = true
        return PlainpostSyncRouter.next(status: status(email: email), localNodeID: "n", genesisPending: false, linked: true, journal: journal, turnOnTapped: false)
    }

    /// There is no recovery key step until P2-6, so it follows the search question, before accounts.
    func testStepShownAfterRecoveryKey() {
        let none = HostedEmail(state: .none, address: nil, pendingAddress: nil)
        XCTAssertEqual(route(email: none, journal: PlainpostSyncJournal(started: true, searchAnswered: false)), .search)
        XCTAssertEqual(route(email: none, journal: PlainpostSyncJournal(started: true, searchAnswered: true)), .warningEmail)
        var asked = PlainpostSyncJournal(started: true, searchAnswered: true)
        asked.warningEmailAsked = true
        XCTAssertEqual(route(email: none, journal: asked), .accounts, "asked once")
    }

    func testEmailUnavailableSkipsTheStep() {
        XCTAssertEqual(route(email: nil, journal: PlainpostSyncJournal(started: true, searchAnswered: true)), .accounts)
    }

    func testKilledMidStepResumesOrSkips() {
        let journal = PlainpostSyncJournal(started: true, searchAnswered: true)
        XCTAssertEqual(route(email: HostedEmail(state: .pending, address: nil, pendingAddress: "a@example.test"), journal: journal), .warningEmail, "a code was on its way: resume")
        XCTAssertEqual(route(email: HostedEmail(state: .verified, address: "a@example.test", pendingAddress: nil), journal: journal), .accounts, "verified elsewhere: nothing to ask")
    }

    func testAPendingAddressOpensAtTheCode() async {
        let central = Central()
        central.email = HostedEmail(state: .pending, address: nil, pendingAddress: "a@example.test")
        let model = made(central)
        await model.load()
        XCTAssertEqual(model.phase, .code)
        XCTAssertEqual(model.codeSentTo, "a@example.test")
    }

    func testAJournalWithoutTheFieldStillDecodes() throws {
        let saved = #"{"started":true,"searchAnswered":true,"accountsOffered":false,"appPasswordAccounts":[],"addAgainAccounts":[]}"#
        XCTAssertFalse(try JSONDecoder().decode(PlainpostSyncJournal.self, from: Data(saved.utf8)).warningEmailAsked)
    }

    // MARK: Prefill

    func testPrefillsFromDeviceAccounts() async {
        let model = made(candidates: ["first@example.test", "second@example.test", "first@example.test"])
        await model.load()
        XCTAssertEqual(model.address, "first@example.test")
        XCTAssertEqual(model.others, ["second@example.test"])
        model.address = "typed@example.test"
        await model.load()
        XCTAssertEqual(model.address, "typed@example.test", "a typed address is kept")
        XCTAssertEqual(model.others, ["first@example.test", "second@example.test"])
    }

    // MARK: Sending and verifying

    func testSendCodeThenVerify() async {
        let central = Central()
        let model = made(central)
        await model.load()
        model.address = "  a@example.test\n"
        await model.sendCode()
        XCTAssertEqual(central.began, ["a@example.test"])
        XCTAssertEqual(model.phase, .code)
        XCTAssertEqual(PlainpostSyncCopy.warningEmailEnterCode(address: model.codeSentTo ?? ""), "Enter the code we sent to a@example.test.")
        model.code = " 123456 "
        let verified = await model.verify()
        XCTAssertTrue(verified)
        XCTAssertEqual(central.verified, ["123456"])
        XCTAssertEqual(model.email?.state, .verified)
        XCTAssertEqual(model.phase, .enter)
    }

    func testRefusalsSayWhatHappened() async {
        let central = Central()
        let model = made(central)
        await model.load()
        model.address = "nope"
        central.beginError = .refused(.emailInvalid)
        await model.sendCode()
        XCTAssertEqual(model.message, PlainpostSyncCopy.warningEmailInvalid)
        XCTAssertEqual(model.phase, .enter)
        central.beginError = .unreachable(retryAfter: 60)
        await model.sendCode()
        XCTAssertEqual(model.message, PlainpostSyncCopy.warningEmailTryLater)
        central.beginError = nil
        model.address = "a@example.test"
        await model.sendCode()
        XCTAssertNil(model.message)
        model.code = "000000"
        central.verifyError = .refused(.emailCodeInvalid)
        var verified = await model.verify()
        XCTAssertFalse(verified)
        XCTAssertEqual(model.message, PlainpostSyncCopy.warningEmailWrongCode)
        XCTAssertEqual(PlainpostSyncCopy.warningEmailWrongCode, "That code doesn’t match.")
        central.verifyError = .refused(.emailCodeExpired)
        verified = await model.verify()
        XCTAssertFalse(verified)
        XCTAssertEqual(model.message, PlainpostSyncCopy.warningEmailExpiredCode)
        XCTAssertEqual(PlainpostSyncCopy.warningEmailExpiredCode, "That code has expired. Send a new one.")
    }

    /// Central's sender went away after the status read: the step can't go on, and hides.
    func testEmailUnavailableFromTheRouteHides() async {
        let central = Central()
        let model = made(central)
        await model.load()
        model.address = "a@example.test"
        central.beginError = .refused(.emailUnavailable)
        await model.sendCode()
        XCTAssertNil(model.email)
        XCTAssertFalse(model.isOffered)
    }

    // MARK: Settings

    func testSettingsChangeAndRemove() async {
        let central = Central()
        central.email = HostedEmail(state: .verified, address: "old@example.test", pendingAddress: nil)
        let model = made(central)
        await model.load()
        XCTAssertEqual(model.rowText, "Warning email: old@example.test")
        model.startChange()
        XCTAssertEqual(model.phase, .enter)
        XCTAssertTrue(model.isChanging)
        XCTAssertEqual(model.address, "")
        model.address = "new@example.test"
        await model.sendCode()
        XCTAssertEqual(model.rowText, "Warning email: old@example.test", "the old one stays until the new one verifies")
        model.code = "123456"
        _ = await model.verify()
        XCTAssertEqual(model.rowText, "Warning email: new@example.test")
        XCTAssertFalse(model.isChanging)
        await model.remove()
        XCTAssertEqual(central.deletes, 1)
        XCTAssertEqual(model.rowText, "Add an email for important warnings")
    }

    func testARemovalThatFailsKeepsTheRow() async {
        let central = Central()
        central.email = HostedEmail(state: .verified, address: "old@example.test", pendingAddress: nil)
        let model = made(central)
        await model.load()
        central.deleteError = .unreachable(retryAfter: nil)
        await model.remove()
        XCTAssertEqual(model.rowText, "Warning email: old@example.test")
        XCTAssertEqual(model.message, PlainpostSyncCopy.warningEmailTryLater)
    }

    func testUndeliverableRowShows() async {
        let central = Central()
        central.email = HostedEmail(state: .undeliverable, address: "old@example.test", pendingAddress: nil)
        let model = made(central)
        await model.load()
        XCTAssertEqual(model.rowText, "We couldn’t reach old@example.test. Check it or use another.")
        XCTAssertTrue(model.hasAddress)
    }

    func testNoSenderHidesTheRow() async {
        let central = Central()
        central.email = nil
        let model = made(central)
        await model.load()
        XCTAssertFalse(model.isOffered)
    }

    /// Only a hosted Node's page shows Plainpost Sync's section, and a device on its own server
    /// has no Central to ask: the model hides, and never asks.
    func testHiddenOnYourOwnServer() async {
        let model = PlainpostSyncWarningEmailModel(central: { nil }, candidates: { ["a@example.test"] })
        await model.load()
        XCTAssertFalse(model.isOffered)
    }

    // MARK: Download my data

    func testDataDownloadIncludesTheAddress() throws {
        let with = PlainpostSyncDataDownload(node: Data("{}".utf8), accessAudit: Data("{}".utf8), downloadedAt: Date(timeIntervalSince1970: 0), warningEmail: "a@example.test")
        XCTAssertEqual(String(decoding: with.data, as: UTF8.self), #"{"accessAudit":{},"downloadedAt":"1970-01-01T00:00:00Z","kind":"plainpost-sync.data-download.v1","node":{},"warningEmail":"a@example.test"}"#)
        let without = PlainpostSyncDataDownload(node: Data("{}".utf8), accessAudit: Data("{}".utf8), downloadedAt: Date(timeIntervalSince1970: 0))
        XCTAssertFalse(String(decoding: without.data, as: UTF8.self).contains("warningEmail"))
    }

    // MARK: Copy

    func testCopyMatchesTheRulings() {
        XCTAssertEqual(PlainpostSyncCopy.warningEmailTitle, "Where should we warn you?")
        XCTAssertEqual(PlainpostSyncCopy.warningEmailExplanation, "If your Plainpost Sync subscription ends, we’ll email you before your data is erased. We use this address for nothing else, and delete it when your data is erased.")
        XCTAssertEqual(PlainpostSyncCopy.warningEmailSendCode, "Send Code")
        XCTAssertEqual(PlainpostSyncCopy.warningEmailAdd, "Add an email for important warnings")
    }
}
