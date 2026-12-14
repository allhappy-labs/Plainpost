import Combine
import PlainpostRuntimeTestSupport
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostLocalServer
@testable import PlainpostOperations
import PlainpostServiceIPC
import PlainpostTestSupport
@testable import PlainpostUI
import PlainpostServiceIPC

final class InboxMailActionViewModelTests: XCTestCase {
    @MainActor func testNodeAuthorityActionHandlerUsesMutationCapability() async {
        let mutations = RecordingInboxMutationCapability()
        let viewModel = InboxMailActionViewModel(handler: NodeAuthorityInboxMailActionHandler(mutations: mutations))

        let outcome = await viewModel.perform(.markRead, messageID: "node-message-1")

        XCTAssertEqual(outcome, .succeeded(InboxMailActionResult(messageID: MessageID("node-message-1"), action: .markRead, seen: true)))
        let intents = await mutations.intents
        XCTAssertEqual(intents, [.setRead(messageIDs: [MessageID("node-message-1")], read: true)])
    }

    @MainActor func testNodeAuthorityRefusesDeletePermanentlyWithoutTouchingTheNode() async {
        let mutations = RecordingInboxMutationCapability()
        let viewModel = InboxMailActionViewModel(handler: NodeAuthorityInboxMailActionHandler(mutations: mutations))

        let outcome = await viewModel.perform(.deletePermanently, messageID: "node-message-1")

        XCTAssertEqual(outcome, .failed(message: "Delete Permanently isn't available while your server handles this account."))
        let intents = await mutations.intents
        XCTAssertTrue(intents.isEmpty)
    }

    @MainActor func testNodeAuthorityActionHandlerFailsClosedWithoutLegacyProviderFallback() async {
        let viewModel = InboxMailActionViewModel(handler: NodeAuthorityInboxMailActionHandler())

        let outcome = await viewModel.perform(.archive, messageID: "node-message-1")

        XCTAssertEqual(
            outcome,
            .failed(message: "Node mail mutations require an authenticated Node operation."))
    }

    /// Mark Unread on the Mac is the person's `PerformAction` over the core channel (agent-actions section 16: the
    /// typed read-state operations are retired); the view model's result is unchanged.
    @MainActor func testServiceAdapterRoutesUnreadWithoutChangingViewModelResult() async throws {
        let client = RuntimeServiceClientFake()
        let channel = RecordingCoreChannel()
        let transport = ServiceMailIntentTransport(channel: channel, reader: { _ in .undoStackResult(.init(entries: [])) })
        let viewModel = InboxMailActionViewModel(
            handler: PlainpostServiceInboxMailActionAdapter(serviceClient: client, intentTransport: transport))

        let outcome = await viewModel.perform(.markUnread, messageID: "message-1")

        guard case .succeeded(let result) = outcome else { return XCTFail("\(outcome)") }
        XCTAssertEqual(result.messageID, MessageID("message-1"))
        XCTAssertEqual(result.action, .markUnread)
        XCTAssertEqual(result.seen, false)
        let requests = await channel.requests
        guard requests.count == 1, case .performAction(let perform) = requests[0] else { return XCTFail("\(requests)") }
        XCTAssertEqual(perform.action, .mailMarkUnread(.init(messageIDs: ["message-1"])))
        XCTAssertEqual(perform.actor, .init(origin: .human, surface: .ui))
        let kinds = await client.snapshot().foregroundOperationKinds
        XCTAssertTrue(kinds.isEmpty, "no typed service operation: \(kinds)")
    }

    /// Without a core channel nothing can change read state on the Mac: the adapter refuses instead of falling back.
    @MainActor func testServiceAdapterWithoutACoreChannelRefusesReadState() async {
        let viewModel = InboxMailActionViewModel(
            handler: PlainpostServiceInboxMailActionAdapter(serviceClient: RuntimeServiceClientFake()))

        let outcome = await viewModel.perform(.markRead, messageID: "message-1")

        guard case .failed = outcome else { return XCTFail("\(outcome)") }
    }

