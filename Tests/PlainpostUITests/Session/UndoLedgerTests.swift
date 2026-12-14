import XCTest
import PlainpostCore
import PlainpostProtocolTypes
@testable import PlainpostUI

/// The shared undo ledger (client-runtime A5, O1 b): one stack for both apps, read from the core.
@MainActor
final class UndoLedgerTests: XCTestCase {
    private func action(_ operationIDs: [String], window: TimeInterval = 4,
                        undone: @escaping @MainActor (Bool) -> Void = { _ in }) -> UndoLedger.LocalAction {
        UndoLedger.LocalAction(
            operationIDs: operationIDs, windowEndsAt: Date().addingTimeInterval(window),
            undone: undone
        )
    }

    private func settle() async {
        for _ in 0..<60 { await Task.yield() }
    }

    /// Waits, bounded by time rather than by yields, for the ledger's async core call to land.
    private func waitFor(_ condition: () -> Bool, file: StaticString = #filePath, line: UInt = #line) async {
        let deadline = ContinuousClock.now + .seconds(5)
        while ContinuousClock.now < deadline {
            if condition() { return }
            await Task.yield()
            try? await Task.sleep(for: .milliseconds(1))
        }
        XCTFail("timed out", file: file, line: line)
    }

    /// ⌘Z sees what was done elsewhere: an entry on the core's stack from another window or Ask Mail, newer than
    /// this session's, is undone first, by its entry ID.
    func testZUndoesTheNewestEntryWhereverItWasMade() async {
        let core = FakeMailIntentCore()
        let ledger = UndoLedger(transport: core)
        var undone: [Bool] = []
        let mine = ledger.register(action(["op-1"], undone: { undone.append($0) }), title: MailUndoToastModel(title: "Done"), toastLifetime: .seconds(4))
        XCTAssertEqual(ledger.toast?.id, mine)
        core.addForeignEntry(id: "agent-entry", title: "Ask Mail archived 12", createdAt: Date().addingTimeInterval(5), operationID: "op-agent")

        let newest = ledger.newestOpen()
        XCTAssertEqual(newest?.id, "agent-entry")
        XCTAssertEqual(newest?.title, "Ask Mail archived 12", "labelled as theirs")
        XCTAssertTrue(ledger.undoNewest())
        await waitFor { !core.undoRequests.isEmpty }
        await settle()
        XCTAssertEqual(core.undoRequests, ["agent-entry"])
        XCTAssertEqual(core.undoActors, [.init(origin: .human, surface: .shortcut)],
                       "Ask Mail's entry is undone as the person who pressed ⌘Z, never as Ask Mail")
        XCTAssertTrue(undone.isEmpty, "this session's action is left alone")
        XCTAssertEqual(ledger.newestOpen()?.id, mine)
    }

    /// The toast's Undo undoes the action's core entries as the person in the UI (agent-actions design 3.1).
    func testTheToastsUndoNamesThePersonAsItsActor() async {
        let core = FakeMailIntentCore()
        let ledger = UndoLedger(transport: core)
        var local = action(["op-1"])
        local.coreEntryIDs = ["e1"]
        core.addForeignEntry(id: "e1", title: "Done", createdAt: Date(), operationID: "op-1")
        let id = ledger.register(local, title: MailUndoToastModel(title: "Done"), toastLifetime: .seconds(4))
        ledger.undo(id)
        await waitFor { !core.undoRequests.isEmpty }
        await settle()
        XCTAssertEqual(core.undoRequests, ["e1"])
        XCTAssertEqual(core.undoActors, [.init(origin: .human, surface: .ui)])
    }

    /// A core entry that belongs to this session's action is folded into it: the stack lists the action once.
    func testCoreEntriesOfALocalActionAreListedOnce() {
        let core = FakeMailIntentCore()
        let ledger = UndoLedger(transport: core)
        let id = ledger.register(action(["op-1", "op-2"]), title: MailUndoToastModel(title: "Done"), toastLifetime: nil)
        XCTAssertNil(ledger.toast, "no lifetime: no toast")
        core.addForeignEntry(id: "e1", title: "Done", createdAt: Date(), operationID: "op-1")
        core.addForeignEntry(id: "e2", title: "Done", createdAt: Date(), operationID: "op-2")
        ledger.attach(coreEntryID: "e1", to: id)
        ledger.attach(coreEntryID: "e2", to: id)
        ledger.refresh()
        XCTAssertEqual(ledger.entries.map(\.id), [id])
    }

