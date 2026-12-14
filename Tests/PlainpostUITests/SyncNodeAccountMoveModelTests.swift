import XCTest
import PlainpostCore
import PlainpostDB
import PlainpostServiceIPC
@testable import PlainpostUI

@MainActor
final class SyncNodeAccountMoveModelTests: XCTestCase {
    private let pat = SyncNodeAccountMoveModel.Account(id: AccountID("pat"), email: "pat@example.test")
    private let gil = SyncNodeAccountMoveModel.Account(id: AccountID("gil"), email: "gil@example.test")

    func testMoveAllMovesEachAccountInTurnAndKeepsEachResult() async {
        var moved: [AccountID] = []
        let model = SyncNodeAccountMoveModel { id in
            moved.append(id)
            return id == AccountID("gil") ? .failed("Your server needs an update before it can take this account.") : .moved
        }
        model.refresh(directAccounts: [pat, gil])
        XCTAssertEqual(model.offerTitle, "Move 2 Accounts to Plainpost Sync")
        await model.moveAll()
        XCTAssertEqual(moved, [pat.id, gil.id], "one at a time, in order")
        XCTAssertEqual(model.phase, .finished)
        XCTAssertEqual(model.results.map(\.outcome), [.moved, .failed("Your server needs an update before it can take this account.")])
    }

    func testProgressCountsTheAccountBeingMoved() async {
        var seen: [SyncNodeAccountMoveModel.Phase] = []
        var model: SyncNodeAccountMoveModel!
        model = SyncNodeAccountMoveModel { _ in
            seen.append(model.phase)
            return .moved
        }
        model.refresh(directAccounts: [pat, gil])
        await model.moveAll()
        XCTAssertEqual(seen, [.moving(current: 1, total: 2, email: "pat@example.test"), .moving(current: 2, total: 2, email: "gil@example.test")])
    }

    func testNothingToMoveOffersNothingAndASecondTapWhileMovingIsIgnored() async {
        var calls = 0
        let model = SyncNodeAccountMoveModel { _ in calls += 1; return .moved }
        model.refresh(directAccounts: [])
        XCTAssertFalse(model.offersMove)
        await model.moveAll()
        XCTAssertEqual(calls, 0)

        model.refresh(directAccounts: [pat])
        XCTAssertEqual(model.offerTitle, "Move 1 Account to Plainpost Sync")
        async let first: Void = model.moveAll()
        async let second: Void = model.moveAll()
        _ = await (first, second)
        XCTAssertEqual(calls, 1)
    }

    /// The accounts left after a move are offered again; the results stay until the next move.
    func testARefreshAfterAMoveKeepsTheResults() async {
        let model = SyncNodeAccountMoveModel { _ in .failed("No.") }
        model.refresh(directAccounts: [pat])
        await model.moveAll()
        model.refresh(directAccounts: [pat])
        XCTAssertTrue(model.offersMove)
        XCTAssertEqual(model.results.count, 1)
    }

    /// The card is up from the first account until it's closed, and can't close mid-move.
    func testTheProgressCardStaysUntilClosedAndNeverClosesMidMove() async {
        var model: SyncNodeAccountMoveModel!
        var closedMidMove = false
        model = SyncNodeAccountMoveModel { _ in
            XCTAssertTrue(model.presentsProgress)
            model.dismissProgress()
            closedMidMove = !model.presentsProgress
            return .switchPending
        }
        model.refresh(directAccounts: [pat])
        XCTAssertFalse(model.presentsProgress)
        await model.moveAll()
        XCTAssertFalse(closedMidMove, "Done only closes it once nothing is in flight")
        XCTAssertTrue(model.presentsProgress, "the summary stays until it's closed")
        XCTAssertEqual(model.summaryTitle, "Moved pat@example.test")
        model.dismissProgress()
        XCTAssertFalse(model.presentsProgress)
        XCTAssertEqual(model.phase, .idle)
    }

