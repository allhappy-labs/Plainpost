import PlainpostCoreBridge
@testable import PlainpostCoreNodeStore
import Foundation
import GRDB
import XCTest
import PlainpostAccountProtocol
@testable import PlainpostAccounts
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostNodeMailMode
@testable import PlainpostNodeTransport
@testable import PlainpostOperationRuntime
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostSecrets
import PlainpostServiceIPC
import PlainpostTestSupport
@testable import PlainpostService
import PlainpostNodeSeeding

/// The service's Node-backed mail operations since P6-h2: the read state, draft save, send, Send Later upload and
/// approved send of a Node-backed account is a request to the writer core's intent router
/// (`PerformMailIntent`, `SaveNodeDraft`, `SendMailIntent`, `JournalArchiveBatch`, `DispatchArchiveBatch`,
/// `ApprovedSendRoute`). How the router routes them (Node, fallback, deferral, replay, the approved-send reconcile) is
/// pinned in Go (`core/nodeclient/router`: the ported `MailIntentRouterTests` and this class's routing cases, P6-r1/r2).
/// These tests pin the service's half: the request it submits and the reply it builds from each answer, over a
/// scripted core.
final class ServiceMailActionRoutingTests: XCTestCase {
    // MARK: - Message changes

    // The archive, delete, label and read-state operations are retired (agent-actions slice 8, section 16): every
    // person's change, the Mac's open included, is a `PerformAction` the core routes itself. What is left is the apps'
    // erase.

    func testANodeAccountIsNeverErased() async throws {
        let harness = try await ServiceRoutingHarness.make(accounts: [.fallback("acc-node")])
        defer { harness.cleanUp() }
        let messageID = harness.messageID(account: "acc-node").rawValue
        let erase = PlainpostForegroundOperation.delete(PlainpostMailActionPayload(messageID: messageID, permanent: true))
        await XCTAssertThrowsErrorAsync(try await harness.operations.perform(erase)) {
            XCTAssertEqual($0 as? PlainpostError, .validationFailed(MailActionRefusal.noPermanentDeleteWithSyncNode.message))
        }
        XCTAssertTrue(harness.core.requests.isEmpty, "an erase never reaches the router")
    }

    func testTheRoutersRefusalsCrossAsTypedErrors() {
        func mapped(_ code: CoreAPIV1.CoreErrorCode) -> any Error {
            PlainpostServiceOperations.routingError(PlainpostCore.CoreError.failed(code: code, message: "m"))
        }
        XCTAssertEqual(mapped(.storeRefused) as? PlainpostServiceClientError, .invalidRequest, "a Direct account's change")
        XCTAssertEqual(mapped(.invalidRequest) as? PlainpostServiceClientError, .invalidRequest)
        XCTAssertEqual(mapped(.alreadySubmitted) as? PlainpostError, .validationFailed(PlainpostServiceOperations.sendInProgressMessage))
        XCTAssertEqual(mapped(.notFound) as? PlainpostError, .notFound("m"))
        XCTAssertEqual(mapped(.storeUnavailable) as? PlainpostServiceClientError, .nodeSession(.unavailable))
        // A mail action keeps it: this device's storage, worded as the iPhone words it.
        let mailAction = PlainpostServiceOperations.routingError(PlainpostCore.CoreError.failed(code: .storeUnavailable, message: "m"), mailAction: true)
        XCTAssertEqual(MailActionFailure.kind(of: mailAction), .storageUnavailable)
        // STO-5: the app offers Reset Mail Storage.
        XCTAssertEqual(mapped(.storeCorrupt) as? MailStorageDamaged, MailStorageDamaged(detail: "m"))
    }

    /// STO-5: the writer core's damaged store is typed at every store and send seam, not a bare core refusal.
    func testADamagedStoreIsTypedAtTheWriterSeams() {
        let refusal = PlainpostCore.CoreError.failed(code: .storeCorrupt, message: "malformed")
        XCTAssertEqual(CoreMailStoreWriter.storeError(refusal) as? MailStorageDamaged, MailStorageDamaged(detail: "malformed"))
        XCTAssertEqual(CoreDirectMail.sendError(code: .storeCorrupt, message: "malformed") as? MailStorageDamaged,
                       MailStorageDamaged(detail: "malformed"))
        XCTAssertTrue(MailStorageDamaged.isDamage(refusal), "and the bare refusal still says so, for XPC")
    }

    // MARK: - Sends, drafts and Send Later