    /// The stack keeps 20 entries, the newest; an entry is open ten minutes.
    func testTheStackKeepsTwentyEntriesForTenMinutes() {
        let ledger = UndoLedger(transport: FakeMailIntentCore())
        for index in 0..<25 {
            ledger.register(action(["op-\(index)"]), title: MailUndoToastModel(title: "Done \(index)"), toastLifetime: nil)
        }
        XCTAssertEqual(ledger.entries.count, UndoLedger.depth)
        XCTAssertEqual(ledger.entries.first?.title, "Done 24")
        XCTAssertEqual(ledger.entries.last?.title, "Done 5")
        XCTAssertTrue(ledger.canUndo)
        let later = Date().addingTimeInterval(UndoLedger.entryLifetime + 1)
        ledger.now = { later }
        XCTAssertFalse(ledger.canUndo, "expired")
        XCTAssertNil(ledger.newestOpen())
    }

    /// The toast lasts its lifetime in the window's toast slot; its going keeps the entry undoable.
    func testTheToastGoesAfterItsLifetimeAndTheEntryStays() async {
        let ledger = UndoLedger(transport: FakeMailIntentCore())
        let presenter = PlainpostToastPresenter()
        let waited = WaitLog()
        presenter.sleep = { duration in await waited.append(duration) }
        ledger.register(action(["op-1"]), title: MailUndoToastModel(title: "Done"), toastLifetime: .seconds(8))
        XCTAssertEqual(ledger.toast?.model.lifetime, .seconds(8))
        presenter.show(MailToasts.ledger(try! XCTUnwrap(ledger.toast), ledger: ledger))
        await settle()
        let durations = await waited.durations
        XCTAssertEqual(durations, [.seconds(8)])
        XCTAssertNil(presenter.current)
        XCTAssertNil(ledger.toast)
        XCTAssertTrue(ledger.canUndo)
    }

    /// Undo pressed before the change reached the core waits for it, then cancels it: never before, so the change
    /// can't arrive after its cancel.
    func testUndoWaitsForTheChangeToReachTheCore() async {
        let core = FakeMailIntentCore()
        let ledger = UndoLedger(transport: core)
        let made = UndoLedger.MadeSignal()
        var local = action(["op-1"])
        local.made = Task { await made.wait() }
        let id = ledger.register(local, title: MailUndoToastModel(title: "Done"), toastLifetime: .seconds(4))
        ledger.undo(id)
        await settle()
        XCTAssertTrue(core.cancelRequests.isEmpty, "nothing sent before the change is there")
        _ = core.record(.archive, "m1", MailIntentRequest(operationID: "op-1", undoWindow: .seconds(4), undoTitle: nil),
                        result: .init(messageID: MessageID("m1"), action: .archive))
        made.fire()
        await settle()
        XCTAssertEqual(core.cancelRequests, ["op-1"])
        XCTAssertEqual(core.cancelled, ["m1"])
    }

    /// Without a store-first route the ledger has nothing to undo with: Undo fails and says so.
    func testWithoutATransportUndoFails() async {
        let ledger = UndoLedger(transport: nil)
        var failures: [String] = []
        ledger.reportFailure = { failures.append($0) }
        let id = ledger.register(action(["op-1"]), title: MailUndoToastModel(title: "Done"), toastLifetime: nil)
        ledger.undo(id)
        await settle()
        XCTAssertEqual(failures, [UndoLedger.failedMessage])
        XCTAssertTrue(ledger.canUndo, "still open: nothing happened")
    }

    // MARK: Host kinds (A6)

    private func host(_ kind: UndoLedger.HostKind, expiresAt: Date? = nil, log: @escaping (UndoLedger.HostKind) -> Void,
                      succeeds: Bool = true) -> UndoLedger.HostAction {
        UndoLedger.HostAction(kind: kind, expiresAt: expiresAt) {
            log(kind)
            return succeeds
        }
    }