    /// The Node took the account: it waits for the Node to catch up and isn't offered again,
    /// unless its automatic switch stopped.
    func testAnAccountWaitingForTheNodeIsNotOfferedAgain() async {
        let model = SyncNodeAccountMoveModel { id in id == AccountID("pat") ? .switchPending : .moved }
        model.refresh(directAccounts: [pat, gil])
        await model.moveAll()
        model.refresh(directAccounts: [pat])
        XCTAssertEqual(model.pendingSwitches[pat.id], .waiting)
        XCTAssertFalse(model.offersMove)
        XCTAssertEqual(model.summaryTitle, "Moved 2 accounts")
        model.refresh(pendingSwitches: [pat.id: .problem("Stopped.", code: "provider_kind")])
        XCTAssertEqual(model.movableAccounts, [pat])
    }

    /// Use Sync Node on an account's page moves just that account, with the same card.
    func testMoveOneMovesOnlyThatAccount() async {
        var moved: [AccountID] = []
        let model = SyncNodeAccountMoveModel { id in moved.append(id); return .failed("No.", code: "provider_kind") }
        model.refresh(directAccounts: [pat, gil])
        await model.moveOne(gil.id)
        XCTAssertEqual(moved, [gil.id])
        XCTAssertTrue(model.presentsProgress)
        XCTAssertEqual(model.summaryTitle, "Couldn’t move gil@example.test")
        XCTAssertEqual(model.results.map(\.outcome), [.failed("No.", code: "provider_kind")])
    }

    /// One row per account: the Node's and this iPhone's lists merge by address.
    func testTheListingShowsEachAccountOnceWithItsState() {
        let olhapi = SyncNodeAccountMoveModel.Account(id: AccountID("o"), email: "o@olhapi.example")
        let gmail = SyncNodeAccountMoveModel.Account(id: AccountID("g"), email: "oleg@gmail.example")
        let node = [
            SyncNodeAccountsModel.Row(identity: "Oleg@Gmail.example", health: .stillSyncing),
            SyncNodeAccountsModel.Row(identity: "o@olhapi.example", health: .ready),
            SyncNodeAccountsModel.Row(identity: "ada@example.test", health: .ready),
            SyncNodeAccountsModel.Row(identity: "lin@example.test", health: .needsSignIn, cause: "Sign in again."),
        ]
        let listing = SyncNodeMailAccountListing(
            nodeRows: node, directAccounts: [gmail, olhapi, pat],
            pendingSwitches: [gmail.id: .waiting, olhapi.id: .problem("Renew it.", code: "provider_kind")],
            results: [], movingEmail: nil
        )
        XCTAssertEqual(listing.rows.map(\.email), ["oleg@gmail.example", "o@olhapi.example", "ada@example.test", "lin@example.test", "pat@example.test"])
        XCTAssertEqual(listing.rows.map(\.status), [
            .waitingForNode(nil), .problem("Renew it.", code: "provider_kind"),
            .onNode(.ready, cause: nil), .onNode(.needsSignIn, cause: "Sign in again."), .direct,
        ])
        XCTAssertEqual(listing.rows.map(\.status.title), [
            "Will switch when your own server has caught up", "Problem", "On your own server", "Needs sign-in", "Synced from this \(ThisDevice.name)",
        ])

        let moving = SyncNodeMailAccountListing(nodeRows: [], directAccounts: [pat, gil], movingEmail: "PAT@example.test")
        XCTAssertEqual(moving.rows.map(\.status), [.moving, .direct])
        let failed = SyncNodeMailAccountListing(
            nodeRows: [], directAccounts: [pat],
            results: [.init(account: pat, outcome: .failed("Couldn’t.", code: nil))]
        )
        XCTAssertEqual(failed.rows.map(\.status), [.problem("Couldn’t.", code: nil)], "a failed move says why after the card closes")
        let stuck = SyncNodeMailAccountListing(
            nodeRows: [.init(identity: "pat@example.test", health: .needsSignIn)], directAccounts: [pat], pendingSwitches: [pat.id: .waiting]
        )
        XCTAssertEqual(stuck.rows.map(\.status), [.waitingForNode(.needsSignIn)], "waiting won't help an account the Node can't sign in to")
    }