    func testANodeSendIsOneIntentAtTheComposersHashAndRecordsTheSentCopy() async throws {
        let harness = try await ServiceRoutingHarness.make(accounts: [.node("acc-node")])
        defer { harness.cleanUp() }
        let draft = try harness.createDraft(account: "acc-node")
        harness.core.answerDispatch(route: .node, state: .confirmed, outcome: .confirmed)
        let result = try await harness.operations.perform(.deliverDirectDraft(harness.deliveryPayload(draft)))
        guard case let .deliverDirectDraft(sent) = result else { return XCTFail() }
        XCTAssertEqual(sent.messageID, SQLiteMailStore.sentCopyID(draft).rawValue, "the local Sent copy shares the Node's canonical ID")
        XCTAssertFalse(sent.waitingForNode)
        guard case .sendMailIntent(let send)? = harness.core.requests.last else { return XCTFail() }
        XCTAssertEqual(send.draftID, draft.id.rawValue)
        XCTAssertEqual(send.approvedContentHash, draft.contentHash)
    }

    func testASendsOtherOutcomesAreNeverReportedSent() async throws {
        let harness = try await ServiceRoutingHarness.make(accounts: [.node("acc-node")])
        defer { harness.cleanUp() }
        let draft = try harness.createDraft(account: "acc-node")
        harness.core.answerDispatch(route: nil, state: .pending, outcome: .waitingForNode)
        guard case let .deliverDirectDraft(queued) = try await harness.operations.perform(.deliverDirectDraft(harness.deliveryPayload(draft)))
        else { return XCTFail() }
        XCTAssertTrue(queued.waitingForNode)
        XCTAssertFalse(queued.remoteSentCopyAppended)

        // The device outbox says whether its Sent copy reached the provider (P6-h2 review): never claimed.
        harness.core.answerDispatch(route: .direct, state: .confirmed, outcome: .confirmed,
                                    sentMessageID: SQLiteMailStore.sentCopyID(draft).rawValue, remoteSentCopyAppended: false)
        guard case let .deliverDirectDraft(direct) = try await harness.operations.perform(.deliverDirectDraft(harness.deliveryPayload(draft)))
        else { return XCTFail() }
        XCTAssertEqual(direct.messageID, SQLiteMailStore.sentCopyID(draft).rawValue, "the device outbox's Sent copy")
        XCTAssertFalse(direct.remoteSentCopyAppended, "the provider's Sent copy wasn't appended")
        XCTAssertFalse(direct.waitingForNode)

        harness.core.answerDispatch(route: .direct, state: .confirmed, outcome: .confirmed,
                                    sentMessageID: SQLiteMailStore.sentCopyID(draft).rawValue, remoteSentCopyAppended: true)
        guard case let .deliverDirectDraft(appended) = try await harness.operations.perform(.deliverDirectDraft(harness.deliveryPayload(draft)))
        else { return XCTFail() }
        XCTAssertTrue(appended.remoteSentCopyAppended)

        harness.core.answerDispatch(route: .node, state: .uncertain, outcome: .uncertain)
        await XCTAssertThrowsErrorAsync(try await harness.operations.perform(.deliverDirectDraft(harness.deliveryPayload(draft)))) {
            XCTAssertEqual($0 as? PlainpostError, .validationFailed(PlainpostServiceOperations.mayHaveBeenSentMessage))
        }
        harness.core.answerError(.alreadySubmitted)
        await XCTAssertThrowsErrorAsync(try await harness.operations.perform(.deliverDirectDraft(harness.deliveryPayload(draft)))) {
            XCTAssertEqual($0 as? PlainpostError, .validationFailed(PlainpostServiceOperations.sendInProgressMessage))
        }
    }

    func testSendLaterSavesTheStoredDraftAndPinsWhatTheNodeFiled() async throws {
        let harness = try await ServiceRoutingHarness.make(accounts: [.node("acc-node")])
        defer { harness.cleanUp() }
        let draft = try harness.createDraft(account: "acc-node")
        harness.core.answerDispatch(route: .node, state: .confirmed, outcome: .confirmed, savedRevision: "4", savedDigest: "digest-4")
        let uploaded = try await harness.operations.uploadNodeDraft(
            PlainpostNodeDraftUploadPayload(draftID: draft.id.rawValue, expectedHash: draft.contentHash, baseRevision: "2"))
        XCTAssertEqual(uploaded.state, .confirmed)
        XCTAssertEqual(uploaded.pin, NodeDraftPin(revision: "4", digest: "digest-4"))
        guard case .saveNodeDraft(let save)? = harness.core.requests.last else { return XCTFail() }
        XCTAssertEqual(save.draftID, draft.id.rawValue)
        XCTAssertEqual(save.sendLater, CoreAPIV1.NodeDraftSendLater(baseRevision: "2", carriesMarkdown: true))

        // Taken but still saving: the Node is there.
        harness.core.answerDispatch(route: .node, state: .admitted, outcome: .waitingForNode)
        let saving = try await harness.operations.uploadNodeDraft(
            PlainpostNodeDraftUploadPayload(draftID: draft.id.rawValue, expectedHash: draft.contentHash))
        XCTAssertEqual(saving.state, .failed)
        XCTAssertEqual(saving.message, MailIntentRouterRefusal.sendLaterStillSavingMessage)

        await XCTAssertThrowsErrorAsync(try await harness.operations.uploadNodeDraft(
            PlainpostNodeDraftUploadPayload(draftID: draft.id.rawValue, expectedHash: String(repeating: "0", count: 64)))) {
            XCTAssertEqual($0 as? PlainpostError, .validationFailed(PlainpostServiceOperations.draftChangedMessage))
        }
    }

