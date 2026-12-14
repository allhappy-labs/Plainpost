import Foundation
import GRDB
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
@_spi(DesignPreview) @testable import PlainpostUI
import XCTest

/// Get Me To Zero (spec §5.8): the sheet's options and count, one Done batch with a 30 s grace
/// and Undo, the hint strip's status while it commits, and mail arriving during the grace.
@MainActor
final class GetMeToZeroTests: XCTestCase {
    private let day: Double = 86_400
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private var uid = 0

    // MARK: Fixtures

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("get-me-to-zero")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.seedTestAccounts([("a", "A", "me@a.test")])
        return store
    }

    private func insert(_ store: SQLiteMailStore, _ id: String, seen: Bool = true, flagged: Bool = false, daysAgo: Double) throws {
        uid += 1
        try store.databasePool.write { database in
            try database.execute(
                sql: """
                    INSERT INTO messages(id, account_id, thread_id, from_email, subject, preview, smart_category,
                        is_seen, is_flagged, is_deleted, sent_at, mailbox_path)
                    VALUES (?, 'a', NULL, 'x@example.com', ?, '', 'newsletter', ?, ?, 0, ?, 'INBOX')
                    """,
                arguments: [id, id, seen, flagged, now.timeIntervalSince1970 - daysAgo * day]
            )
            try database.execute(
                sql: "INSERT INTO mailbox_messages(account_id, mailbox_path, uid_validity, uid, message_id, flags) VALUES ('a', 'INBOX', 1, ?, ?, ?)",
                arguments: [uid, id, flagged ? "\\Flagged" : ""]
            )
        }
    }

    private final class Backend {
        var performed: [String] = []
        var intents: [String: MailIntentRequest] = [:]
        var gate: BulkMailActionTests.ManyGate?
        let core = FakeMailIntentCore()
    }

    /// Store first (`storeFirst`, the apps' route): each message reaches the core at once with the batch's window.
    /// Without, the backend's large-batch paths (a Sync Node bulk job, the archive batch) are the route.
    private func makeController(backend: Backend, sleeper: ControlledSleeper, storeFirst: Bool = true) -> MessageActionController {
        let mailbox = MailboxController(
            destination: .smartInbox, selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .smartInbox))
        )
        let controller = MessageActionController(
            mailbox: mailbox, refreshBus: MailboxRefreshBus(), commitDelay: .seconds(8),
            performIntent: { action, id, _, intent in
                backend.performed.append(id)
                backend.intents[id] = intent
                await backend.gate?.wait()
                return .succeeded(backend.core.record(action, id, intent, result: .init(messageID: MessageID(id), action: action)))
            },
            intents: storeFirst ? backend.core : nil,
            reproject: {}, reportFailure: { _ in }
        )
        sleeper.controller = controller
        return controller
    }

    /// The sheet's model over `store`, marking Done through `controller` as the window does.
    private func makeModel(store: SQLiteMailStore, controller: MessageActionController) -> GetMeToZeroModel {
        GetMeToZeroModel(
            select: { cutoff, keepUnread, keepStarred in
                try store.inboxMessageIDs(olderThan: cutoff, keepUnread: keepUnread, keepStarred: keepStarred, accountFilter: .all)
            },
            markDone: { selection, sweep in GetMeToZeroModel.markDone(selection, sweep: sweep, with: controller) },
            now: { [now] in now }, calendar: Calendar(identifier: .gregorian), locale: Locale(identifier: "en_US")
        )
    }

    private func waitUntil(_ condition: () -> Bool, file: StaticString = #filePath, line: UInt = #line) async {
        for _ in 0..<500 {
            if condition() { return }
            await Task.yield()
        }
        XCTFail("Condition was not met.", file: file, line: line)
    }

    // MARK: Options

    func testCutoffs() {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(identifier: "UTC")!
        let now = Date(timeIntervalSince1970: 1_780_000_000) // 2026-05-28
        func cutoff(_ age: GetMeToZeroAge) -> Date { GetMeToZeroOptions(age: age).cutoff(now: now, calendar: calendar) }
        XCTAssertEqual(cutoff(.oneWeek), now.addingTimeInterval(-7 * day))
        XCTAssertEqual(cutoff(.twoWeeks), now.addingTimeInterval(-14 * day))
        XCTAssertEqual(cutoff(.oneMonth), calendar.date(byAdding: .month, value: -1, to: now))
        XCTAssertEqual(cutoff(.threeMonths), calendar.date(byAdding: .month, value: -3, to: now))
        XCTAssertEqual(GetMeToZeroAge.allCases.map(\.title), ["1 week (most popular)", "2 weeks", "1 month", "3 months"])
        // The button names the age alone: "Mark all email older than [1 week ▾] as Done".
        XCTAssertEqual(GetMeToZeroAge.allCases.map(\.buttonTitle), ["1 week", "2 weeks", "1 month", "3 months"])
        XCTAssertEqual(GetMeToZeroAge.sentenceLead, "Mark all email older than")
        XCTAssertEqual(GetMeToZeroAge.sentenceTrail, "as Done")
        let defaults = GetMeToZeroOptions()
        XCTAssertEqual(defaults.age, .oneWeek)
        XCTAssertTrue(defaults.keepUnread)
        XCTAssertTrue(defaults.keepStarred)
    }

    func testCountUpdatesWithOptions() async throws {
        let store = try makeStore()
        try insert(store, "read", daysAgo: 10)
        try insert(store, "unread", seen: false, daysAgo: 10)
        try insert(store, "starred", flagged: true, daysAgo: 10)
        try insert(store, "older", daysAgo: 20)
        let model = makeModel(store: store, controller: makeController(backend: Backend(), sleeper: ControlledSleeper()))

        await model.refresh()
        XCTAssertEqual(model.conversationCount, 2)
        XCTAssertEqual(model.summary, "2 conversations will be marked Done.")
        XCTAssertTrue(model.canConfirm)

        model.options.keepUnread = false
        await model.settled()
        XCTAssertEqual(model.conversationCount, 3)
        model.options.keepStarred = false
        await model.settled()
        XCTAssertEqual(model.conversationCount, 4)
        model.options.age = .twoWeeks
        await model.settled()
        XCTAssertEqual(model.conversationCount, 1)
        XCTAssertEqual(model.summary, "1 conversation will be marked Done.")
        model.options.age = .oneMonth
        await model.settled()
        XCTAssertEqual(model.conversationCount, 0)
        XCTAssertEqual(model.summary, "Nothing to mark Done.")
        XCTAssertFalse(model.canConfirm, "the confirm button is disabled")
    }

    func testSummaryFormatsLargeCounts() {
        XCTAssertEqual(GetMeToZeroModel.summary(count: 1_240, locale: Locale(identifier: "en_US")),
                       "1,240 conversations will be marked Done.")
    }

    // MARK: Confirming

    func testConfirmRunsOneBatchWithAThirtySecondWindow() async throws {
        let store = try makeStore()
        for index in 0..<60 { try insert(store, "m\(index)", daysAgo: 10 + Double(index)) }
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let controller = makeController(backend: backend, sleeper: sleeper)
        let model = makeModel(store: store, controller: controller)
        await model.refresh()

        let confirmed = await model.confirm()
        XCTAssertTrue(confirmed)
        await waitUntil { controller.ledger.toast != nil }
        let toast = try XCTUnwrap(controller.ledger.toast)
        XCTAssertEqual(toast.model.title, "\(60.formatted()) Done", "one entry covers every selected message")
        XCTAssertEqual(toast.model.lifetime, .seconds(30), "the window is 30 s, not the mail window's 8 s")
        XCTAssertEqual(controller.ledger.entries.count, 1)
        XCTAssertTrue(controller.overlayState.overlays.values.allSatisfy(\.hidesRow), "rows hide at once")
        await sleeper.release()
        XCTAssertEqual(backend.performed.count, 60, "each in the core at once, window or not")
        XCTAssertTrue(backend.intents.values.allSatisfy { $0.undoWindow == .seconds(30) && $0.undoTitle == "\(60.formatted()) Done" },
                      "each with the batch's window, on the batch's entry")
        XCTAssertEqual(backend.core.performs.count, 1, "one PerformAction as the person")
        XCTAssertEqual(backend.core.entries.count, 1, "one entry for the batch")
    }

    /// On Sync Node accounts the batch is one Node job carrying the settings: nothing goes
    /// message by message and no status line waits on the provider.
    func testOnNodeAccountsTheSettingsGoToTheNodeAtOnce() async throws {
        let store = try makeStore()
        for index in 0..<60 { try insert(store, "m\(index)", daysAgo: 10 + Double(index)) }
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let controller = makeController(backend: backend, sleeper: sleeper, storeFirst: false)
        var handed: [(ids: [String], sweep: NodeBulkMailPayload.Sweep?)] = []
        controller.performNodeBulk = { ids, _, sweep, _ in
            handed.append((ids, sweep))
            return Dictionary(uniqueKeysWithValues: ids.map { ($0, true) })
        }
        let model = makeModel(store: store, controller: controller)
        model.options.keepUnread = false
        await model.settled()
        _ = await model.confirm()
        await waitUntil { !handed.isEmpty }
        await sleeper.release()
        XCTAssertEqual(handed.count, 1)
        XCTAssertEqual(handed.first?.ids.count, 60)
        XCTAssertEqual(handed.first?.sweep, NodeBulkMailPayload.Sweep(cutoff: now.addingTimeInterval(-7 * day), keepUnread: false, keepStarred: true))
        XCTAssertTrue(backend.performed.isEmpty, "nothing went message by message")
        XCTAssertNil(controller.bulkCommitStatus)
        XCTAssertTrue(controller.overlayState.overlays.isEmpty || controller.overlayState.overlays.values.allSatisfy(\.hidesRow))
    }

    /// A selection's Done (no sweep) never goes to the Node as an app job, even without a store-first route: the
    /// core's bulk intent (#46) takes a large one where there is one, and the backend takes it here.
    func testASelectionsDoneIsNeverHandedToTheNodeAsAnAppJob() async throws {
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let controller = makeController(backend: backend, sleeper: sleeper, storeFirst: false)
        var handed = 0
        controller.performNodeBulk = { ids, _, _, _ in
            handed += 1
            return Dictionary(uniqueKeysWithValues: ids.map { ($0, true) })
        }
        let ids = (0..<60).map { "m\($0)" }
        Task { _ = await controller.performBatch(.archive, messageIDs: ids, shownIn: "INBOX", delay: .seconds(1), conversationKeys: nil) }
        await sleeper.release()
        await waitUntil { backend.performed.count == 60 }
        XCTAssertEqual(handed, 0)
        XCTAssertEqual(backend.performed.count, 60)
    }

    /// Rows the Node refused come back, with the failure line; the others go the usual way.
    func testRowsTheNodeRefusedComeBackAndOthersGoTheUsualWay() async throws {
        let store = try makeStore()
        for index in 0..<60 { try insert(store, "m\(index)", daysAgo: 10 + Double(index)) }
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let controller = makeController(backend: backend, sleeper: sleeper, storeFirst: false)
        var failures: [String] = []
        controller.reportFailure = { failures.append($0) }
        controller.performNodeBulk = { ids, _, _, _ in
            Dictionary(uniqueKeysWithValues: ids.prefix(50).map { ($0, false) })
        }
        _ = await makeModel(store: store, controller: controller).confirm()
        await waitUntil { backend.performed.count == 10 }
        await sleeper.release()
        XCTAssertEqual(backend.performed.count, 10, "the 10 not taken went to the backend")
        XCTAssertEqual(failures, ["50 couldn't be marked Done"])
    }

    func testToastReadsFormattedCount() {
        XCTAssertEqual(
            MailUndoToastModel.make(action: .archive, count: 1_240, folderName: nil, locale: Locale(identifier: "en_US")).title,
            "1,240 Done"
        )
    }

    func testUndoInsideTheWindowCancelsEveryRow() async throws {
        let store = try makeStore()
        for index in 0..<12 { try insert(store, "m\(index)", daysAgo: 10 + Double(index)) }
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let controller = makeController(backend: backend, sleeper: sleeper)
        let model = makeModel(store: store, controller: controller)
        _ = await model.confirm()
        await waitUntil { backend.performed.count == 12 }
        await sleeper.release()
        let ids = backend.performed
        XCTAssertEqual(ids.count, 12)

        XCTAssertTrue(controller.undo())
        await waitUntil { backend.core.cancelled.count == 12 }
        XCTAssertEqual(Set(backend.core.cancelled), Set(ids), "each change is cancelled in the core: none leaves")
        XCTAssertTrue(ids.allSatisfy { controller.overlayState.overlays[$0] == nil }, "every row comes back")
        XCTAssertNil(controller.bulkCommitStatus)
    }

    func testStatusLineWhileCommitting() async throws {
        let store = try makeStore()
        for index in 0..<60 { try insert(store, "m\(index)", daysAgo: 10 + Double(index)) }
        let backend = Backend()
        let gate = BulkMailActionTests.ManyGate()
        backend.gate = gate
        let sleeper = ControlledSleeper()
        let controller = makeController(backend: backend, sleeper: sleeper)
        let model = makeModel(store: store, controller: controller)
        let confirm = Task { await model.confirm() }
        // Each message goes to the core at once; the status shows while they do.
        let release = Task { await sleeper.release() }
        await waitUntil { controller.bulkCommitStatus != nil }
        XCTAssertEqual(controller.bulkCommitStatus, "Marking \(60.formatted()) Done…")
        gate.open()
        _ = await confirm.value
        await release.value
        await controller.waitForStartedActions()
        XCTAssertNil(controller.bulkCommitStatus, "the status goes once the batch settles")
        XCTAssertEqual(MessageActionController.bulkCommitStatusText(count: 1_240, locale: Locale(identifier: "en_US")),
                       "Marking 1,240 Done…")
    }

    /// A large Done goes through the backend's batch (one journal call, Node archives of
    /// 100), never message by message; the hint strip counts conversations as they settle.
    func testLargeBatchGoesThroughTheBatchAndShowsProgress() async throws {
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let controller = makeController(backend: backend, sleeper: sleeper, storeFirst: false)
        let gate = BulkMailActionTests.ManyGate()
        var batches: [[String]] = []
        controller.performArchiveBatch = { ids, _, settled in
            batches.append(ids)
            settled(Array(ids.prefix(80)))
            await gate.wait()
            settled(Array(ids.dropFirst(80)))
            var outcomes: [String: InboxMailActionOutcome] = [:]
            for id in ids {
                outcomes[id] = id == "m119"
                    ? .failed(message: "Signed out")
                    : .succeeded(.init(messageID: MessageID(id), action: .archive))
            }
            return outcomes
        }
        // 120 messages in 60 conversations of two.
        let ids = (0..<120).map { "m\($0)" }
        let keys = Dictionary(uniqueKeysWithValues: ids.enumerated().map { ($0.element, "c\($0.offset / 2)") })
        var failures: [String] = []
        controller.reportFailure = { failures.append($0) }
        let batch = Task { await controller.performBatch(.archive, messageIDs: ids, shownIn: "INBOX",
                                                         delay: .seconds(30), conversationKeys: keys) }
        let release = Task { await sleeper.release() }
        await waitUntil { controller.bulkCommitStatus?.contains(" of ") == true }
        XCTAssertEqual(controller.bulkCommitStatus, "Marking \(40.formatted()) of \(60.formatted()) Done…")
        gate.open()
        await release.value
        let outcome = await batch.value

        XCTAssertEqual(batches.count, 1, "one batch call")
        XCTAssertEqual(Set(batches.first ?? []), Set(ids))
        XCTAssertTrue(backend.performed.isEmpty, "never message by message")
        XCTAssertEqual(outcome.failed, ["m119"])
        XCTAssertEqual(failures, ["1 couldn't be marked Done"], "counted in conversations")
        XCTAssertNil(controller.bulkCommitStatus)
    }

    /// Small batches (a few selected rows) commit quickly and show no status.
    func testSmallBatchesShowNoStatus() async {
        let backend = Backend()
        let gate = BulkMailActionTests.ManyGate()
        backend.gate = gate
        let sleeper = ControlledSleeper()
        let controller = makeController(backend: backend, sleeper: sleeper)
        let batch = Task { await controller.performBatch(.archive, messageIDs: ["a", "b", "c"]) }
        let release = Task { await sleeper.release() }
        await waitUntil { !backend.performed.isEmpty }
        XCTAssertNil(controller.bulkCommitStatus)
        gate.open()
        await release.value
        _ = await batch.value
    }

    /// Review Focus 5: mail arriving during the 30 s window (even mail older than the cutoff)
    /// isn't marked Done, and Undo restores exactly the selected rows.
    func testMailArrivingDuringTheWindowIsNotIncluded() async throws {
        let store = try makeStore()
        for index in 0..<5 { try insert(store, "m\(index)", daysAgo: 10 + Double(index)) }
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let controller = makeController(backend: backend, sleeper: sleeper)
        let model = makeModel(store: store, controller: controller)
        await model.refresh()
        XCTAssertEqual(model.conversationCount, 5)

        _ = await model.confirm()
        await waitUntil { controller.ledger.toast != nil }
        let selected = Set(controller.overlayState.overlays.keys)
        XCTAssertEqual(selected.count, 5)
        try insert(store, "arrived-old", daysAgo: 30)
        try insert(store, "arrived-new", daysAgo: 0)
        XCTAssertNil(controller.overlayState.overlays["arrived-old"], "new mail shows during the window")

        await sleeper.release()
        XCTAssertEqual(Set(backend.performed), selected)
        XCTAssertFalse(backend.performed.contains("arrived-old"))
        XCTAssertFalse(backend.performed.contains("arrived-new"))

        // Again, undone: exactly the selected rows come back.
        let second = Backend()
        let sleeper2 = ControlledSleeper()
        let controller2 = makeController(backend: second, sleeper: sleeper2)
        let model2 = makeModel(store: store, controller: controller2)
        _ = await model2.confirm()
        await waitUntil { controller2.ledger.toast != nil }
        let selected2 = Set(controller2.overlayState.overlays.keys)
        try insert(store, "arrived-later", daysAgo: 40)
        await sleeper2.release()
        XCTAssertTrue(controller2.undo())
        await waitUntil { second.core.cancelled.count == selected2.count }
        XCTAssertEqual(Set(second.core.cancelled), selected2)
        XCTAssertTrue(controller2.overlayState.overlays.isEmpty)
    }

    /// E during Get Me To Zero's window takes the toast; the batch stays on the stack: Z undoes E, then the batch
    /// while its window is open. Nothing is committed early, since both are in the core already.
    func testANewActionDuringTheWindowLeavesTheBatchUndoable() async throws {
        let store = try makeStore()
        for index in 0..<5 { try insert(store, "m\(index)", daysAgo: 10 + Double(index)) }
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let controller = makeController(backend: backend, sleeper: sleeper)
        let model = makeModel(store: store, controller: controller)
        _ = await model.confirm()
        await waitUntil { backend.performed.count == 5 }
        await sleeper.release()
        let batch = Set(backend.performed)

        controller.perform(.archive, messageID: "fresh")
        await sleeper.release()
        await waitUntil { controller.ledger.toast?.model.title == "Done" }
        XCTAssertEqual(controller.ledger.toast?.model.title, "Done", "E takes the toast")
        XCTAssertTrue(controller.ledger.undoNewest())
        await waitUntil { backend.core.cancelled == ["fresh"] }
        XCTAssertTrue(controller.ledger.undoNewest(), "the batch is still undoable")
        await waitUntil { Set(backend.core.cancelled) == batch.union(["fresh"]) }
    }

    func testDoThisLaterChangesNothing() async throws {
        let store = try makeStore()
        for index in 0..<3 { try insert(store, "m\(index)", daysAgo: 10) }
        let backend = Backend()
        let sleeper = ControlledSleeper()
        let controller = makeController(backend: backend, sleeper: sleeper)
        let model = makeModel(store: store, controller: controller)
        await model.refresh()
        // "Do this later" closes the sheet without confirming.
        await sleeper.release()
        XCTAssertNil(controller.ledger.toast)
        XCTAssertTrue(controller.overlayState.overlays.isEmpty)
        XCTAssertTrue(backend.performed.isEmpty)
        XCTAssertEqual(try store.inboxMessageIDs(olderThan: now, keepUnread: false, keepStarred: false, accountFilter: .all)
            .messageIDs.count, 3)
    }

    /// Nothing to mark: confirming does nothing.
    func testConfirmWithNothingSelectedDoesNothing() async throws {
        let store = try makeStore()
        try insert(store, "new", daysAgo: 1)
        let controller = makeController(backend: Backend(), sleeper: ControlledSleeper())
        let model = makeModel(store: store, controller: controller)
        let confirmed = await model.confirm()
        XCTAssertFalse(confirmed)
        XCTAssertNil(controller.ledger.toast)
    }

    // MARK: Entry points

    #if os(macOS)
    func testCommandCenterListsGetMeToZero() {
        var context = CommandContext(hasConversation: false, selectionCount: 0, accounts: [], smartInboxEnabled: true)
        XCTAssertFalse(CommandRegistry.commands(for: context).contains { $0.id == "split.getMeToZero" })
        context.offersGetMeToZero = true
        let command = CommandRegistry.commands(for: context).first { $0.id == "split.getMeToZero" }
        XCTAssertEqual(command?.title, "Get me to zero…")
        XCTAssertEqual(command?.category, .mailbox)
        XCTAssertEqual(CommandRegistry.action(forID: "split.getMeToZero"), .getMeToZero)
    }
    #endif

    func testRootPresentsTheSheetFromCommandCenterAndHeader() throws {
        let root = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/PlainpostRootView.swift"), encoding: .utf8)
        XCTAssertTrue(root.contains("""
                    case .getMeToZero:
                        openGetMeToZero()
        """))
        XCTAssertTrue(root.contains("onGetMeToZero: showsSplits ? { openGetMeToZero() } : nil"))
        XCTAssertTrue(root.contains("bulkCommit: messageActions.shownBulkCommitStatus, activities: activity.activities"),
                      "the held status line (shownBulkCommitStatus) leads the strip")
    }
}
