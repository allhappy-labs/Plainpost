#if DEBUG
import Foundation
import GRDB
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostDB
import PlainpostIOSRuntime
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostSecrets
import XCTest
@testable import PlainpostUI
import PlainpostNodeSeeding
import PlainpostTestSupport

/// A search's Node phase over a real writer core (P6-n2): the core's own lane, custody signing, `NodeSearch` and its
/// on-demand mirror, with the Node's wire answered in process by `SearchFixtureNode` through `DebugRouteNodeToHost`
/// (`IOSCoreNodeClient.debugFixture`, the iPhone's UI fixture route; the core runs with debugHooks). The store has
/// two Node-backed accounts in node mode, one in fallback mode and a Direct one.
final class CoreNodeSearchFixture: @unchecked Sendable {
    static let nodeID = "aaaaaaaa-bbbb-4ccc-8ddd-0000000000a5"
    static let nodeLogical = LogicalMailboxID(rawValue: Data(repeating: 1, count: 32))!
    static let secondLogical = LogicalMailboxID(rawValue: Data(repeating: 3, count: 32))!
    static let fallbackLogical = LogicalMailboxID(rawValue: Data(repeating: 2, count: 32))!

    static let nodeAccount = Account(id: AccountID("acc-node"), displayName: "Node", email: EmailAddress("node@gmail.com"),
                                     imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
    static let secondAccount = Account(id: AccountID("acc-second"), displayName: "Second", email: EmailAddress("second@gmail.com"),
                                       imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
    static let fallbackAccount = Account(id: AccountID("acc-fallback"), displayName: "Fallback", email: EmailAddress("fb@gmail.com"),
                                         imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
    static let directAccount = Account(id: AccountID("acc-direct"), displayName: "Direct", email: EmailAddress("d@example.test"),
                                       imapHost: "imap.example.test", smtpHost: "smtp.example.test")

    let directory: URL
    let core: PlainpostCore
    let store: SQLiteMailStore
    let node: SearchFixtureNode
    let client: IOSCoreNodeClient

    init(node: SearchFixtureNode = SearchFixtureNode()) async throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("core-node-search-\(UUID().uuidString.prefix(8))", isDirectory: true)
        let url = directory.appendingPathComponent("plainpost.sqlite")
        let coreFile = SQLiteMailStore.coreStoreURL(besideDatabase: url)
        try FileManager.default.createDirectory(at: coreFile.deletingLastPathComponent(), withIntermediateDirectories: true)
        // The process's host-request registry answers the core: custody, facts, the switch, the fixture's wire.
        core = try PlainpostCore(
            configuration: .init(dataDirectory: coreFile.deletingLastPathComponent(), role: .writer, debugHooks: true),
            hostHandler: { request in try await CoreHostRequests.answer(request) })
        try Self.openCoreStore(core)
        store = try SQLiteMailStore(path: url.path, coreStore: .file(coreFile.path))
        try store.migrate()
        try store.cacheAccounts([Self.nodeAccount, Self.secondAccount, Self.fallbackAccount, Self.directAccount])
        let writer = CoreNodeMirrorStore(core: core, appStore: store)
        for (account, logical) in [(Self.nodeAccount, Self.nodeLogical), (Self.secondAccount, Self.secondLogical),
                                   (Self.fallbackAccount, Self.fallbackLogical)] {
            let current = try store.mailSource(accountID: account.id)
            _ = try writer.replaceMailSource(current.nodeBacked(
                nodeID: Self.nodeID, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(logical),
                providerIdentity: account.email.rawValue), expectedGeneration: current.generation)
        }
        let fallback = try store.mailSource(accountID: Self.fallbackAccount.id)
        _ = try writer.replaceMailSource(fallback.withMode(.fallback), expectedGeneration: fallback.generation)

        self.node = node
        client = try IOSCoreNodeClient.debugFixture(nodeID: Self.nodeID, endpoint: "https://node.example.ts.net:443") { method, path, body in
            try await node.answer(method: method, path: path, body: body)
        }
        client.attach(core: core, store: store, moving: { true }, observeEvents: nil)
        // Routes the core's lane to the fixture, opens the vault and leaves the membership's client running: a search
        // naming no Node account (what the phase sends, #76) asks the Node of a running client's config, and an
        // account whose Node no client serves isn't searched.
        try await client.start()
    }

    /// The phase both apps build (`PlainpostAppRuntime.makeNodeSearchPhase`), over this fixture's client.
    func phase() -> CoreNodeSearchPhase {
        guard let page = client.handle.nodeSearch else { preconditionFailure("the handle carries the Node page") }
        return CoreNodeSearchPhase(store: store, page: page)
    }

    /// Stops the fixture: the core, then the app store's connections. The files stay until `removeFiles(at:)`, called
    /// once the fixture is gone (the store holds the core's file open until it goes; `CoreUserRecordFixture.close`).
    func close() {
        CoreNodeSessionHost.install(nil)
        CoreNodeSwitchHost.install(nil)
        core.close()
        try? store.databasePool.close()
    }

    /// A closed fixture's files, once nothing holds the fixture.
    static func removeFiles(at directory: URL) {
        FileManager.default.removeSQLiteDatabase(at: directory)
        try? FileManager.default.removeItem(at: directory)
    }

    /// The core creates its file on its first store op; this one writes nothing.
    private static func openCoreStore(_ core: PlainpostCore) throws {
        let response = try core.callRaw(Data(#"{"request":{"kind":"ApplyMirrorBatch","ops":[{"kind":"ScheduleMirrorAuditRetry","accountID":"-","nodeMessageIDs":["-"],"at":0}]}}"#.utf8))
        guard String(decoding: response, as: UTF8.self).contains(#""ok":true"#) else {
            throw NSError(domain: "CoreNodeSearchFixture", code: 1,
                          userInfo: [NSLocalizedDescriptionKey: String(decoding: response, as: UTF8.self)])
        }
    }
}

/// The fixture's Node: `/v1/search` scripted per request (search v2), the hits' messages served for the on-demand
/// mirror (`/v1/mail/mirror/coordinates`, `/v1/mail/messages/<logical>/<token>`), and `hosted.v1` in its capabilities.
actor SearchFixtureNode {
    enum Answer {
        /// `owners` nil: every hit is the first Node account's.
        case page([String], next: String, bodySearched: Bool, owners: [LogicalMailboxID]? = nil)
        case problem(Int, NodeSyncProblem)
        /// Holds the request until the test releases it (cancellation).
        case hold
    }

    private let url = URL(string: "https://node.example.ts.net:443")!
    private var script: [Answer]
    private var searches: [NodeSyncSearchRequest] = []
    private var coordinateRequests: [[String]] = []
    private var owners: [String: LogicalMailboxID] = [:]
    private var uids: [String: UInt32] = [:]
    private var held: CheckedContinuation<Void, Never>?
    private let hosted: Bool
    private var everyPage: (@Sendable (Int) -> [String])?
    private var everyPageServed = 0

    init(_ script: [Answer] = [], hosted: Bool = true) {
        self.script = script
        self.hosted = hosted
    }

    func push(_ answers: [Answer]) { script.append(contentsOf: answers) }
    /// Every search from now on is a last page of `ids(n)` (the n-th such page's hits), all the first account's.
    func answerEveryPage(_ ids: @escaping @Sendable (Int) -> [String]) { everyPage = ids }
    func searchRequests() -> [NodeSyncSearchRequest] { searches }
    func mirroredBatches() -> [[String]] { coordinateRequests }
    func isHolding() -> Bool { held != nil }
    func release() { held?.resume(); held = nil }

    func answer(method: String, path: String, body: Data) async throws -> NodeHTTPResponse {
        switch path {
        case "/v1/capabilities":
            let features = hosted ? [NodeSyncCapabilities.hosted, NodeSyncCapabilities.providerSearch] : [NodeSyncCapabilities.providerSearch]
            return ok(try NodeSyncPlatformCodec.encodeCapabilities(try NodeSyncCapabilities(features: features)))
        case "/v1/search":
            let request = try NodeSyncCodec.decodeSearchRequestV2(body)
            searches.append(request)
            let next: Answer
            if let everyPage {
                next = .page(everyPage(everyPageServed), next: "", bodySearched: true)
                everyPageServed += 1
            } else {
                guard !script.isEmpty else { return status(500) }
                next = script.removeFirst()
            }
            switch next {
            case let .page(ids, next, bodySearched, pageOwners):
                let owned = pageOwners ?? ids.map { _ in CoreNodeSearchFixture.nodeLogical }
                for (id, owner) in zip(ids, owned) {
                    owners[id] = owner
                    if uids[id] == nil { uids[id] = UInt32(uids.count + 1) }
                }
                return ok(try NodeSyncCodec.encodeSearchPageV2(try NodeSyncSearchPage(
                    messages: ids.map(Self.message), nextCursor: next, revision: "7", bodySearched: bodySearched, owners: owned)))
            case let .problem(code, category):
                return NodeHTTPResponse(statusCode: code, url: url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: category)))
            case .hold:
                await withCheckedContinuation { held = $0 }
                return status(503)
            }
        case "/v1/mail/mirror/coordinates":
            let request = try NodeSyncMailModeCodec.decodeMirrorCoordinatesRequest(body)
            coordinateRequests.append(request.messageIDs)
            let records = try request.messageIDs.compactMap { id -> NodeSyncMirrorCoordinate? in
                guard let owner = owners[id] else { return nil }
                return try NodeSyncMirrorCoordinate(memberships: [try NodeSyncMirrorMembership(
                    flags: [], logicalMailboxID: owner, mailboxPath: "INBOX", uid: uids[id] ?? 1, uidValidity: 1
                )], messageID: id, rfcMessageID: "<\(id)@fixture.test>")
            }
            return ok(try NodeSyncMailModeCodec.encodeMirrorCoordinatesResult(try NodeSyncMirrorCoordinatesResult(records: records)))
        case let path where path.hasPrefix("/v1/mail/messages/"):
            let segments = path.dropFirst("/v1/mail/messages/".count).split(separator: "/", omittingEmptySubsequences: false)
            guard segments.count == 2, let scope = try? NodeSyncCodec.decodeLogicalMailboxID(String(segments[0])),
                  let id = Self.decodeMessageToken(String(segments[1])), owners[id] == scope else { return status(404) }
            return ok(try NodeSyncCodec.encodeMessageResult(try NodeSyncMessageResult(message: Self.message(id))))
        default:
            return status(404)
        }
    }

    static func message(_ id: String) -> NodeSyncMessage {
        NodeSyncMessage(
            attachments: [], bcc: [], cc: [], conversationKey: "cv1_0123456789abcdef0123456789abcdef01234567", flags: ["seen"],
            from: [NodeSyncAddress(displayName: "Harbour Tours", mailbox: "tours@example.test")],
            htmlBody: NodeSyncBody(state: .absent, value: nil), id: id,
            inReplyTo: [], labels: ["inbox"], receivedAt: "2025-03-02T09:00:00Z", references: [],
            replyTo: [], sentAt: "2025-03-02T09:00:00Z", subject: "Lighthouse \(id)",
            textBody: NodeSyncBody(state: .complete, value: "Your lighthouse tour starts at the north pier."),
            threadID: "thread-\(id)", to: [NodeSyncAddress(displayName: "", mailbox: "node@gmail.com")]
        )
    }

    private static func decodeMessageToken(_ token: String) -> String? {
        var base64 = token.replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/")
        base64 += String(repeating: "=", count: (4 - base64.count % 4) % 4)
        return Data(base64Encoded: base64).flatMap { String(data: $0, encoding: .utf8) }
    }

    private func ok(_ body: Data) -> NodeHTTPResponse { NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: body) }
    private func status(_ code: Int) -> NodeHTTPResponse { NodeHTTPResponse(statusCode: code, url: url, headers: [:], body: Data()) }
}
#endif