    func testAccountKindsComeFromTheSignInMethodAndServer() {
        XCTAssertEqual(PlainpostSyncAccountKind.classify(imapHost: "imap.gmail.com", method: .password), .gmail)
        XCTAssertEqual(PlainpostSyncAccountKind.classify(imapHost: "IMAP.GoogleMail.com", method: .password), .gmail)
        XCTAssertEqual(PlainpostSyncAccountKind.classify(imapHost: "x", method: .googleOAuth), .gmail)
        XCTAssertEqual(PlainpostSyncAccountKind.classify(imapHost: "x", method: .microsoftOAuth), .outlook)
        XCTAssertEqual(PlainpostSyncAccountKind.classify(imapHost: "imap.mail.me.com", method: .password), .password)
        XCTAssertEqual(pat.kind, .password, "an account is a password account unless said otherwise")
    }

    func testTheMoveCardSaysWhatAGmailAccountStillNeeds() async {
        let gmail = SyncNodeAccountMoveModel.Account(id: AccountID("g"), email: "pat@gmail.com", kind: .gmail)
        let model = SyncNodeAccountMoveModel { _ in .appPasswordRequired }
        model.refresh(directAccounts: [gmail])
        await model.moveOne(gmail.id)
        XCTAssertEqual(model.results.first?.appPasswordLine, "pat@gmail.com needs a Gmail app password. Use Finish connecting accounts.")
        XCTAssertEqual(model.summaryTitle, "Couldn’t move pat@gmail.com")
        XCTAssertEqual(model.directAccounts, [gmail], "not moved")
    }

    #if os(macOS)
    /// The Mac's hook sends the account and password to the service and reads its answer.
    func testTheMacHookReachesTheServiceCommandWithTheAccountAndPassword() async throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("move-hook-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("plainpost.sqlite").path)
        try store.migrate()
        let client = AccountCommandRecorder(answer: .init(move: .moved))
        let mac = MacSyncNodeAccounts(serviceClient: client, store: store)
        let hook = try XCTUnwrap(mac.model.moveWithAppPassword)
        let outcome = await hook(AccountID("g"), "abcdefghijklmnop")
        XCTAssertEqual(outcome, .moved)
        XCTAssertEqual(client.commands.filter { $0 != .state }, [.moveWithAppPassword(accountID: "g", appPassword: .init(value: "abcdefghijklmnop"))])
        client.answer = .init(move: .appPasswordRequired)
        let again = await hook(AccountID("g"), "abcdefghijklmnop")
        XCTAssertEqual(again, .appPasswordRequired)
    }
    #endif
}

#if os(macOS)
private final class AccountCommandRecorder: PlainpostServiceClientProtocol, @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [PlainpostNodeAccountCommand] = []
    private var reply: PlainpostNodeAccountReply
    init(answer: PlainpostNodeAccountReply) { reply = answer }
    var commands: [PlainpostNodeAccountCommand] { lock.withLock { recorded } }
    var answer: PlainpostNodeAccountReply {
        get { lock.withLock { reply } }
        set { lock.withLock { reply = newValue } }
    }

    func status() async throws -> PlainpostVaultStatus { throw PlainpostServiceClientError.operationFailed }
    func unlock(reason: String) async throws {}
    func lock() async throws {}

    func performNodeAccountCommand(_ command: PlainpostNodeAccountCommand) async throws -> PlainpostNodeAccountReply {
        lock.withLock { recorded.append(command) }
        return lock.withLock { reply }
    }
}
#endif
