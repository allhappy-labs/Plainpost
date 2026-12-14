#if DEBUG
import Foundation
import GRDB
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
@testable import PlainpostDB
import PlainpostIOSRuntime
@testable import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostSecrets
import XCTest
@testable import PlainpostUI
import PlainpostNodeSeeding
import PlainpostTestSupport

/// Swift's record kinds through a real writer core (P6-u4): the core's user-record engine, its lane and custody
/// signing, with the Node's user-record routes answered in process by `UserRecordFixtureNode` through
/// `DebugRouteNodeToHost` (as `CoreNodeSearchFixture`). The store has one Node-backed account; `pump` is the pump both
/// apps' runtimes run, and `sync()` one round as the runtime makes it (pump, the core's pass, pump).
final class CoreUserRecordFixture: @unchecked Sendable {
    static let nodeID = "aaaaaaaa-bbbb-4ccc-8ddd-0000000000b6"
    /// The device's Node account (`IOSCoreNodeClient.debugFixture`'s): the lane the core's pass runs on.
    static let nodeAccountID = "0f0f0f0f-0f0f-4f0f-8f0f-0f0f0f0f0f0f"
    static let logical = LogicalMailboxID(rawValue: Data(repeating: 4, count: 32))!
    static let account = Account(id: AccountID("acc-node"), displayName: "Node", email: EmailAddress("node@gmail.com"),
                                 imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")

    let directory: URL
    let core: PlainpostCore
    let store: SQLiteMailStore
    let node: UserRecordFixtureNode
    let client: IOSCoreNodeClient
    let pump: CoreUserRecordPump

    /// - Parameter settled: wait for the pass the client's start may leave running (its tick's), so the test begins
    ///   with no pass running and nothing it does races one. False: begin at once, a pass maybe still running.
    init(node: UserRecordFixtureNode = UserRecordFixtureNode(), legacy: UserDefaults? = nil, settled: Bool = true) async throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("core-user-records-\(UUID().uuidString.prefix(8))", isDirectory: true)
        let url = directory.appendingPathComponent("plainpost.sqlite")
        let coreFile = SQLiteMailStore.coreStoreURL(besideDatabase: url)
        try FileManager.default.createDirectory(at: coreFile.deletingLastPathComponent(), withIntermediateDirectories: true)
        core = try PlainpostCore(
            configuration: .init(dataDirectory: coreFile.deletingLastPathComponent(), role: .writer, debugHooks: true),
            hostHandler: { request in try await CoreHostRequests.answer(request) })
        let response = try core.callRaw(Data(#"{"request":{"kind":"ApplyMirrorBatch","ops":[{"kind":"ScheduleMirrorAuditRetry","accountID":"-","nodeMessageIDs":["-"],"at":0}]}}"#.utf8))
        XCTAssertTrue(String(decoding: response, as: UTF8.self).contains(#""ok":true"#))
        CoreMailStoreWriter.install(on: core)
        store = try SQLiteMailStore(path: url.path, coreStore: .file(coreFile.path))
        try store.migrate()
        try store.cacheAccounts([Self.account])
        let current = try store.mailSource(accountID: Self.account.id)
        _ = try CoreNodeMirrorStore(core: core, appStore: store).replaceMailSource(current.nodeBacked(
            nodeID: Self.nodeID, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(Self.logical),
            providerIdentity: Self.account.email.rawValue), expectedGeneration: current.generation)
        self.node = node
        client = try IOSCoreNodeClient.debugFixture(nodeID: Self.nodeID, endpoint: "https://node.example.ts.net:443") { method, path, body in
            try await node.answer(method: method, path: path, body: body)
        }
        client.attach(core: core, store: store, moving: { true }, observeEvents: nil)
        await client.configureForBackground()
        pump = CoreUserRecordPump(store: store, legacy: legacy.map { LegacyNodeUserRecordSyncState(defaults: $0) })
        if settled { try await untilNoPassRuns() }
    }

    /// The core's pass with the Node (`UserRecordSync`, forced), as the Node client's tick runs it.
    ///
    /// The client's start in `init` (`configureForBackground`) can leave a pass of its own tick running, and a forced
    /// call made while one runs answers empty at once (the running pass goes around again, later): the call is made
    /// only once no pass runs, so it runs the pass itself and answers what that pass did. Nothing starts another pass
    /// meanwhile (the client is stopped; its tick runs passes only while it runs). Made again if the pass reached no
    /// Node.
    @discardableResult
    func corePass() async throws -> CoreAPIV1.UserRecordSyncResult {
        guard let writer = store.coreMailWriter else { throw CoreWriteBoundaryError.noCoreWriter(function: #function) }
        var result = CoreAPIV1.UserRecordSyncResult(pulled: 0, pushed: 0, rejectedOperationIDs: [], failedKinds: [], waitingKinds: [], unsupported: false, failed: false)
        for _ in 0..<100 {
            try await untilNoPassRuns()
            let before = await node.requests
            result = try await writer.syncCoreUserRecords(nodeAccountID: Self.nodeAccountID, force: true, kinds: [])
            if await node.requests > before { return result }
        }
        XCTFail("no user-record pass reached the Node")
        return result
    }

    /// Until the core's user-record engine runs no pass. An empty state import is the probe: the engine refuses an
    /// import while a pass runs (`ImportUserRecordSyncState` answers merged false) and takes an empty one, changing
    /// nothing, otherwise. (A quiet spell on the Node said this before: on a busy simulator a pass can go well over a
    /// second between two requests, and a forced call made then answered empty while the pass went on.)
    private func untilNoPassRuns() async throws {
        let deadline = ContinuousClock.now + .seconds(30)
        while try !store.importUserRecordSyncState(.init(nodes: [])) {
            guard ContinuousClock.now < deadline else {
                XCTFail("a user-record pass still runs after 30 s")
                return
            }
            try await Task.sleep(for: .milliseconds(20))
        }
    }

    /// One round as the runtime makes it (`PlainpostAppRuntime.syncUserRecords`).
    @discardableResult
    func sync() async throws -> CoreAPIV1.UserRecordSyncResult {
        await pump.run()
        let result = try await corePass()
        await pump.run()
        return result
    }

    /// Stops the fixture: the core (its close waits for its own work and closes its files), then the app store's
    /// connections. The files stay until `removeFiles(at:)`, called once the fixture is gone: the store holds the core's
    /// file open until it goes (its test reader core), and deleting a file a connection still has open is SQLite's
    /// "vnode unlinked while in use".
    func close() {
        CoreMailStoreWriter.uninstall(from: core)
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
}

/// The Node's user records in memory (the Go `nodetest` semantics): one revision per write, last arrival wins, an
/// operation ID replays its first answer, a cursor ahead of the head is stale. A write that names an expected revision
/// other than the record's answers 409 with the stored record (user_records_cas.v1); tenant-scope records are their own
/// sequence.
actor UserRecordFixtureNode {
    struct Key: Hashable { let kind: String; let id: String }
    private let url = URL(string: "https://node.example.ts.net:443")!
    private(set) var records: [Key: NodeSyncUserRecord] = [:]
    private var operations: [String: NodeSyncUserRecordResult] = [:]
    private(set) var head: UInt64 = 0
    private(set) var tenantRecords: [Key: NodeSyncUserRecord] = [:]
    private(set) var tenantHead: UInt64 = 0
    private(set) var puts: [Key] = []
    private(set) var sinceValues: [UInt64] = []
    private var failing = false
    /// Every request the Node answered (the pass's own and the Node client's tick's).
    private(set) var requests = 0
    private var lastOperations: [Key: String] = [:]

    func setFailing(_ value: Bool) { failing = value }
    /// The operation ID the Node took a record's last write under.
    func operationID(of kind: String, _ id: String) -> String? {
        lastOperations[Key(kind: kind, id: id)]
    }
    func record(_ kind: String, _ id: String) -> NodeSyncUserRecord? { records[Key(kind: kind, id: id)] }
    func kinds() -> Set<String> { Set(records.keys.map(\.kind)) }

    /// Another device's write; `scope` "tenant" writes the tenant's records.
    @discardableResult
    func write(kind: String, recordID: String, payload: Data?, operationID: String = UUID().uuidString.lowercased(),
               scope: String? = nil) throws -> NodeSyncUserRecordResult {
        let tenant = scope == "tenant"
        let operationKey = (tenant ? "tenant|" : "") + operationID
        if let replay = operations[operationKey] { return replay }
        let revision: UInt64
        if tenant {
            tenantHead += 1
            revision = tenantHead
        } else {
            head += 1
            revision = head
        }
        let record = try NodeSyncUserRecord(kind: kind, recordID: recordID, revision: revision, payload: payload, deleted: payload == nil)
        if tenant {
            tenantRecords[Key(kind: kind, id: recordID)] = record
        } else {
            records[Key(kind: kind, id: recordID)] = record
            lastOperations[Key(kind: kind, id: recordID)] = operationID
        }
        let result = NodeSyncUserRecordResult(kind: kind, recordID: recordID, revision: revision, deleted: payload == nil)
        operations[operationKey] = result
        return result
    }

    /// The 409 a write expecting another revision than the record's (0: none) answers; nil when it may go ahead (no
    /// expected revision, the record's, or a replay, which answers its first result).
    private func conflict(kind: String, recordID: String, operationID: String, expectedRevision: UInt64?, scope: String?) throws -> NodeHTTPResponse? {
        guard let expectedRevision else { return nil }
        let tenant = scope == "tenant"
        guard operations[(tenant ? "tenant|" : "") + operationID] == nil else { return nil }
        let current = (tenant ? tenantRecords : records)[Key(kind: kind, id: recordID)]
        guard (current?.revision ?? 0) != expectedRevision else { return nil }
        return NodeHTTPResponse(statusCode: 409, url: url, headers: [:],
                                body: try NodeSyncPlatformCodec.encodeUserRecordConflict(NodeSyncUserRecordConflict(current: current)))
    }

    func answer(method: String, path: String, body: Data) async throws -> NodeHTTPResponse {
        requests += 1
        if failing { return status(503) }
        switch path {
        case "/v1/capabilities":
            return ok(try NodeSyncPlatformCodec.encodeCapabilities(try NodeSyncCapabilities(features: [NodeSyncCapabilities.hosted])))
        case "/v1/user-records/changes":
            let request = try NodeSyncPlatformCodec.decodeUserRecordChangesRequest(body)
            sinceValues.append(request.since)
            let tenant = request.scope == "tenant"
            let scopeHead = tenant ? tenantHead : head
            guard request.since <= scopeHead else {
                return NodeHTTPResponse(statusCode: 409, url: url, headers: [:],
                                        body: try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .staleCursor)))
            }
            let sorted = (tenant ? tenantRecords : records).values.filter { $0.revision > request.since }.sorted { $0.revision < $1.revision }
            let page = Array(sorted.prefix(request.limit))
            let more = sorted.count > request.limit
            return ok(try NodeSyncPlatformCodec.encodeUserRecordChanges(NodeSyncUserRecordChanges(
                records: page, revision: more ? page.last!.revision : scopeHead, more: more)))
        case let path where path.hasPrefix("/v1/user-records/"):
            let parts = path.dropFirst("/v1/user-records/".count).split(separator: "/").map {
                String($0).removingPercentEncoding ?? String($0)
            }
            guard parts.count == 2 else { return status(404) }
            let result: NodeSyncUserRecordResult
            switch method {
            case "PUT":
                let put = try NodeSyncPlatformCodec.decodeUserRecordPutRequest(body)
                puts.append(Key(kind: parts[0], id: parts[1]))
                if let refused = try conflict(kind: parts[0], recordID: parts[1], operationID: put.operationID,
                                              expectedRevision: put.expectedRevision, scope: put.scope) { return refused }
                result = try write(kind: parts[0], recordID: parts[1], payload: put.payload, operationID: put.operationID, scope: put.scope)
            case "DELETE":
                let delete = try NodeSyncPlatformCodec.decodeUserRecordDeleteRequest(body)
                if let refused = try conflict(kind: parts[0], recordID: parts[1], operationID: delete.operationID,
                                              expectedRevision: delete.expectedRevision, scope: delete.scope) { return refused }
                result = try write(kind: parts[0], recordID: parts[1], payload: nil, operationID: delete.operationID, scope: delete.scope)
            default:
                return status(405)
            }
            return ok(try NodeSyncPlatformCodec.encodeUserRecordResult(result))
        default:
            return status(404)
        }
    }

    private func ok(_ body: Data) -> NodeHTTPResponse { NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: body) }
    private func status(_ code: Int) -> NodeHTTPResponse { NodeHTTPResponse(statusCode: code, url: url, headers: [:], body: Data()) }
}
#endif
