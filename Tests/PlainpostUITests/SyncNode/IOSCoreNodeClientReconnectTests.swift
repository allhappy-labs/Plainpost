#if DEBUG
import Foundation
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostIOSRuntime
import PlainpostNodeSeeding
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostSecrets
import XCTest

/// Reconnect from the setup page, the accounts' half (the owner's iPhone, 2026-11-18): an older build had released
/// both Node-backed accounts to Direct when the membership went, so after Reconnect they must go back to the Node
/// with their mail kept here, the way a join's do. Reconnect saves the membership and tells the host the session
/// changed; the host starts the Node client (`IOSCoreNodeClient.start`, the Mac service's `refresh` alike), and the
/// writer core's switcher gives every Direct account the Node also has a pending switch and switches it in place
/// once the Node's copy is ready. An account the Node doesn't have stays Direct. A real writer core, with the
/// Node's wire answered in process (`IOSCoreNodeClient.debugFixture`, its membership lost and then back).
final class IOSCoreNodeClientReconnectTests: XCTestCase {
    private static let nodeID = "aaaaaaaa-bbbb-4ccc-8ddd-0000000000b7"
    private static let logical = LogicalMailboxID(rawValue: Data(repeating: 5, count: 32))!
    private static let onNode = Account(id: AccountID("acc-on-node"), displayName: "On the Node", email: EmailAddress("olha@gmail.com"),
                                        imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
    private static let directOnly = Account(id: AccountID("acc-direct-only"), displayName: "Here only", email: EmailAddress("olha@example.test"),
                                            imapHost: "imap.example.test", smtpHost: "smtp.example.test")

    func testAfterReconnectTheDirectAccountsTheNodeHasGoBackToItWithTheirMailKept() async throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("ios-node-reconnect-\(UUID().uuidString.prefix(8))", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let url = directory.appendingPathComponent("plainpost.sqlite")
        let coreFile = SQLiteMailStore.coreStoreURL(besideDatabase: url)
        try FileManager.default.createDirectory(at: coreFile.deletingLastPathComponent(), withIntermediateDirectories: true)
        let core = try PlainpostCore(
            configuration: .init(dataDirectory: coreFile.deletingLastPathComponent(), role: .writer, debugHooks: true),
            hostHandler: { request in try await CoreHostRequests.answer(request) })
        defer {
            CoreNodeSessionHost.install(nil)
            CoreNodeSwitchHost.install(nil)
            core.close()
        }
        _ = try core.callRaw(Data(#"{"request":{"kind":"ApplyMirrorBatch","ops":[{"kind":"ScheduleMirrorAuditRetry","accountID":"-","nodeMessageIDs":["-"],"at":0}]}}"#.utf8))
        let store = try SQLiteMailStore(path: url.path, coreStore: .file(coreFile.path))
        try store.migrate()
        // Both accounts are Direct here, with their mail: what the older build's release left.
        try store.cacheAccounts([Self.onNode, Self.directOnly])
        for account in [Self.onNode, Self.directOnly] {
            let thread = ThreadID("thr-\(account.id.rawValue)")
            try store.cacheThread(MailThread(id: thread, accountID: account.id, subjectNormalized: "harbour tour", participantEmails: []))
            try store.cacheMessage(MessageSummary(
                id: MessageID("msg-\(account.id.rawValue)"), threadID: thread, from: EmailAddress("tours@example.test"),
                subject: "Harbour tour", preview: "Your tour starts at the north pier.", smartCategory: .personal,
                sentAt: Date(timeIntervalSince1970: 1_794_000_000)))
        }
        func kind(_ account: Account) throws -> AccountMailSourceKind? {
            try store.mailSources().first { $0.accountID == account.id }?.kind ?? .direct
        }
        XCTAssertEqual(try kind(Self.onNode), .direct)
        // The accounts are the core's registry (CR-6), which its switcher reads; the seeded rows are in it.
        let engine = CoreMailEngine(core: core, consumer: "ios-reconnect-test")
        XCTAssertEqual(try store.registryAccounts().map(\.accountID).sorted(),
                       [Self.onNode.id.rawValue, Self.directOnly.id.rawValue].sorted())

        let membership = Membership()
        let node = ReconnectFixtureNode(identity: Self.onNode.email.rawValue, logical: Self.logical)
        let client = try IOSCoreNodeClient.debugFixture(nodeID: Self.nodeID, endpoint: "https://reconnect.example.ts.net:443",
                                                        member: { membership.present }) { method, path, body in
            try await node.answer(method: method, path: path, body: body)
        }
        client.attach(core: core, store: store, moving: { false }, observeEvents: nil)

        // No membership (the setup page): the client starts nothing and nothing moves.
        try await client.start()
        let asked = await node.catalogReads
        XCTAssertEqual(asked, 0, "no Node account: the Node isn't asked")
        XCTAssertEqual(try kind(Self.onNode), .direct)

        // Reconnect saved the membership; the host starts the client.
        membership.present = true
        try await client.start()
        for _ in 0..<300 where try kind(Self.onNode) != .nodeBacked { try await Task.sleep(for: .milliseconds(50)) }
        try await client.stop()

        let source = try XCTUnwrap(store.mailSources().first { $0.accountID == Self.onNode.id })
        XCTAssertEqual(source.kind, .nodeBacked, "the account the Node has is the Node's again")
        XCTAssertEqual(source.nodeID?.lowercased(), Self.nodeID)
        XCTAssertEqual(source.providerIdentity, Self.onNode.email.rawValue)
        XCTAssertEqual(try kind(Self.directOnly), .direct, "the Node doesn't have this one: it stays Direct")
        XCTAssertEqual(store.messages(accountID: Self.onNode.id).map(\.id), [MessageID("msg-\(Self.onNode.id.rawValue)")],
                       "switched in place: its mail here is kept")
        XCTAssertEqual(store.messages(accountID: Self.directOnly.id).count, 1)
        let accounts = store.accounts.map(\.id)
        XCTAssertEqual(Set(accounts), [Self.onNode.id, Self.directOnly.id], "no second account for the same address")
        withExtendedLifetime(engine) {}
    }

    private final class Membership: @unchecked Sendable {
        private let lock = NSLock()
        private var value = false
        var present: Bool {
            get { lock.withLock { value } }
            set { lock.withLock { value = newValue } }
        }
    }
}

/// The reconnected Node: it lists one ready Gmail account; every other route is a 404 (the mirror's, the
/// calendar's), which the switch doesn't need.
private actor ReconnectFixtureNode {
    private let url = URL(string: "https://reconnect.example.ts.net:443")!
    private let identity: String
    private let logical: LogicalMailboxID
    private(set) var catalogReads = 0

    init(identity: String, logical: LogicalMailboxID) {
        self.identity = identity
        self.logical = logical
    }

    func answer(method: String, path: String, body: Data) async throws -> NodeHTTPResponse {
        switch (method, path) {
        case ("GET", "/v1/mail/accounts"):
            catalogReads += 1
            let account = try NodeSyncMailAccount(assignments: [
                NodeSyncDiscoveredMailbox(displayName: "Inbox", logicalMailboxID: logical, mailboxHandle: "INBOX", role: "inbox", authorityEpoch: "1"),
            ], logicalMailboxID: logical, primary: true, providerIdentity: identity, providerKind: "gmail", state: .ready)
            return NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: try NodeSyncMailModeCodec.encodeMailAccountsResult(
                NodeSyncMailAccountsResult(accounts: [account], primaryState: .available)))
        default:
            return NodeHTTPResponse(statusCode: 404, url: url, headers: [:], body: Data())
        }
    }
}
#endif
