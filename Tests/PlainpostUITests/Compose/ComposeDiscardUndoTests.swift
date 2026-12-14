import PlainpostCore
@testable import PlainpostUI
import XCTest

/// ⌘⇧, deletes the draft without asking and closes; Undo brings all of it back and saves again.
@MainActor
final class ComposeDiscardUndoTests: XCTestCase {
    private func message(_ id: String, thread: String) -> ThreadMessageModel {
        ThreadMessageModel(
            id: id, sender: "maria@northwind.example", senderDisplayName: "Maria Chen", replyTo: nil,
            dateLabel: "Sep 26", body: .plainText("Hello"), sourceThreadID: ThreadID(thread), rfcMessageID: "<\(id)@x>",
            inReplyTo: nil, references: [], attachments: []
        )
    }

    private final class Reader { var thread: ThreadDetailModel? }

    private func detail(_ thread: String, _ ids: [String]) -> ThreadDetailModel {
        ThreadDetailModel(subject: "Plans", participants: [], summaryStatus: "", actionItems: [],
                          availableActions: [], messages: ids.map { message($0, thread: thread) })
    }

    private func make(_ reader: Reader, session: FanOutDraftSession = FanOutDraftSession())
        -> (ComposeCoordinator, ComposerViewModel, FanOutDraftSession) {
        let composer = ComposerViewModel(composer: session)
        composer.enableAutosave(delay: .seconds(60))
        let coordinator = ComposeCoordinator(composer: composer, undoSend: .preview(state: .sent), policy: .inlineReplies,
                                             thread: { reader.thread })
        return (coordinator, composer, session)
    }

    func testDiscardDeletesDraftAndUndoRestores() async throws {
        let reader = Reader()
        reader.thread = detail("t1", ["m1"])
        let (coordinator, composer, session) = make(reader)
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "My reply"
        _ = await composer.saveBeforeClosing()
        let savedID = try XCTUnwrap(composer.lastDraftID)

        await coordinator.discardWithUndo()

        XCTAssertTrue(session.discarded.contains(savedID), "deleted without asking")
        XCTAssertFalse(coordinator.isPresented, "the composer closed")
        XCTAssertEqual(coordinator.discardedDraft?.toast.title, "Draft discarded")
        XCTAssertNil(coordinator.parkedDrafts["t1"], "nothing offered as Continue Draft")

        let presentation = await coordinator.undoDiscard()
        XCTAssertEqual(presentation, .embedded)
        XCTAssertTrue(coordinator.isPresented)
        XCTAssertEqual(coordinator.inlineAnchorMessageID, "m1")
        XCTAssertTrue(composer.bodyMarkdown.hasPrefix("My reply"))
        XCTAssertNil(coordinator.discardedDraft)
        XCTAssertNil(composer.lastDraftID, "the old draft is gone")
        _ = await composer.saveBeforeClosing()
        XCTAssertNotNil(composer.lastDraftID, "Undo saves again, as a new draft")
        XCTAssertNotEqual(composer.lastDraftID, savedID)
    }

    func testUndoFromAnotherConversationOpensAWindow() async throws {
        let reader = Reader()
        reader.thread = detail("t1", ["m1"])
        let (coordinator, composer, _) = make(reader)
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "My reply"
        _ = await composer.saveBeforeClosing()
        await coordinator.discardWithUndo()

        reader.thread = detail("t2", ["m2"])
        let presentation = await coordinator.undoDiscard()
        guard case let .window(.restore(snapshot)) = presentation else {
            return XCTFail("got \(presentation)")
        }
        XCTAssertTrue(snapshot.bodyMarkdown.hasPrefix("My reply"))
        XCTAssertNil(snapshot.draftID)
        XCTAssertFalse(coordinator.isPresented)
    }

    func testAnUntouchedReplyClosesWithNothingToUndo() async {
        let reader = Reader()
        reader.thread = detail("t1", ["m1"])
        let (coordinator, _, session) = make(reader)
        _ = await coordinator.request(.reply(messageID: "m1"))
        await coordinator.discardWithUndo()
        XCTAssertFalse(coordinator.isPresented)
        XCTAssertNil(coordinator.discardedDraft)
        XCTAssertTrue(session.discarded.isEmpty)
    }