    /// The handler's own calls (Auto Done, Delete Permanently, read state on the Mac) mark their message pending
    /// while they run; a person's actions from the shells go to the core as `PerformAction`s instead.
    @MainActor func testAHandlerActionMarksItsMessagePendingWhileItRuns() async {
        let viewModel = InboxMailActionViewModel(handler: StoreFirstStubHandler(core: FakeMailIntentCore()))
        var publishes = 0
        let watch = viewModel.objectWillChange.sink { publishes += 1 }
        defer { watch.cancel() }
        _ = await viewModel.perform(.markRead, messageID: "m1")
        XCTAssertEqual(publishes, 2, "pending, then settled")
        XCTAssertFalse(viewModel.isPending(messageID: "m1"))
    }

    @MainActor func testActionFailureReturnsRollbackOutcomeInsteadOfOnlySwallowingTheError() async {
        let viewModel = InboxMailActionViewModel(handler: FailingInboxMailActionHandler())

        let outcome = await viewModel.perform(.delete, messageID: "msg_1")

        XCTAssertEqual(outcome, .failed(message: "Mail action failed"))
        XCTAssertFalse(viewModel.isPending(messageID: "msg_1"))
    }

    /// The errors users hit behind "Mail action failed" say what happened instead, the same on
    /// both apps (the Mac's arrive over XPC as their refusal).
    @MainActor func testKnownFailuresGetHonestCopyOnBothApps() async {
        let cases: [(any Error, MailActionFailureKind?)] = [
            (NodeMailModeStoreError.generationConflict, .listOutOfDate),
            (NodeMailModeStoreError.mirrorScopeChanged, .accountSourceChanged),
            (URLError(.notConnectedToInternet), .offline),
            (URLError(.timedOut), .timedOut),
            (URLError(.cannotConnectToHost), .serverUnreachable),
            (PlainpostServiceClientError.timedOut, .timedOut),
            (PlainpostServiceClientError.nodeSession(.transportFailure), .nodeUnreachable),
            // Sent, and maybe applied: never "couldn't reach".
            (PlainpostServiceClientError.nodeSession(.transportFailureAfterDispatch), .mayHaveGoneThrough),
            (PlainpostServiceClientError.nodeSession(.applicationResultUncertain), .mayHaveGoneThrough),
            (MailActionKnownFailure(.storageUnavailable), .storageUnavailable),
            // A core reply over its bound, from a read or the bridge (issue #7).
            (CoreReadClient.ReadError.failed(code: "reply_too_large", message: "Messages's reply is over"), .tooLargeToLoad),
            (MailActionKnownFailure(.tooLargeToLoad), .tooLargeToLoad),
            (CoreReadClient.ReadError.failed(code: "internal", message: "x"), nil),
            (NodeMailModeStoreError.invalidMailIntent, nil),
        ]
        for (error, kind) in cases {
            let viewModel = InboxMailActionViewModel(handler: FailingInboxMailActionHandler(error: error))
            let outcome = await viewModel.perform(.archive, messageID: "msg_1")
            let expected = kind?.message ?? MailActionFailure.genericMessage
            XCTAssertEqual(outcome, .failed(message: expected, kind: kind), "\(error)")
            XCTAssertEqual(viewModel.statusMessage, expected)
        }
        XCTAssertTrue(InboxMailActionOutcome.failed(message: "", kind: .listOutOfDate).reloadsList)
        XCTAssertTrue(InboxMailActionOutcome.failed(message: "", kind: .accountSourceChanged).reloadsList)
        XCTAssertTrue(InboxMailActionOutcome.failed(message: "", kind: .mayHaveGoneThrough).reloadsList)
        XCTAssertFalse(InboxMailActionOutcome.failed(message: "", kind: .offline).reloadsList)
        XCTAssertFalse(InboxMailActionOutcome.failed(message: MailActionFailureKind.listOutOfDate.message).reloadsList)
    }

    /// The Mac's service refusal for an out-of-date list reaches the app as the same copy.
    @MainActor func testTheMacServiceRefusalReadsAsTheIPhoneCopy() async {
        let viewModel = InboxMailActionViewModel(handler: FailingInboxMailActionHandler(
            error: PlainpostServiceClientError.mailActionRefused(.listOutOfDate)))
        let outcome = await viewModel.perform(.archive, messageID: "msg_1")
        XCTAssertEqual(outcome, .failed(message: MailActionFailureKind.listOutOfDate.message, kind: .listOutOfDate))
    }