    func testANodeDraftSaveIsTheRoutersNotAnIMAPAppend() async throws {
        let harness = try await ServiceRoutingHarness.make(accounts: [.node("acc-node")])
        defer { harness.cleanUp() }
        let draft = try harness.createDraft(account: "acc-node")
        harness.core.answerDispatch(route: .node, state: .confirmed, outcome: .confirmed)
        let synced = try await harness.operations.syncDraftToServer(draftID: draft.id.rawValue, mailbox: "Drafts")
        XCTAssertNil(synced.serverDraftUID)
        guard case .saveNodeDraft(let save)? = harness.core.requests.last else { return XCTFail() }
        XCTAssertNil(save.sendLater)
    }

    // MARK: - Approved sends (thin handoff)

    func testAnApprovedSendIsClaimedHereThenRoutedByTheCore() async throws {
        let harness = try await ServiceRoutingHarness.make(accounts: [.node("acc-node")])
        defer { harness.cleanUp() }
        let (_, requestID) = try harness.createApprovalDraft(account: "acc-node")
        let request = try XCTUnwrap(requestID)
        harness.core.answer = { incoming in
            guard case .approvedSendRoute = incoming else { return nil }
            return .approvedSendRouteResult(.init(requestStatus: "sending"))
        }

        try await harness.approve(request)

        let claimed = try harness.store.sendRequest(id: request)
        XCTAssertEqual(claimed.status, .sending, "claimed here: validated, with its own intent")
        XCTAssertNotNil(claimed.deliveryOperationID)
        let routes = harness.core.requests.compactMap { incoming -> CoreAPIV1.ApprovedSendRoute? in
            if case .approvedSendRoute(let route) = incoming { return route }
            return nil
        }
        XCTAssertEqual(routes.map(\.sendRequestID), [request.rawValue], "one route for one approval")
        XCTAssertNil(routes.first?.approvedContentHash, "the core reads the approval's hash")
    }

    func testAnApprovedSendAlreadyInFlightSaysSoAndASettledOneIsLeftAlone() async throws {
        let harness = try await ServiceRoutingHarness.make(accounts: [.node("acc-node")])
        defer { harness.cleanUp() }
        let (_, requestID) = try harness.createApprovalDraft(account: "acc-node")
        let request = try XCTUnwrap(requestID)
        harness.core.answerError(.alreadySubmitted)
        let handoff = ServiceApprovedSendRouting.handoff(store: harness.store) { id in
            _ = try await ServiceApprovedSendRouting.route(transport: harness.core, request: id)
        }
        await XCTAssertThrowsErrorAsync(try await handoff(NodeModeApprovedSend(jobID: "job", requestID: request, actorID: "local-user"))) {
            XCTAssertEqual($0 as? PlainpostError, .validationFailed(ServiceApprovedSendRouting.sendInProgressMessage))
        }
        _ = try harness.store.updateSendRequest(id: request, status: .sent, approvedBy: "local-user", approvedDraftHash: nil)
        let before = harness.core.requests.count
        try await handoff(NodeModeApprovedSend(jobID: "job", requestID: request, actorID: "local-user"))
        XCTAssertEqual(harness.core.requests.count, before, "a settled request routes nothing")
    }

    func testTheMailActionReplyCarriesOnlyItsSemanticFields() throws {
        let reply = PlainpostMailActionSemanticResult(messageID: "m1", mailboxPath: "Archive", isDeleted: false, waitingForNode: true)
        let fields = Mirror(reflecting: reply).children.compactMap(\.label).sorted()
        XCTAssertFalse(fields.contains { $0.localizedCaseInsensitiveContains("operation") || $0.localizedCaseInsensitiveContains("node") && $0 != "waitingForNode" })
    }
}