    /// One stack: Z undoes the newest entry whatever made it (a mail action, a label change, a block), with no
    /// priority between sources. Host entries keep their place when the core's stack is read.
    func testZUndoesTheNewestEntryWhateverKindMadeIt() async {
        let core = FakeMailIntentCore()
        let ledger = UndoLedger(transport: core)
        var undone: [UndoLedger.HostKind] = []
        var clock = Date()
        ledger.now = { clock }
        _ = core.record(.archive, "m1", MailIntentRequest(operationID: "op-1", undoWindow: .seconds(30), undoTitle: nil),
                        result: .init(messageID: MessageID("m1"), action: .archive))
        let mail = ledger.register(UndoLedger.LocalAction(operationIDs: ["op-1"], windowEndsAt: clock.addingTimeInterval(30), undone: { _ in }),
                                   title: MailUndoToastModel(title: "Done"), toastLifetime: nil)
        clock += 1
        ledger.registerHost(host(.labels, log: { undone.append($0) }), title: "Labeled Work")
        clock += 1
        ledger.registerHost(host(.block, log: { undone.append($0) }), title: "Blocked bob@x.com")

        XCTAssertEqual(ledger.newestOpen()?.hostKind, .block, "the newest, after reading the core's stack")
        XCTAssertTrue(ledger.undoNewest())
        await settle()
        XCTAssertEqual(undone, [.block])
        XCTAssertTrue(ledger.undoNewest())
        await settle()
        XCTAssertEqual(undone, [.block, .labels])
        XCTAssertEqual(ledger.newestOpen()?.id, mail)
        XCTAssertTrue(ledger.undoNewest())
        await settle()
        XCTAssertEqual(core.cancelled, ["m1"], "then the mail action, through the core")
        XCTAssertFalse(ledger.canUndo)
    }

    /// A host entry is open its source's time (`expiresAt`), else the stack's ten minutes; `endHost` takes it off
    /// (its toast went, the send left); a failed Undo leaves it open to try again.
    func testAHostEntryLastsWhileItsSourceCanUndoIt() async {
        let ledger = UndoLedger(transport: nil)
        let start = Date()
        var clock = start
        ledger.now = { clock }
        var undone = 0
        let blocked = ledger.registerHost(host(.block, expiresAt: start.addingTimeInterval(8), log: { _ in undone += 1 }), title: "Blocked")
        let labeled = ledger.registerHost(host(.labels, log: { _ in }), title: "Labeled Work")
        XCTAssertEqual(ledger.entries.first { $0.id == labeled }?.expiresAt, start.addingTimeInterval(UndoLedger.entryLifetime))
        clock = start.addingTimeInterval(9)
        XCTAssertFalse(ledger.isOpen(blocked), "past its source's window")
        ledger.undo(blocked)
        await settle()
        XCTAssertEqual(undone, 0, "an expired entry isn't undone")
        XCTAssertTrue(ledger.isOpen(labeled))
        ledger.endHost(labeled)
        XCTAssertFalse(ledger.canUndo, "ended by its source")
        ledger.endHost(labeled)
        ledger.endHost(nil)

        let failing = ledger.registerHost(host(.mute, log: { _ in }, succeeds: false), title: "Muted")
        ledger.undo(failing)
        await settle()
        XCTAssertTrue(ledger.isOpen(failing), "a failed Undo can be tried again")
    }

    /// A host entry with a toast shows the ledger's toast, in place of an older one, with its own button identifier;
    /// Undo from it runs the feature's Undo.
    func testAHostToastTakesTheToastAndItsUndoRunsTheFeature() async throws {
        let ledger = UndoLedger(transport: FakeMailIntentCore())
        ledger.register(action(["op-1"]), title: MailUndoToastModel(title: "Done"), toastLifetime: .seconds(8))
        var undone: [UndoLedger.HostKind] = []
        let id = ledger.registerHost(host(.splitMove, log: { undone.append($0) }), title: "Always Important: a@x.com",
                                     toast: MailUndoToastModel(title: "Always Important: a@x.com"), buttonIdentifier: "mailbox.split-undo")
        XCTAssertEqual(ledger.toast?.id, id)
        XCTAssertEqual(ledger.toast?.model.title, "Always Important: a@x.com")
        XCTAssertEqual(ledger.toast?.buttonIdentifier, "mailbox.split-undo")
        let presenter = PlainpostToastPresenter()
        presenter.sleep = { _ in try? await Task.sleep(for: .seconds(3600)) }
        let toast = MailToasts.ledger(try XCTUnwrap(ledger.toast), ledger: ledger)
        XCTAssertEqual(toast.action?.identifier, "mailbox.split-undo")
        presenter.show(toast)
        presenter.performAction()
        await settle()
        XCTAssertEqual(undone, [.splitMove])
        XCTAssertNil(ledger.toast)
        XCTAssertEqual(ledger.entries.first { $0.id == id }?.state, .undone)
    }

    /// Every host kind has its ledger test: this list is the kinds A6 put on the ledger.
    func testTheHostKinds() {
        XCTAssertEqual(UndoLedger.HostKind.allCases, [.labels, .snooze, .splitMove, .block, .mute, .draftDiscard, .undoSend])
    }
}

private actor WaitLog {
    var durations: [Duration] = []
    func append(_ duration: Duration) { durations.append(duration) }
}
