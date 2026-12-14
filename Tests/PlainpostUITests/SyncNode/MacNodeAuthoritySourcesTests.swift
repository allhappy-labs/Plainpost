import Foundation
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
import PlainpostProtocolTypes
import PlainpostRuntimeTestSupport
@testable import PlainpostServiceIPC
@testable import PlainpostUI
import XCTest
import PlainpostTestSupport
import PlainpostDB

#if os(macOS)
/// The Mac runs on a Sync Node authority and never writes `.nodeBacked` rows into its store
/// (only the iPhone's bridge does). Every Node-only feature must still see its Node account.
@MainActor
final class MacNodeAuthoritySourcesTests: XCTestCase {
    private let accountID = AccountID("mac-node-account")
    private let logical = LogicalMailboxID(rawValue: Data(0..<32))!

    private func makeRuntime(service: BrokerServiceStub, withAuthority: Bool = true) throws -> PlainpostAppRuntime {
        let url = SQLiteTestFiles.databaseURL("mac-node-sources")
        var authority: (any PlainpostMailAuthority)?
        if withAuthority {
            authority = MacScopedTestAuthority(
                accountID: accountID,
                mailAccount: NodeMailAccount(logicalMailboxID: logical, providerIdentity: "ada@example.com", providerKind: "gmail", isPrimary: true, state: .ready, mailboxes: []))
        }
        return try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(databaseURL: url, serviceClient: service, mailAuthority: authority),
            notificationScheduler: NoopLocalNotificationScheduler())
    }

    /// P6-n2 (decision 11): the Mac's search gains the Node phase, through its service's Node client
    /// (`NodeClientBridgeFactory.serviceNodeClient`, `NodeSearch` over XPC); a runtime with an authority has none.
    func testTheMacsDeviceWideSearchHasTheNodePhaseThroughItsService() async throws {
        let previous = NodeClientBridgeFactory.serviceNodeClient
        defer { NodeClientBridgeFactory.serviceNodeClient = previous }
        NodeClientBridgeFactory.serviceNodeClient = nil
        let plain = try makeRuntime(service: BrokerServiceStub(), withAuthority: false)
        XCTAssertNil(plain.makeNodeSearchPhase(), "no service handle: no phase")
        await plain.shutdown()

        let asked = SearchPageRecorder()
        NodeClientBridgeFactory.serviceNodeClient = NodeClientHandle(
            facade: NoNodeClientFacade(), appSender: ServiceBrokeredNodeSender(serviceClient: BrokerServiceStub()),
            nodeSearch: { request in
                await asked.record(request)
                return CoreAPIV1.ResponseEnvelope(ok: false, error: .init(code: .closed, message: "test"))
            })
        let deviceWide = try makeRuntime(service: BrokerServiceStub(), withAuthority: false)
        let phase = try XCTUnwrap(deviceWide.makeNodeSearchPhase())
        let page = try await phase.page(MailSearchRequest(query: "lighthouse"))
        XCTAssertTrue(page.hits.isEmpty)
        XCTAssertEqual(page.bodySearch?.bodySearched, false)
        let sent = await asked.requests
        XCTAssertEqual(sent.map(\.query), ["lighthouse"])
        await deviceWide.shutdown()

        let scoped = try makeRuntime(service: BrokerServiceStub(), withAuthority: true)
        XCTAssertNil(scoped.makeNodeSearchPhase(), "an authority runtime has no Node phase")
        await scoped.shutdown()
    }

    func testTheAuthoritysNodeAccountIsANodeBackedSourceWithoutAnyStoreRow() throws {
        let runtime = try makeRuntime(service: BrokerServiceStub())
        defer { Task { await runtime.shutdown() } }
        XCTAssertEqual(try runtime.store.mailSources().filter { $0.kind == .nodeBacked }, [], "the Mac store holds no Node rows")
        let sources = runtime.nodeMailSources()
        XCTAssertEqual(sources.count, 1)
        let source = try XCTUnwrap(sources.first)
        XCTAssertEqual(source.accountID, accountID)
        XCTAssertEqual(source.kind, .nodeBacked)
        XCTAssertEqual(source.mode, .node)
        XCTAssertEqual(source.logicalMailboxID, try NodeSyncCodec.encodeLogicalMailboxID(logical))
        XCTAssertNotNil(UUID(uuidString: try XCTUnwrap(source.nodeID)))
    }

    /// The core's record sync runs as the authority's Node account (`syncCoreUserRecords`, P6-u4).
    func testRecordSyncRunsAsTheAuthoritysNodeAccount() async throws {
        let runtime = try makeRuntime(service: BrokerServiceStub())
        defer { Task { await runtime.shutdown() } }
        XCTAssertEqual(runtime.nodeMailSources().first?.accountID, accountID)
    }

    /// Bulk jobs (not routed scheduling) still go to the authority's Node through the broker.
    func testBulkJobsTargetTheAuthoritysNodeInsteadOfRefusingAsNotNodeBacked() async throws {
        let service = BrokerServiceStub()
        await service.respond(to: NodeSyncPlatformCodec.appScheduledJobOperationPath, status: 200,
                              body: Data(#"{"idempotencyKey":"k","kind":"node-sync.mutation-result.v1","state":"applied"}"#.utf8))
        let runtime = try makeRuntime(service: service)
        defer { Task { await runtime.shutdown() } }
        try await runtime.nodeBulkMailJobs.scheduleBulkMail(jobID: "bm-1", dueAt: Date().addingTimeInterval(60), payload: Data("{}".utf8),
                                                            accountID: accountID)
        let requests = await service.requests
        XCTAssertEqual(requests.map(\.path), [NodeSyncPlatformCodec.appScheduledJobOperationPath])
        let sent = try NodeSyncPlatformCodec.decodeAppScheduledJobOperation(try XCTUnwrap(requests.first).body)
        XCTAssertEqual(sent.logicalMailboxID, logical)
    }

    func testARuntimeWithoutAnAuthorityHasNoNodeSources() async throws {
        let runtime = try makeRuntime(service: BrokerServiceStub(), withAuthority: false)
        defer { Task { await runtime.shutdown() } }
        XCTAssertEqual(runtime.nodeMailSources(), [])
        do {
            try await runtime.nodeBulkMailJobs.scheduleBulkMail(jobID: "bm-1", dueAt: Date().addingTimeInterval(60),
                                                                payload: Data("{}".utf8), accountID: accountID)
            XCTFail("scheduled without a Node")
        } catch let error as NodeSchedulingError { XCTAssertEqual(error, .notNodeBacked) }
    }
}

private actor SearchPageRecorder {
    private(set) var requests: [CoreAPIV1.NodeSearch] = []
    func record(_ request: CoreAPIV1.NodeSearch) { requests.append(request) }
}

private struct NoNodeClientFacade: NodeClientFacade {
    func startClient() async throws {}
    func stopClient() async throws {}
    func wakeMirror(urgent: Bool) async throws -> Bool { false }
    func mirrorPasses() async throws -> DeviceNodeMirrorPasses? { nil }
    func mirrorReportsUnreachable() async -> Bool? { nil }
    func perform(_ kind: MailIntentKind, messageID: MessageID, folder: String?) async throws -> NodeClientDispatch { throw PlainpostError.notFound("none") }
    func saveDraft(_ draftID: DraftID, sendLater: NodeClientSendLaterSave?) async throws -> NodeClientDispatch { throw PlainpostError.notFound("none") }
    func send(_ draftID: DraftID) async throws -> NodeClientDispatch { throw PlainpostError.notFound("none") }
    func setMirrorCommitted(_ handler: (@Sendable ([AccountID]) async -> Void)?) async {}
}

/// A scoped Node authority (`NodeScopedMailAuthority`): its account, nothing behind it (P6-n2 deleted the Node one).
private final class MacScopedTestAuthority: NodeScopedMailAuthority, @unchecked Sendable {
    let accountID: AccountID?
    let mailAccount: NodeMailAccount?
    var senderAddress: EmailAddress? { mailAccount.map { EmailAddress($0.providerIdentity) } }
    let snapshots: any MailSnapshotServing = Unused()
    let search: any MailSearchService = Unused()
    let messages: any MailMessageServing = Unused()
    let mutations: any MailMutationServing = Unused()
    let attachments: any MailAttachmentServing = Unused()

    init(accountID: AccountID, mailAccount: NodeMailAccount) {
        self.accountID = accountID
        self.mailAccount = mailAccount
    }

    private struct Unused: MailSnapshotServing, MailSearchService, MailMessageServing, MailMutationServing, MailAttachmentServing {
        func snapshot(after cursor: MailSearchCursor?, limit: Int) async throws -> MailSnapshotPage {
            MailSnapshotPage(messages: [], nextCursor: nil, revision: "0")
        }
        func search(_ request: MailSearchRequest) async throws -> MailSearchResponse { throw MailSearchError.unavailable }
        func suggestions(_ request: MailSearchSuggestionRequest) async throws -> [MailSearchSuggestionSection] { [] }
        func indexState() async -> MailSearchIndexState { .unavailable }
        func rebuildIndex() async throws {}
        func performMaintenanceIfDue(now: Date) async throws {}
        func message(id: MessageID) async throws -> MessageSummary { throw PlainpostError.notFound("none") }
        func apply(canonicalOperation: Data) async throws -> MailMutationResult { throw PlainpostError.notFound("none") }
        func attachment(id: String) async throws -> MailAttachmentStream { throw PlainpostError.notFound("none") }
    }
}
#endif