/// The writer core as the service's intents reach it: records each request and answers from `answer`.
final class ScriptedIntentCore: CoreNodeClientTransport, @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [CoreAPIV1.Request] = []
    private var script: (@Sendable (CoreAPIV1.Request) -> CoreAPIV1.Result?)?
    private var error: CoreAPIV1.CoreErrorCode?

    var requests: [CoreAPIV1.Request] { lock.withLock { recorded } }

    var answer: (@Sendable (CoreAPIV1.Request) -> CoreAPIV1.Result?)? {
        get { lock.withLock { script } }
        set { lock.withLock { script = newValue; error = nil } }
    }

    func answerDispatch(
        route: CoreAPIV1.MailIntentRoute?, state: CoreAPIV1.MailIntentState, outcome: CoreAPIV1.MailIntentDispatchOutcome,
        failure: String? = nil, savedRevision: String? = nil, savedDigest: String? = nil,
        mailboxPath: String? = nil, deleteOutcome: CoreAPIV1.MailIntentDispatchDeleteOutcome? = nil,
        sentMessageID: String? = nil, remoteSentCopyAppended: Bool? = nil
    ) {
        answer = { _ in
            .mailIntentDispatch(.init(operationID: "op-1", route: route, state: state, outcome: outcome, failure: failure,
                                      savedRevision: savedRevision, savedDigest: savedDigest, mailboxPath: mailboxPath,
                                      deleteOutcome: deleteOutcome, sentMessageID: sentMessageID,
                                      remoteSentCopyAppended: remoteSentCopyAppended))
        }
    }

    func answerError(_ code: CoreAPIV1.CoreErrorCode) {
        lock.withLock { script = nil; error = code }
    }

    func submitResponse(_ request: CoreAPIV1.Request) async throws -> CoreAPIV1.ResponseEnvelope {
        let (script, error) = lock.withLock { () -> ((@Sendable (CoreAPIV1.Request) -> CoreAPIV1.Result?)?, CoreAPIV1.CoreErrorCode?) in
            recorded.append(request)
            return (self.script, self.error)
        }
        if let error { return .init(ok: false, error: .init(code: error, message: "refused")) }
        guard let result = script?(request) else {
            return .init(ok: false, error: .init(code: .invalidRequest, message: "unscripted"))
        }
        return .init(ok: true, result: result)
    }
}

private final class ServiceRoutingHarness: @unchecked Sendable {
    enum AccountSpec {
        case direct(String), node(String), fallback(String)
        var id: String {
            switch self { case let .direct(id), let .node(id), let .fallback(id): id }
        }
    }

    static let nodeID = "50000000-0000-4000-8000-000000000916"

    let directory: URL
    let store: SQLiteMailStore
    let assembly: SQLiteCredentialVaultAssembly
    let operations: PlainpostServiceOperations
    let core: ScriptedIntentCore
    private let messages: [String: MessageID]

    private init(directory: URL, store: SQLiteMailStore, assembly: SQLiteCredentialVaultAssembly, operations: PlainpostServiceOperations,
                 core: ScriptedIntentCore, messages: [String: MessageID]) {
        self.directory = directory
        self.store = store
        self.assembly = assembly
        self.operations = operations
        self.core = core
        self.messages = messages
    }