    func testDiscardWithUndoSnapshotKeepsEverythingButTheDraftIdentity() async throws {
        let composer = ComposerViewModel(composer: FanOutDraftSession())
        composer.enableAutosave(delay: .seconds(60))
        composer.prepareNewMessage()
        composer.to = "anna@x.example"
        composer.subject = "Plans"
        composer.bodyMarkdown = "Hello"
        _ = await composer.saveBeforeClosing()
        XCTAssertNotNil(composer.lastDraftID)

        let snapshot = try await composer.discardWithUndo()

        XCTAssertEqual(snapshot?.to, "anna@x.example")
        XCTAssertEqual(snapshot?.subject, "Plans")
        XCTAssertEqual(snapshot?.bodyMarkdown, "Hello")
        XCTAssertNil(snapshot?.draftID)
        XCTAssertEqual(composer.bodyMarkdown, "", "the composer starts over")
    }

    func testUndoOfADiscardKeepsTheReminder() async throws {
        let composer = ComposerViewModel(composer: FanOutDraftSession())
        composer.enableAutosave(delay: .seconds(60))
        composer.prepareNewMessage()
        composer.to = "anna@x.example"
        composer.bodyMarkdown = "Hello"
        let reminder = Date(timeIntervalSince1970: 2_000_000_000)
        composer.followUpAt = reminder
        composer.followUpAlerts = false
        _ = await composer.saveBeforeClosing()

        let discarded = try await composer.discardWithUndo()
        let snapshot = try XCTUnwrap(discarded)
        XCTAssertNil(composer.followUpAt)
        composer.restore(from: snapshot)

        XCTAssertEqual(composer.followUpAt, reminder)
        XCTAssertEqual(composer.followUpAlerts, false)
        let data = try JSONEncoder().encode(snapshot)
        XCTAssertEqual(try JSONDecoder().decode(ComposerRestoreSnapshot.self, from: data).followUpAt, reminder)
    }

    /// A discard is a host kind on the undo ledger (A6), with the ledger's "Draft discarded" toast. The snapshot is
    /// all its Undo needs, so it stays the stack's ten minutes; Undo from another conversation hands the window
    /// request to `presentUndone` (the Mac opens it; the iPhone opens it on the page).
    func testLedgerUndoOfADiscardRestoresItThroughTheShell() async throws {
        let reader = Reader()
        reader.thread = detail("t1", ["m1"])
        let (coordinator, composer, _) = make(reader)
        let ledger = UndoLedger(transport: nil)
        coordinator.undoLedger = ledger
        var presented: [ComposePresentation] = []
        coordinator.presentUndone = { presented.append($0) }
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "My reply"
        _ = await composer.saveBeforeClosing()
        await coordinator.discardWithUndo()

        let toast = try XCTUnwrap(ledger.toast)
        XCTAssertEqual(toast.model.title, "Draft discarded")
        let entry = try XCTUnwrap(ledger.newestOpen())
        XCTAssertEqual(entry.hostKind, .draftDiscard)
        XCTAssertEqual(entry.expiresAt, entry.madeAt.addingTimeInterval(UndoLedger.entryLifetime))

        ledger.dismissToast()
        reader.thread = detail("t2", ["m2"])
        XCTAssertTrue(ledger.undoNewest(), "dismissing the toast leaves it on the stack")
        for _ in 0..<200 where presented.isEmpty { await Task.yield() }
        guard case let .window(.restore(snapshot))? = presented.first else { return XCTFail("got \(presented)") }
        XCTAssertTrue(snapshot.bodyMarkdown.hasPrefix("My reply"))
        XCTAssertNil(coordinator.discardedDraft)
        XCTAssertFalse(ledger.canUndo)
    }

    func testADictationWithNoDraftIsKeptAndPilesUp() {
        let reader = Reader()
        let (coordinator, _, _) = make(reader)
        coordinator.keepDictation("one")
        coordinator.keepDictation("two")
        XCTAssertEqual(coordinator.savedDictation, "one\n\ntwo")
        coordinator.forgetDictation()
        XCTAssertNil(coordinator.savedDictation)
    }
}