    /// The log line names the action and the error's type and code only, never a folder a move names.
    func testDiagnosticsAreContentFree() {
        XCTAssertEqual(InboxMailAction.move(to: "Clients/Acme <ceo@acme.test>").diagnosticLabel, "move")
        XCTAssertEqual(MailActionFailure.diagnostic(NodeMailModeStoreError.generationConflict), "NodeMailModeStoreError.generationConflict")
        XCTAssertEqual(MailActionFailure.diagnostic(PlainpostError.validationFailed("ceo@acme.test")), "PlainpostError.validationFailed")
    }

    func testMessageRowsExposeContextualMailboxActions() {
        let unreadRow = MessageRowModel(message: message(id: "msg_unread", isSeen: false))
        let readRow = MessageRowModel(message: message(id: "msg_read", isSeen: true))

        XCTAssertEqual(unreadRow.actions.map(\.id), ["mark_read", "archive", "delete"])
        XCTAssertEqual(unreadRow.actions.map(\.systemImage), ["envelope.open", "checkmark", "trash"])
        XCTAssertEqual(readRow.actions.map(\.id), ["mark_unread", "archive", "delete"])
        XCTAssertEqual(readRow.actions.map(\.systemImage), ["envelope.badge", "checkmark", "trash"])
    }

    /// The view model's results and status lines over a store-only handler (the server side is the core's).
    @MainActor
    func testInboxActionViewModelMarksReadAndArchives() async throws {
        let store = InMemoryMailStore(messages: [message(id: "msg_uid_1", isSeen: false)])
        let viewModel = InboxMailActionViewModel(handler: InboxMailActionService(store: store))

        _ = await viewModel.perform(.markRead, messageID: "msg_uid_1")

        XCTAssertEqual(store.messages.first?.isSeen, true)
        XCTAssertEqual(viewModel.lastResult?.action, .markRead)
        XCTAssertEqual(viewModel.statusMessage, "Marked read")

        _ = await viewModel.perform(.archive, messageID: "msg_uid_1")

        XCTAssertEqual(store.messages.first?.mailboxPath, "Archive")
        XCTAssertEqual(store.messages.first?.isDeleted, false)
        XCTAssertEqual(viewModel.lastResult?.action, .archive)
        XCTAssertEqual(viewModel.statusMessage, "Done")
    }

    @MainActor
    func testInboxActionViewModelDeletesToTrash() async throws {
        let store = InMemoryMailStore(messages: [message(id: "msg_uid_1", isSeen: false)])
        let viewModel = InboxMailActionViewModel(handler: InboxMailActionService(store: store))

        _ = await viewModel.perform(.delete, messageID: "msg_uid_1")

        XCTAssertEqual(store.messages.first?.mailboxPath, "Trash")
        XCTAssertEqual(store.messages.first?.isDeleted, false)
        XCTAssertEqual(viewModel.lastResult?.deleteOutcome, .movedToTrash)
        XCTAssertEqual(viewModel.statusMessage, "Deleted")
    }

    @MainActor
    func testAlreadyInTrashIsReportedAsANonErrorOutcome() async {
        struct AlreadyInTrash: InboxMailActionHandling {
            func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
                InboxMailActionResult(messageID: messageID, action: action, mailboxPath: "Trash", deleteOutcome: .alreadyInTrash)
            }
        }
        let viewModel = InboxMailActionViewModel(handler: AlreadyInTrash())

        let outcome = await viewModel.perform(.delete, messageID: "m1")