    /// The service over a store without a mail core (every Direct path refuses: P4-g) and a scripted writer core for
    /// the Node-backed accounts' intents (`withRouter: false`: no core at all).
    static func make(accounts specs: [AccountSpec], withRouter: Bool = true) async throws -> ServiceRoutingHarness {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-service-routing-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let databasePath = directory.appendingPathComponent("plainpost.sqlite").path
        let store = try SQLiteMailStore(path: databasePath)
        try store.migrate()
        let assembly = SQLiteCredentialVaultAssembly(store: store, provider: RoutingVaultKeyProvider())
        try await assembly.unlockForeground(prompt: "Test-only in-memory vault unlock")

        var messages: [String: MessageID] = [:]
        var accounts: [Account] = []
        var summaries: [String: MessageSummary] = [:]
        for spec in specs {
            let id = spec.id
            let rfcMessageID = "<routing-\(id)@example.test>"
            let message = MessageSummary(
                id: MessageID(MailMessageIdentity.canonicalMessageID(accountID: AccountID(id), rfcMessageID: rfcMessageID)),
                threadID: nil, from: EmailAddress("sender@example.test"), subject: "Routing", preview: "Routing",
                smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX", isDeleted: false,
                body: "Routing", rfcMessageID: rfcMessageID)
            messages[id] = message.id
            summaries[id] = message
            accounts.append(Account(
                id: AccountID(id), displayName: id, email: EmailAddress("\(id)@example.test"),
                username: "\(id)@example.test", sentMailbox: "Sent", imapHost: "127.0.0.1", imapPort: 1,
                smtpHost: "127.0.0.1", smtpPort: 1))
        }
        try store.cacheAccounts(accounts)
        for (index, spec) in specs.enumerated() {
            let id = spec.id
            _ = try store.commitIncomingMessage(
                summaries[id]!,
                metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
                accountID: AccountID(id), mailboxPath: "INBOX", uidValidity: 7, uid: 42, notificationDisposition: .ineligible)
            let mode: NodeBackedMode
            switch spec {
            case .direct: continue
            case .node: mode = .node
            case .fallback: mode = .fallback
            }
            let logical = LogicalMailboxID(rawValue: Data(repeating: UInt8(0x41 + index), count: 32))!
            let current = try store.mailSource(accountID: AccountID(id))
            let backed = try store.replaceMailSource(
                current.nodeBacked(nodeID: nodeID, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(logical),
                                   providerIdentity: "\(id)@example.test"),
                expectedGeneration: current.generation)
            if mode == .fallback {
                _ = try store.replaceMailSource(backed.withMode(.fallback), expectedGeneration: backed.generation)
            }
        }
        let core = ScriptedIntentCore()
        // Without a core, the store's DEBUG-only Swift writer shows the read state (the Swift implementation's tests).
        let operations = PlainpostServiceOperations(
            applicationSupportURL: directory, store: store, assembly: assembly,
            backgroundJobWakeScheduler: RoutingNoopWakeScheduler(),
            mailMonitorFactory: { _ in RoutingNoopMailMonitor() },
            nodeMailWriter: store, intentTransport: withRouter ? core : nil)
        await operations.reopenRuntimeConstruction()
        return ServiceRoutingHarness(directory: directory, store: store, assembly: assembly, operations: operations,
                                     core: core, messages: messages)
    }

    func cleanUp() {
        try? FileManager.default.removeItem(at: directory)
    }

    func messageID(account: String) -> MessageID { messages[account]! }

    func deliveryPayload(_ draft: Draft) -> PlainpostDirectDraftDeliveryPayload {
        PlainpostDirectDraftDeliveryPayload(draftID: draft.id.rawValue, expectedHash: draft.contentHash, actorID: "local-user")
    }

    /// An agent draft with a pending send request.
    func createApprovalDraft(account: String) throws -> (draft: Draft, requestID: SendRequestID?) {
        let author = PlainpostFixtures.codexActor
        let draft = try store.createDraft(
            Draft(id: DraftID("drf_agent_\(account)"), accountID: AccountID(account),
                  from: EmailAddress("\(account)@example.test"), to: [EmailAddress("to@example.test")], cc: [], bcc: [],
                  subject: "Approved", bodyPlain: "Approved body", createdBy: author.id, aiGenerated: true, sourceThreadID: nil),
            actor: author)
        let request = try store.requestSend(draftID: draft.id, actor: PlainpostFixtures.codexActor, reason: "Agent reply")
        return (draft, request.id)
    }

    func approve(_ requestID: SendRequestID) async throws {
        _ = try await operations.perform(.approveSend(PlainpostApprovalDecisionInput(requestID: requestID, actorID: "local-user")))
    }

    func createDraft(account: String) throws -> Draft {
        try store.createDraft(
            Draft(id: DraftID("drf_routing_\(account)"), accountID: AccountID(account), from: EmailAddress("\(account)@example.test"),
                  to: [EmailAddress("to@example.test")], cc: [], bcc: [], subject: "Routing", bodyPlain: "Body",
                  createdBy: "local-user", aiGenerated: false, sourceThreadID: nil),
            actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser))
    }
}

private actor RoutingVaultKeyProvider: VaultKeyProvider {
    private let key = Data(repeating: 0x61, count: 32)
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { key }
    func countMatchingItems() async throws -> Int { 1 }
}

private actor RoutingNoopMailMonitor: ServiceMailMonitoring {
    func start() {}
    func stop() {}
}

private actor RoutingNoopWakeScheduler: BackgroundJobWakeScheduling {
    func replaceWake(at date: Date?, action: @escaping @Sendable () async -> Void) {}
}

private func XCTAssertThrowsErrorAsync<T>(
    _ expression: @autoclosure () async throws -> T,
    file: StaticString = #filePath, line: UInt = #line,
    _ handler: (any Error) -> Void = { _ in }
) async {
    do {
        _ = try await expression()
        XCTFail("Expected an error", file: file, line: line)
    } catch {
        handler(error)
    }
}
