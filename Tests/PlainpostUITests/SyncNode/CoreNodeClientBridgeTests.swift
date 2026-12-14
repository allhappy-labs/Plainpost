import Foundation
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
@testable import PlainpostUI
import XCTest
import PlainpostNodeSeeding

/// The shared bridge over the core's Node client (P6-h0) and the factory flag that keeps the old bridges until the
/// hosts switch. Shared code: the same tests cover the iPhone and the Mac (macOS and the iOS simulator).
final class CoreNodeClientBridgeTests: XCTestCase {
    private var directory: URL!
    private var store: SQLiteMailStore!

    override func setUpWithError() throws {
        directory = FileManager.default.temporaryDirectory.appendingPathComponent("node-client-bridge-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        store = try SQLiteMailStore(path: directory.appendingPathComponent("plainpost.sqlite").path)
        try store.migrate()
    }

    override func tearDownWithError() throws {
        NodeClientBridgeFactory.Override.value = nil
        store = nil
        try? FileManager.default.removeItem(at: directory)
    }

    func testAWakeBeforeTheStartIsTheFirstPassAfterIt() async throws {
        let facade = FakeNodeClientFacade()
        let bridge = CoreNodeClientBridge(facade: facade, store: store)
        await bridge.wakeMirror()
        await bridge.start()
        await bridge.stop()
        XCTAssertEqual(facade.calls, ["wake urgent", "start", "wake urgent", "stop"])
    }

    func testAConfirmedNodeChangeMirrorsNowAndADirectOneDoesnt() async throws {
        let facade = FakeNodeClientFacade()
        let bridge = CoreNodeClientBridge(facade: facade, store: store)
        facade.dispatch = NodeClientDispatch(outcome: .confirmed, direct: false, admitted: false, savedRevision: nil)
        let node = try await bridge.perform(.archive, messageID: MessageID("m1"), folder: nil)
        XCTAssertEqual(node, .confirmed)
        facade.dispatch = NodeClientDispatch(outcome: .confirmed, direct: true, admitted: false, savedRevision: nil)
        _ = try await bridge.perform(.markRead, messageID: MessageID("m2"), folder: nil)
        XCTAssertEqual(facade.calls, ["perform archive m1", "wake", "perform mark_read m2"])
    }

    func testASendLaterSaveReadsAsTheOldBridgeDid() async throws {
        let facade = FakeNodeClientFacade()
        let bridge = CoreNodeClientBridge(facade: facade, store: store)
        let draft = Self.draft()
        // In fallback the save reached the provider: nothing there can be scheduled.
        facade.dispatch = NodeClientDispatch(outcome: .confirmed, direct: true, admitted: false, savedRevision: nil)
        var save = try await bridge.saveDraftForSchedule(draft, baseRevision: "3")
        XCTAssertEqual(save.outcome, .waitingForNode)
        XCTAssertNil(save.pin)
        // Taken but still saving is not "unreachable".
        facade.dispatch = NodeClientDispatch(outcome: .waitingForNode, direct: false, admitted: true, savedRevision: nil)
        save = try await bridge.saveDraftForSchedule(draft, baseRevision: nil)
        XCTAssertEqual(save.outcome, .failed(CoreNodeClientBridge.sendLaterStillSavingMessage))
        // A confirmed Node save carries the pin the scheduled send names (the content the user saved).
        facade.dispatch = NodeClientDispatch(outcome: .confirmed, direct: false, admitted: false, savedRevision: "4",
                                             savedDigest: "digest-4")
        save = try await bridge.saveDraftForSchedule(draft, baseRevision: "3")
        XCTAssertEqual(save.outcome, .confirmed)
        XCTAssertEqual(save.pin, NodeDraftPin(revision: "4", digest: "digest-4"))
        let uploaded = try await DeviceNodeDraftUploader(bridge: bridge).upload(draft, baseRevision: "3")
        XCTAssertEqual(uploaded, .confirmed(pin: NodeDraftPin(revision: "4", digest: "digest-4")))
        facade.dispatch = NodeClientDispatch(outcome: .failed("No."), direct: false, admitted: false, savedRevision: nil)
        let sent = try await bridge.send(draft)
        XCTAssertEqual(sent, .failed("No."))
        XCTAssertEqual(facade.calls, ["save drf_1 later 3", "save drf_1 later -", "save drf_1 later 3", "save drf_1 later 3"])
    }

    func testPassesAreUnknownWhenTheClientCantBeAsked() async throws {
        let facade = FakeNodeClientFacade()
        let bridge = CoreNodeClientBridge(facade: facade, store: store)
        facade.passes = DeviceNodeMirrorPasses(inFlight: true, finished: 4, lastSucceededAt: Date(timeIntervalSince1970: 10))
        let running = await bridge.observedMirrorPasses
        XCTAssertEqual(running?.finished, 4)
        // A client that isn't running is unknown too: the core's mirror keeps its count across a stop and a start, so
        // zero now would make the count it reports once it runs again look like passes that ended since.
        facade.passes = nil
        let stopped = await bridge.observedMirrorPasses
        XCTAssertNil(stopped)
        facade.failsPasses = true
        let unknown = await bridge.observedMirrorPasses
        XCTAssertNil(unknown, "never zero passes for an answer that didn't come")
    }

    func testAccountStatesFollowTheClientsUnreachableSignal() async throws {
        let account = Account(id: AccountID("acc-node"), displayName: "Node", email: EmailAddress("n@gmail.com"),
                              imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        try store.cacheAccounts([account])
        let logical = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 0x11, count: 32)))
        let current = try store.mailSource(accountID: account.id)
        _ = try store.replaceMailSource(current.nodeBacked(
            nodeID: "4c2f2b7e-4c1a-4d55-9f43-2f5e6a7b8c9d", logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(logical),
            providerIdentity: account.email.rawValue
        ), expectedGeneration: current.generation)
        let facade = FakeNodeClientFacade()
        let bridge = CoreNodeClientBridge(facade: facade, store: store)
        var states = await bridge.accountStates()
        XCTAssertEqual(states, [account.id: .ready])
        facade.unreachable = true
        states = await bridge.accountStates()
        XCTAssertEqual(states, [account.id: .unreachable])
        // The switcher says the Node holds it and can't serve it: the row says so once the Node answers (#68).
        facade.unavailable = [account.id]
        states = await bridge.accountStates()
        XCTAssertEqual(states, [account.id: .unreachable])
        facade.unreachable = false
        states = await bridge.accountStates()
        XCTAssertEqual(states, [account.id: .unavailableOnSyncNode])
        // The switcher says the Node no longer lists it: the row says so (P6-h1's difference 5).
        facade.unlisted = [account.id]
        states = await bridge.accountStates()
        XCTAssertEqual(states, [account.id: .noLongerOnSyncNode])
    }

    func testTheFactoryKeepsTheOldBridgesUntilTheFlagAndAClient() throws {
        let legacy = LegacyBridge()
        let handle = NodeClientHandle(facade: FakeNodeClientFacade(), appSender: LegacySender(name: "core"))
        NodeClientBridgeFactory.Override.value = false
        XCTAssertTrue(NodeClientBridgeFactory.bridge(core: handle, store: store) { legacy } is LegacyBridge)
        XCTAssertEqual((NodeClientBridgeFactory.appSender(core: handle) { LegacySender(name: "old") } as? LegacySender)?.name, "old")
        NodeClientBridgeFactory.Override.value = true
        XCTAssertTrue(NodeClientBridgeFactory.bridge(core: handle, store: store) { legacy } is CoreNodeClientBridge)
        XCTAssertTrue(NodeClientBridgeFactory.bridge(core: nil, store: store) { legacy } is LegacyBridge, "no client: the old bridge")
        XCTAssertEqual((NodeClientBridgeFactory.appSender(core: handle) { LegacySender(name: "old") } as? LegacySender)?.name, "core")
        // The Mac's service mirror stays the account command the service answers from its in-process client (P6-h2:
        // with reachability, which the facade over XPC can't see).
        XCTAssertTrue(NodeClientBridgeFactory.serviceMirror(core: handle, store: store) { legacy } is LegacyBridge)
    }

    static func draft() -> Draft {
        Draft(id: DraftID("drf_1"), accountID: AccountID("acc-node"), from: EmailAddress("n@gmail.com"),
              to: [EmailAddress("a@x.test")], cc: [], bcc: [], subject: "Hi", bodyPlain: "Body", bodyMarkdown: "Body",
              createdBy: "test", aiGenerated: false, sourceThreadID: nil)
    }
}