        guard case .succeeded(let result) = outcome else { return XCTFail("already in Trash is not a failure") }
        XCTAssertEqual(result.deleteOutcome, .alreadyInTrash)
        XCTAssertEqual(viewModel.statusMessage, "This message is already in Trash.")
    }

    private func message(id: String, isSeen: Bool) -> MessageSummary {
        MessageSummary(
            id: MessageID(id),
            threadID: ThreadID("thr_\(id)"),
            from: EmailAddress("alice@example.com"),
            subject: "Availability",
            preview: "Can you meet next Tuesday?",
            smartCategory: .personal,
            isSeen: isSeen
        )
    }

    func testSpamActionsLeaveTheListAndKnowWhereTheMessageGoes() {
        XCTAssertTrue(InboxMailAction.markAsJunk(junkPath: "Junk").removesMessage)
        XCTAssertTrue(InboxMailAction.markNotJunk(inboxPath: "INBOX").removesMessage)
        XCTAssertEqual(InboxMailAction.markAsJunk(junkPath: "Junk").moveDestination, "Junk")
        XCTAssertEqual(InboxMailAction.markNotJunk(inboxPath: "INBOX").moveDestination, "INBOX")
        XCTAssertEqual(InboxMailAction.move(to: "Receipts").moveDestination, "Receipts")
        XCTAssertNil(InboxMailAction.archive.moveDestination)
    }

    /// The iPhone's Undo toast is titled by the action it would undo.
    func testUndoToastTitlesComeFromTheAction() {
        XCTAssertEqual(InboxMailAction.archive.statusMessage, "Done")
        XCTAssertEqual(InboxMailAction.delete.statusMessage, "Deleted")
        XCTAssertEqual(InboxMailAction.move(to: "Receipts").statusMessage, "Moved")
        XCTAssertEqual(InboxMailAction.markAsJunk(junkPath: "Junk").statusMessage, "Moved to Junk")
        XCTAssertEqual(InboxMailAction.markNotJunk(inboxPath: "INBOX").statusMessage, "Moved to Inbox")
    }

    @MainActor func testMarkAsJunkIsAMoveToTheJunkFolderOnTheSyncNode() async {
        let mutations = RecordingInboxMutationCapability()
        let viewModel = InboxMailActionViewModel(handler: NodeAuthorityInboxMailActionHandler(mutations: mutations))

        let outcome = await viewModel.perform(.markAsJunk(junkPath: "Junk"), messageID: "node-message-1")

        XCTAssertEqual(outcome, .succeeded(InboxMailActionResult(
            messageID: MessageID("node-message-1"), action: .markAsJunk(junkPath: "Junk"), mailboxPath: "Junk"
        )))
        let intents = await mutations.intents
        XCTAssertEqual(intents, [.move(messageIDs: [MessageID("node-message-1")], destinationMailboxPath: "Junk")])
        XCTAssertEqual(viewModel.statusMessage, "Moved to Junk")
    }

    /// A person's Not Spam on the Mac (agent-actions slice 9) is one `PerformAction` over the core channel, as the
    /// person with the window and title it names, which the channel admits; never a service operation.
    @MainActor func testAPersonsNotSpamOnTheMacIsOnePerformActionOverTheCoreChannel() async throws {
        let client = RuntimeServiceClientFake()
        let channel = RecordingCoreChannel()
        let transport = ServiceMailIntentTransport(channel: channel, reader: { _ in .undoStackResult(.init(entries: [])) })

        let made = await transport.personActions.perform(
            .markNotJunk(inboxPath: "INBOX"), messageIDs: ["message-1", "message-2"], shownIn: "Junk",
            undoWindow: .seconds(8), undoTitle: "Moved to Inbox"
        )

        guard case .succeeded(let result)? = made.outcomes["message-1"] else { return XCTFail("\(made.outcomes)") }
        XCTAssertEqual(result.intent?.undoEntryID, "entry-1")
        XCTAssertEqual(made.undoEntryIDs, ["entry-1"], "one entry for the action")
        let requests = await channel.requests
        XCTAssertEqual(requests.count, 1)
        guard case .performAction(let perform)? = requests.first else { return XCTFail("\(requests)") }
        XCTAssertEqual(perform.action, .mailNotSpam(.init(messageIDs: ["message-1", "message-2"], shownIn: "Junk")))
        XCTAssertEqual(perform.actor, .init(origin: .human, surface: .ui))
        XCTAssertEqual(perform.context.attended, true)
        XCTAssertEqual(perform.undoWindowMs, 8_000)
        XCTAssertEqual(perform.undoTitle, "Moved to Inbox")
        XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(
            JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: requests[0])), mode: .submit), "the channel admits it")

        // Read state the handler makes itself is a person's PerformAction too, never a service operation.
        let viewModel = InboxMailActionViewModel(handler: PlainpostServiceInboxMailActionAdapter(
            serviceClient: client, intentTransport: transport, accountOf: { _ in AccountID("acct") }
        ))
        _ = await viewModel.perform(.markRead, messageID: "message-1")
        let afterRead = await channel.requests
        guard afterRead.count == 2, case .performAction(let read) = afterRead[1] else { return XCTFail("\(afterRead)") }
        XCTAssertEqual(read.action, .mailMarkRead(.init(messageIDs: ["message-1"])))
        let kinds = await client.snapshot().foregroundOperationKinds
        XCTAssertTrue(kinds.isEmpty, "no typed service operation: \(kinds)")
    }

    @MainActor func testMarkAsJunkOnTheIPhonesSyncNodeAccountJournalsAMove() async throws {
        let bridge = RecordingDeviceNodeMailBridge()

        let result = try await DeviceNodeInboxMailActionHandler(bridge: bridge, writer: RefusingNodeHostMailWriter())
            .perform(.markAsJunk(junkPath: "Junk"), messageID: MessageID("n1"))

        XCTAssertEqual(result.mailboxPath, "Junk")
        let kinds = await bridge.performedKinds
        let folders = await bridge.performedFolders
        XCTAssertEqual(kinds, [.move])
        XCTAssertEqual(folders, ["Junk"])
    }
}

