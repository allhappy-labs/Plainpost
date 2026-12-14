import XCTest
import PlainpostCore
import PlainpostProtocolTypes
@_spi(DesignPreview) @testable import PlainpostUI

@MainActor
final class BulkMailActionTests: XCTestCase {
    private final class Backend {
        var performed: [(InboxMailAction, String)] = []
        var failing: Set<String> = []
        var failures: [String] = []
        var reprojections = 0
        /// When set, every call waits here until the test opens it.
        var gate: ManyGate?
        var inFlight = 0
        var maxInFlight = 0
        let core = FakeMailIntentCore()
    }

    /// Holds every caller until `open()`.
    @MainActor
    final class ManyGate {
        private var waiting: [CheckedContinuation<Void, Never>] = []
        private var isOpen = false
        func wait() async {
            guard !isOpen else { return }
            await withCheckedContinuation { waiting.append($0) }
        }
        func open() {
            isOpen = true
            let all = waiting; waiting = []
            all.forEach { $0.resume() }
        }
    }

    /// A store-first controller over `backend` (each change in its `core` at once, with the window).
    private func make(
        delay: MailCommitDelay, backend: Backend, sleeper: ControlledSleeper? = nil, storeFirst: Bool = true
    ) -> (MessageActionController, MailboxController, MailboxRefreshBus) {
        let mailbox = MailboxController(
            destination: .allInboxes,
            selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
        let bus = MailboxRefreshBus()
        let controller = MessageActionController(
            mailbox: mailbox, refreshBus: bus, commitDelay: delay,
            performIntent: { action, id, _, intent in
                backend.performed.append((action, id))
                backend.inFlight += 1
                backend.maxInFlight = max(backend.maxInFlight, backend.inFlight)
                await backend.gate?.wait()
                backend.inFlight -= 1
                return backend.failing.contains(id)
                    ? .failed(message: "Signed out")
                    : .succeeded(backend.core.record(action, id, intent, result: .init(messageID: MessageID(id), action: action)))
            },
            intents: storeFirst ? backend.core : nil,
            reproject: { backend.reprojections += 1 },
            reportFailure: { backend.failures.append($0) }
        )
        sleeper?.controller = controller
        return (controller, mailbox, bus)
    }

    private func waitUntil(_ condition: () -> Bool, file: StaticString = #filePath, line: UInt = #line) async {
        for _ in 0..<500 {
            if condition() { return }
            await Task.yield()
        }
        XCTFail("Condition was not met.", file: file, line: line)
    }

    /// Bulk Done on 40 rows with one failing on the server: 39 stay Done, the failed row comes
    /// back, and one status line says so.
    func testPartialFailureRestoresFailedRows() async {
        let backend = Backend()
        backend.failing = ["m7"]
        let sleeper = ControlledSleeper()
        let (controller, mailbox, bus) = make(delay: .seconds(8), backend: backend, sleeper: sleeper)
        let ids = (1...40).map { "m\($0)" }
        mailbox.selection.selectAll(ids)

        let batch = Task { await controller.performBatch(.archive, messageIDs: ids) }
        await waitUntil { controller.ledger.toast != nil }
        XCTAssertEqual(controller.ledger.toast?.model.title, "40 Done", "one Undo for the whole batch")
        XCTAssertEqual(ids.filter { controller.overlayState.overlays[$0]?.hidesRow == true }.count, 40)
        XCTAssertTrue(mailbox.selection.isEmpty, "the rows left the list, and the selection with them")

        await sleeper.release()
        let outcome = await batch.value
        XCTAssertEqual(outcome.succeeded.count, 39)
        XCTAssertEqual(outcome.failed, ["m7"])
        XCTAssertNil(controller.overlayState.overlays["m7"], "the failed row comes back")
        XCTAssertEqual(backend.failures, ["1 couldn't be marked Done"])
        XCTAssertEqual(bus.revision, 1, "one refresh for the batch")
        XCTAssertEqual(controller.ledger.entries.count, 1, "the 39 stay undoable as one")
    }

    func testBatchUndoRestoresAll() async {
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let (controller, mailbox, _) = make(delay: .seconds(8), backend: backend, sleeper: sleeper)
        let ids = (1...12).map { "m\($0)" }
        mailbox.selectedMessageID = "m3"
        mailbox.selection.selectAll(ids)
        let selected = mailbox.selection

        let batch = Task { await controller.performBatch(.archive, messageIDs: ids) }
        await waitUntil { controller.ledger.toast != nil }
        XCTAssertEqual(controller.ledger.toast?.model.title, "12 Done")
        XCTAssertNil(mailbox.selectedMessageID)

        // Undo right away: it waits for the changes to reach the core, then cancels each.
        XCTAssertTrue(controller.undo())
        XCTAssertNil(controller.ledger.toast)
        await sleeper.release()
        _ = await batch.value
        await waitUntil { backend.core.cancelled.count == 12 && mailbox.selection == selected }
        XCTAssertEqual(Set(backend.core.cancelled), Set(ids), "none leaves the device")
        XCTAssertTrue(ids.allSatisfy { controller.overlayState.overlays[$0] == nil }, "all 12 rows come back")
        XCTAssertEqual(mailbox.selection, selected, "the selection that was acted on returns")
        XCTAssertEqual(mailbox.selectedMessageID, "m3", "and the focused row")
        XCTAssertTrue(backend.failures.isEmpty)
    }

    /// A batch is one `PerformAction` as the person with one entry on the core's stack (agent-actions slice 9): after
    /// its window, Undo inverts it.
    func testABatchIsOneActionWithOneEntryThatUndoInvertsAfterItsWindow() async {
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let (controller, _, _) = make(delay: .seconds(8), backend: backend, sleeper: sleeper)
        _ = await controller.performBatch(.archive, messageIDs: ["a", "b"])
        XCTAssertEqual(backend.core.performs.count, 1)
        XCTAssertEqual(backend.core.performs.first?.action, .mailArchive(.init(messageIDs: ["a", "b"])))
        XCTAssertEqual(backend.core.performs.first?.actor, .init(origin: .human, surface: .ui))
        XCTAssertEqual(backend.core.performs.first?.undoWindowMs, 8_000)
        XCTAssertEqual(backend.core.entries.map(\.operationIDs.count), [2], "one entry for both")
        backend.core.windowsOpen = false
        let later = Date().addingTimeInterval(9)
        controller.ledger.now = { later }
        XCTAssertTrue(controller.ledger.undoNewest())
        await waitUntil { backend.core.inverted.count == 2 }
        XCTAssertTrue(backend.core.cancelRequests.isEmpty)
    }

    /// Star and Read change rows in place: no grace period, no Undo, and the selection stays.
    func testBatchStarKeepsTheSelectionAndHasNoUndo() async {
        let backend = Backend()
        backend.failing = ["b", "c"]
        let (controller, mailbox, _) = make(delay: .seconds(8), backend: backend)
        mailbox.selection.selectAll(["a", "b", "c"])
        let outcome = await controller.performBatch(.flag, messageIDs: ["a", "b", "c"])
        XCTAssertEqual(outcome, BatchOutcome(succeeded: ["a"], failed: ["b", "c"]))
        XCTAssertNil(controller.ledger.toast)
        XCTAssertTrue(controller.ledger.entries.isEmpty)
        XCTAssertEqual(mailbox.selection.ids, ["a", "b", "c"])
        XCTAssertEqual(backend.failures, ["2 couldn't be starred"])
    }

    /// The whole batch is one unsettled action until its last message has reached the core.
    func testABatchIsUnsettledUntilItsLastMessageAnswers() async {
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let (controller, _, _) = make(delay: .seconds(8), backend: backend, sleeper: sleeper)
        let batch = Task { await controller.performBatch(.delete, messageIDs: ["a", "b"]) }
        await waitUntil { controller.ledger.toast != nil }
        XCTAssertTrue(controller.hasUnsettledActions)
        await sleeper.release()
        _ = await batch.value
        XCTAssertFalse(controller.hasUnsettledActions)
        XCTAssertEqual(backend.performed.map(\.1), ["a", "b"])
    }

    /// Rows the action didn't take (already Done, another spam action) stay selected.
    func testRowsNotActedOnStaySelected() async {
        let backend = Backend()
        let (controller, mailbox, _) = make(delay: .zero, backend: backend)
        mailbox.selection.selectAll(["a", "b", "c"])
        _ = await controller.performBatch(.archive, messageIDs: ["a", "b"])
        XCTAssertEqual(mailbox.selection.ids, ["c"])
    }

    /// Without the person's route the handler takes four at a time; the batch stays unsettled until the last answers.
    func testTheBackendTakesFourAtATime() async {
        let backend = Backend()
        let gate = ManyGate()
        backend.gate = gate
        let (controller, _, _) = make(delay: .seconds(8), backend: backend, storeFirst: false)
        let ids = (1...10).map { "m\($0)" }
        let batch = Task { await controller.performBatch(.delete, messageIDs: ids) }
        await waitUntil { backend.inFlight == 4 }
        for _ in 0..<50 { await Task.yield() }
        XCTAssertEqual(backend.inFlight, 4)
        XCTAssertTrue(controller.hasUnsettledActions)
        gate.open()
        let outcome = await batch.value
        XCTAssertEqual(outcome.succeeded, ids)
        XCTAssertEqual(backend.maxInFlight, 4)
        XCTAssertFalse(controller.hasUnsettledActions)
    }

    /// A worker checks each row just before it reaches the backend: a row a newer action took
    /// over while it waited its turn is never performed.
    func testAWorkerSkipsARowSupersededWhileItWaited() async {
        let backend = Backend()
        let gate = ManyGate()
        backend.gate = gate
        let (controller, _, _) = make(delay: .zero, backend: backend, storeFirst: false)
        controller.batchConcurrencyLimit = 1
        let batch = Task { await controller.performBatch(.archive, messageIDs: ["m1", "m2", "m3"]) }
        await waitUntil { backend.inFlight == 1 }
        XCTAssertEqual(backend.performed.map(\.1), ["m1"])
        controller.perform(.markRead, messageID: "m3")
        gate.open()
        let outcome = await batch.value
        await controller.waitForStartedActions()
        XCTAssertFalse(backend.performed.contains { $0.0 == .archive && $0.1 == "m3" }, "\(backend.performed)")
        XCTAssertEqual(outcome, BatchOutcome(succeeded: ["m1", "m2"], failed: []))
    }

    /// The Undo's reprojection lets the next list report settle the restored selection: rows
    /// it doesn't list (another device took them meanwhile) leave.
    func testUndoMarksTheReprojectionForTheRestoredSelection() async {
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let (controller, mailbox, _) = make(delay: .seconds(8), backend: backend, sleeper: sleeper)
        mailbox.selection.selectAll(["a", "b", "c"])
        let batch = Task { await controller.performBatch(.archive, messageIDs: ["a", "b", "c"]) }
        await waitUntil { controller.ledger.toast != nil }
        XCTAssertTrue(controller.undo())
        await sleeper.release()
        await waitUntil { mailbox.selectedMessageIDs == ["a", "b", "c"] }
        XCTAssertEqual(mailbox.selectedMessageIDs, ["a", "b", "c"])
        mailbox.reportListRows(MailboxScrollItemFactory.flat(messageIDs: ["a", "b"]), isLoading: false)
        XCTAssertEqual(mailbox.selectedMessageIDs, ["a", "b"])
        _ = await batch.value
    }

    /// A move that fails names the folder as the user knows it.
    func testAFailedMoveNamesTheFolder() async {
        let backend = Backend()
        backend.failing = ["a"]
        let (controller, _, _) = make(delay: .zero, backend: backend)
        _ = await controller.performBatch(.move(to: "INBOX.Projects"), messageIDs: ["a", "b"], folderName: "Projects")
        XCTAssertEqual(backend.failures, ["1 couldn't be moved to Projects"])
    }

    func testFailureWordingFollowsTheAction() {
        XCTAssertEqual(BulkMailStatus.failureMessage(.archive, count: 1), "1 couldn't be marked Done")
        XCTAssertEqual(BulkMailStatus.failureMessage(.delete, count: 2), "2 couldn't be moved to Trash")
        XCTAssertEqual(BulkMailStatus.failureMessage(.markAsJunk(junkPath: "Junk"), count: 3), "3 couldn't be marked as spam")
        XCTAssertEqual(BulkMailStatus.failureMessage(.move(to: "Projects/Work"), count: 1, folderName: nil),
                       "1 couldn't be moved to Work")
        XCTAssertEqual(BulkMailStatus.failureMessage(.markRead, count: 4), "4 couldn't be marked as read")
        XCTAssertEqual(BulkMailStatus.failureMessage(.unflag, count: 1), "1 couldn't be unstarred")
    }

    func testSelectionBarRemindForSeveral() {
        let one = MailSelectionBarModel(count: 1, allStarred: false)
        XCTAssertEqual(one.actions, [.done, .remindMe, .star, .label, .move, .trash])
        XCTAssertEqual(one.title, "1 selected")
        let several = MailSelectionBarModel(count: 12, allStarred: true)
        XCTAssertEqual(several.actions, [.done, .remindMe, .star, .label, .move, .trash])
        XCTAssertEqual(several.title, "12 selected")
        XCTAssertEqual(several.title(for: .star), "Unstar")
        XCTAssertEqual(one.title(for: .star), "Star")
        XCTAssertEqual(MailSelectionAction.remindMe.systemImage, "clock")
        XCTAssertEqual(MailSelectionAction.allCases.map(\.keys), ["E", "⇧E", "H", "S", "L", "V", "#"])
        XCTAssertEqual(MailSelectionAction.trash.identifier, "mail.selection.trash")
    }
}
