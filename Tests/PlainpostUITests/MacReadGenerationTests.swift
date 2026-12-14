import PlainpostCore
@testable import PlainpostDB
import PlainpostNodeSeeding
import PlainpostRuntimeTestSupport
import PlainpostTestSupport
import XCTest
@testable import PlainpostUI

/// #79: the Mac's person actions carry the source generation its lists read each message's account at, as the
/// iPhone's do (#75), so the core refuses an action on a message read before its account moved Direct ↔ Sync Node.
final class MacReadGenerationTests: XCTestCase {
    func testTheServiceAdapterNamesTheAccountAndTheGenerationItsListReadAt() throws {
        let adapter = PlainpostServiceInboxMailActionAdapter(
            serviceClient: RuntimeServiceClientFake(),
            accountOf: { $0.rawValue == "unknown" ? nil : AccountID("acct-a") },
            readGeneration: { id, owner in id.rawValue == "unread" || owner != AccountID("acct-a") ? nil : 4 })
        XCTAssertEqual(try adapter.personActionSource(MessageID("m1")), PersonActionSource(accountID: "acct-a", generation: 4))
        // No list read it, or its message is gone: unfenced, as every Mac action was before.
        XCTAssertNil(try adapter.personActionSource(MessageID("unread")))
        XCTAssertNil(try adapter.personActionSource(MessageID("unknown")))
        // Without a read state (the default) nothing is fenced.
        XCTAssertNil(try PlainpostServiceInboxMailActionAdapter(serviceClient: RuntimeServiceClientFake())
            .personActionSource(MessageID("m1")))
    }

    @MainActor
    func testTheMacInboxRecordsTheGenerationItReadAndKeepsItAfterASwitch() async throws {
        let databaseURL = SQLiteTestFiles.databaseURL("mac-read-generations")
        defer { FileManager.default.removeSQLiteDatabase(at: databaseURL) }
        let account = PlainpostFixtures.personalAccount
        let seed = try SQLiteMailStore(path: databaseURL.path)
        try seed.migrate()
        try seed.cacheAccounts([account])
        _ = try seed.replaceMailSource(
            AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil,
                              providerIdentity: nil, generation: 1),
            expectedGeneration: 0)
        _ = try seed.commitIncomingMessage(
            MessageSummary(id: MessageID("msg_mac"), threadID: nil, from: EmailAddress("pat@example.com"),
                           subject: "Hello", preview: "Hi", smartCategory: .personal),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            attachments: [], accountID: account.id, mailboxPath: "INBOX", uidValidity: 1, uid: 1,
            notificationEligible: false)

        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(databaseURL: databaseURL, serviceClient: RuntimeServiceClientFake()),
            notificationScheduler: NoopLocalNotificationScheduler())
        defer { Task { await runtime.shutdown() } }
        XCTAssertTrue(runtime.recordsReadGenerations)
        XCTAssertNil(runtime.deviceDirectReadGeneration(for: MessageID("msg_mac"), owner: account.id))

        let inbox = await runtime.makeInboxSelectionViewModelAsync(selectedMessageID: nil)
        XCTAssertTrue(inbox.classicRows.contains { $0.id == "msg_mac" }, "\(inbox.classicRows.map { $0.id }) \(inbox.mailboxLoadFailure ?? "")")
        XCTAssertEqual(runtime.deviceDirectReadGeneration(for: MessageID("msg_mac"), owner: account.id), 1)
        let source = try runtime.makeInboxMailActionViewModel().handler.personActionSource(MessageID("msg_mac"))
        XCTAssertEqual(source, PersonActionSource(accountID: account.id.rawValue, generation: 1))

        // The account moves to its Sync Node: the row the person still sees was read at 1, which the core refuses.
        let current = try seed.mailSource(accountID: account.id)
        _ = try seed.replaceMailSource(
            current.nodeBacked(nodeID: "00112233-4455-6677-8899-aabbccddeeff",
                               logicalMailboxID: String(repeating: "A", count: 43), providerIdentity: account.email.rawValue),
            expectedGeneration: current.generation)
        XCTAssertEqual(runtime.deviceDirectReadGeneration(for: MessageID("msg_mac"), owner: account.id), 1)
    }
}