/// The Mac's core channel to its service, recording each request and answering a store-first action's dispatch.
private actor RecordingCoreChannel: PlainpostCoreRequestChannel {
    var requests: [CoreAPIV1.Request] = []

    func performCoreRequest(_ envelope: Data, submit: Bool) async throws -> Data {
        let request = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: envelope).request
        requests.append(request)
        if case .performAction(let perform) = request {
            let ids: [String] = switch perform.action {
            case .mailNotSpam(let a): a.messageIDs
            case .mailMarkRead(let a): a.messageIDs
            case .mailMarkUnread(let a): a.messageIDs
            default: []
            }
            let result = CoreAPIV1.ActionResult(
                actionID: "action-1", status: .queued, verdict: .allow,
                targets: ids.map { .init(id: $0, outcome: .queued, accountID: "acct", operationID: "op-\($0)") },
                undo: .init(kind: .inverse, actions: [], expiresAt: 1, undoEntryID: perform.undoTitle == nil ? nil : "entry-1"),
                leavesAt: 1, untrusted: false
            )
            return try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(ok: true, result: .actionResult(result)))
        }
        guard case .mailboxAction(let action) = request else { throw PlainpostServiceClientError.invalidRequest }
        let dispatch = CoreAPIV1.MailIntentDispatch(
            operationID: action.operationID ?? "op", route: .direct, state: .pending, outcome: .confirmed,
            mailboxPath: action.destination, notBefore: 1, undoEntryID: action.undoTitle == nil ? nil : "entry-1"
        )
        return try JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(ok: true, result: .mailIntentDispatch(dispatch)))
    }

    nonisolated func performCoreRequestBlocking(_ envelope: Data) throws -> Data {
        throw PlainpostServiceClientError.invalidRequest
    }
}

private actor RecordingInboxMutationCapability: MailMutationServing {
    var intents: [MailMutationIntent] = []

    func apply(canonicalOperation: Data) async throws -> MailMutationResult {
        MailMutationResult(idempotencyKey: "unused", state: "applied")
    }

    func perform(_ intent: MailMutationIntent) async throws -> MailMutationResult {
        intents.append(intent)
        return MailMutationResult(idempotencyKey: "action-1", state: "applied")
    }
}

private struct StoreFirstStubHandler: InboxMailActionHandling, @unchecked Sendable {
    let core: FakeMailIntentCore

    func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
        InboxMailActionResult(messageID: messageID, action: action)
    }

    var intents: (any MailIntentTransport)? { core }
}

private struct FailingInboxMailActionHandler: InboxMailActionHandling {
    var error: any Error = Failure()

    func perform(_ action: InboxMailAction, messageID: MessageID) async throws -> InboxMailActionResult {
        throw error
    }

    private struct Failure: Error {}
}