private final class FakeNodeClientFacade: NodeClientFacade, @unchecked Sendable {
    private let lock = NSLock()
    private var _calls: [String] = []
    private var running = false
    var calls: [String] { lock.withLock { _calls } }
    var dispatch = NodeClientDispatch(outcome: .waitingForNode, direct: false, admitted: false, savedRevision: nil)
    var passes: DeviceNodeMirrorPasses?
    var failsPasses = false
    var unreachable: Bool?
    var unlisted: Set<AccountID> = []
    var unavailable: Set<AccountID> = []

    private func note(_ call: String) { lock.withLock { _calls.append(call) } }

    func startClient() async throws { note("start"); lock.withLock { running = true } }
    func stopClient() async throws { note("stop"); lock.withLock { running = false } }
    func wakeMirror(urgent: Bool) async throws -> Bool {
        note(urgent ? "wake urgent" : "wake")
        return lock.withLock { running }
    }
    func mirrorPasses() async throws -> DeviceNodeMirrorPasses? {
        if failsPasses { throw CancellationError() }
        return passes
    }
    func mirrorReportsUnreachable() async -> Bool? { unreachable }
    func unlistedAccounts() async -> Set<AccountID> { unlisted }
    func unavailableAccounts() async -> Set<AccountID> { unavailable }
    func perform(_ kind: MailIntentKind, messageID: MessageID, folder: String?) async throws -> NodeClientDispatch {
        note("perform \(kind.rawValue) \(messageID.rawValue)")
        return dispatch
    }
    func saveDraft(_ draftID: DraftID, sendLater: NodeClientSendLaterSave?) async throws -> NodeClientDispatch {
        note("save \(draftID.rawValue)" + (sendLater.map { " later \($0.baseRevision ?? "-")" } ?? ""))
        return dispatch
    }
    func send(_ draftID: DraftID) async throws -> NodeClientDispatch { dispatch }
    func setMirrorCommitted(_ handler: (@Sendable ([AccountID]) async -> Void)?) async {}
}

private actor LegacyBridge: DeviceNodeMailBridging {
    func start() async {}
    func stop() async {}
    func wake() async {}
    func perform(_ kind: MailIntentKind, messageID: MessageID, folder: String?) async throws -> DeviceNodeMailOutcome { .confirmed }
    func saveDraft(_ draft: Draft) async throws -> DeviceNodeMailOutcome { .confirmed }
    func send(_ draft: Draft) async throws -> DeviceNodeMailOutcome { .confirmed }
    func downloadCompleteHistory(for accountID: AccountID) async throws {}
    func accountStates() async -> [AccountID: DeviceNodeAccountState] { [:] }
}

private struct LegacySender: NodeSessionRequestSending {
    let name: String
    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        throw NodeSessionError.transportFailure
    }
}
