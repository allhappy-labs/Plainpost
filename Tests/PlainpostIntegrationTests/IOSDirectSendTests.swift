import Foundation
import XCTest
import PlainpostCoreBridge
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostOperationRuntime
import PlainpostSecrets
import PlainpostIOSRuntime
import PlainpostTestSupport
import PlainpostUI
import PlainpostNodeSeeding

/// The phone's Direct send runs in its writer core (P4-f1; `IOSWriteBoundaryTests` sends through
/// it). These cover what stays in Swift: the composer's sender refusing without the core, and the
/// app DB's send-intent rows that a source handover checks.
final class IOSDirectSendTests: XCTestCase {
    override func setUp() {
        super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    func testSendWithoutTheMailCoreRefusesBeforeAnythingLeaves() async throws {
        let fixture = try await Fixture(port: 9)
        let sender = IOSDirectComposerSender(store: fixture.store, coreMail: nil)
        do {
            _ = try await sender.send(draft: fixture.draft)
            XCTFail("A send ran without the mail core")
        } catch {
            XCTAssertEqual(error as? PlainpostError, LocalOperationRuntime.mailRunsInCore)
        }
        XCTAssertNil(try fixture.store.directSendIntent(draftID: fixture.draft.id, contentHash: fixture.draft.contentHash))
        XCTAssertEqual(try fixture.store.draft(id: fixture.draft.id), fixture.draft)
    }

    func testSubmittingAtRestartIsVisibleAsUncertainAndBlocksSourceHandover() async throws {
        let fixture = try await Fixture(port: 9)
        _ = try fixture.store.reserveDirectSend(draftID: fixture.draft.id, contentHash: fixture.draft.contentHash, accountID: fixture.account.id)
        try fixture.store.markDirectSendSubmitting(draftID: fixture.draft.id, contentHash: fixture.draft.contentHash)
        let reopened = try SQLiteMailStore(path: fixture.url.path)
        try reopened.migrate()
        XCTAssertEqual(try reopened.directSendIntent(draftID: fixture.draft.id, contentHash: fixture.draft.contentHash)?.state, .submitting)
        XCTAssertEqual(try reopened.uncertainDirectSendIntents(accountID: fixture.account.id).map(\.draftID), [fixture.draft.id])
        let direct = try reopened.mailSource(accountID: fixture.account.id)
        let node = direct.nodeBacked(
            nodeID: "A5BE1F45-6473-4D29-BC58-18B63F13B1EA",
            logicalMailboxID: String(repeating: "A", count: 43),
            providerIdentity: fixture.account.email.rawValue
        )
        do {
            _ = try reopened.replaceMailSource(node, expectedGeneration: direct.generation)
            XCTFail("Uncertain send permitted source handover")
        } catch NodeMailModeStoreError.directSendUnresolved {}
        catch { XCTFail("Expected unresolved-send refusal, got \(error)") }
        XCTAssertEqual(try reopened.mailSource(accountID: fixture.account.id), direct)
    }

    func testSettlingSentIntentPreservesANewerDraftRevision() async throws {
        let fixture = try await Fixture(port: 9)
        let original = fixture.draft
        let intent = try fixture.store.reserveDirectSend(
            draftID: original.id, contentHash: original.contentHash, accountID: original.accountID
        )
        try fixture.store.markDirectSendSubmitting(intent, allowImplicitDirectSource: false)
        let edited = try fixture.store.updateDraft(
            id: original.id, patch: DraftPatch(bodyPlain: "A newer edit"),
            actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
        )

        try fixture.store.markDirectSendSent(intent, allowImplicitDirectSource: false)

        XCTAssertEqual(try fixture.store.draft(id: original.id), edited)
        XCTAssertEqual(try fixture.store.directSendIntent(
            draftID: original.id, contentHash: original.contentHash
        )?.state, .sent)
    }

    private struct Fixture {
        let url: URL
        let store: SQLiteMailStore
        let vault: InMemoryCredentialVault
        let account: Account
        let draft: Draft

        init(port: Int, explicitSource: Bool = true, names: Bool = false) async throws {
            url = SQLiteTestFiles.databaseURL("ios-direct-send")
            store = try SQLiteMailStore(path: url.path)
            try store.migrate()
            account = Account(id: AccountID("acc_send"), displayName: "Me", email: EmailAddress("me@example.com"), imapHost: "127.0.0.1", smtpHost: "127.0.0.1", smtpPort: port)
            let inbox = Mailbox(id: MailboxID("mbx_send_inbox"), accountID: account.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox")
            let source = try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil, providerIdentity: nil, generation: 1)
            if explicitSource {
                try store.cacheAccountSetup(account: account, inbox: inbox, source: source)
            } else {
                try store.cacheAccountSetup(account: account, inbox: inbox)
            }
            vault = InMemoryCredentialVault()
            try await vault.store(Data("secret".utf8), for: MailCredentialKeys.smtpPassword(account.id))
            let proposed = names
                ? Draft(id: DraftID("drf_send"), accountID: account.id, from: account.email,
                        to: [EmailAddress("friend@example.com"), EmailAddress("jane@example.com")], cc: [EmailAddress("cc@example.com")],
                        bcc: [EmailAddress("hidden@example.com")], subject: "Hello", bodyPlain: "Body", createdBy: "local-user",
                        aiGenerated: false, sourceThreadID: nil,
                        recipientNames: ["friend@example.com": "Friend Name", "jane@example.com": "Doe, Jane",
                                         "cc@example.com": "Jürgen", "hidden@example.com": "Hidden"])
                : Draft(id: DraftID("drf_send"), accountID: account.id, from: account.email, to: [EmailAddress("friend@example.com")], cc: [], bcc: [], subject: "Hello", bodyPlain: "Body", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil)
            draft = try store.createDraft(proposed, actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser))
        }
    }
}
