import Observation
import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// The redesign's state work: a keystroke in the body touches only the body, the draft saves
/// itself after a pause and on close, and closing never asks.
@MainActor
final class ComposerAutosaveTests: XCTestCase {
    func testAKeystrokeInTheBodyChangesNothingElseTheViewsRead() {
        let saves = RecordingDraftSession()
        let composer = ComposerViewModel(composer: saves, to: "ada@example.com", subject: "Plans")
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        // The first keystroke makes the draft unsaved; the ones after it must change nothing else.
        composer.bodyMarkdown = "H"
        let changed = ObservationLog()
        withObservationTracking {
            _ = composer.to
            _ = composer.cc
            _ = composer.bcc
            _ = composer.subject
            _ = composer.hasUnsavedChanges
            _ = composer.hasBodyText
            _ = composer.statusMessage
            _ = composer.isSendScheduled
            _ = composer.lastSentMessageID
            _ = composer.isWorking
            _ = composer.saveState
            _ = composer.canPerformSendAction
            _ = composer.attachmentItems
            _ = composer.sendLaterAvailability
            _ = composer.followUpAvailability
            _ = composer.fromAccounts
            _ = composer.fixedFromAddress
        } onChange: {
            changed.note()
        }
        composer.bodyMarkdown = "He"
        composer.bodyMarkdown = "Hel"
        XCTAssertEqual(changed.count, 0, "typing redraws only what reads the body")

        let bodyChanged = ObservationLog()
        withObservationTracking { _ = composer.bodyMarkdown } onChange: { bodyChanged.note() }
        composer.bodyMarkdown = "Hell"
        XCTAssertEqual(bodyChanged.count, 1, "the editor still follows the body")
    }

    func testWritingTheSameValueAgainIsNoChange() {
        let composer = ComposerViewModel(composer: RecordingDraftSession(), to: "ada@example.com")
        let changed = ObservationLog()
        withObservationTracking {
            _ = composer.to
            _ = composer.hasUnsavedChanges
        } onChange: { changed.note() }
        composer.to = "ada@example.com"
        XCTAssertEqual(changed.count, 0)
        XCTAssertFalse(composer.hasUnsavedChanges, "an unchanged value isn't an edit")
    }

    func testAutosaveWaitsForThePauseAfterTheLastEdit() async {
        let saves = RecordingDraftSession()
        let clock = ManualAutosaveClock()
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: clock.sleep)
        XCTAssertEqual(composer.saveState, .new)

        composer.to = "ada@example.com"
        composer.bodyMarkdown = "H"
        composer.bodyMarkdown = "Hi"
        XCTAssertEqual(composer.saveState, .editing)
        await eventually { clock.waiting == 1 }
        XCTAssertEqual(clock.waiting, 1, "each edit restarts the pause; only the last one is waiting")
        XCTAssertEqual(saves.saved.count, 0, "nothing saves while typing")

        clock.advance()
        await eventually { saves.saved.count == 1 }
        XCTAssertEqual(saves.saved.last?.bodyMarkdown, "Hi")
        await eventually { composer.saveState == .saved }
        XCTAssertEqual(composer.saveState, .saved)
        XCTAssertFalse(composer.hasUnsavedChanges)
        XCTAssertNil(composer.statusMessage, "an autosave says so in the header, not in the status line")
    }

    func testAutosaveSkipsContentItAlreadySaved() async {
        let saves = RecordingDraftSession()
        let clock = ManualAutosaveClock()
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: clock.sleep)
        composer.bodyMarkdown = "Hi"
        await eventually { clock.waiting == 1 }
        clock.advance()
        await eventually { saves.saved.count == 1 }

        composer.bodyMarkdown = "Hi!"
        composer.bodyMarkdown = "Hi"
        XCTAssertTrue(composer.hasUnsavedChanges)
        await eventually { clock.waiting == 1 }
        clock.advance()
        await eventually { !composer.hasUnsavedChanges }
        XCTAssertEqual(saves.saved.count, 1, "the same content isn't written again")
        XCTAssertEqual(composer.saveState, .saved)
    }

    func testAutosaveNeverSavesAnEmptyDraftOrDuringAIWriting() async {
        let saves = RecordingDraftSession()
        let clock = ManualAutosaveClock()
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: clock.sleep)
        composer.bodyMarkdown = "  "
        XCTAssertEqual(clock.waiting, 0)
        await composer.autosaveNow()
        XCTAssertEqual(saves.saved.count, 0, "white space is an empty draft")

        composer.bodyMarkdown = "Draft"
        composer.isDraftingAIBody = true
        await composer.autosaveNow()
        XCTAssertEqual(saves.saved.count, 0, "AI is writing the body")
        await eventually { clock.waiting == 1 }
        XCTAssertEqual(clock.waiting, 1, "it tries again after another pause")
        composer.isDraftingAIBody = false
        clock.advance()
        await eventually { saves.saved.count == 1 }
        XCTAssertEqual(saves.saved.count, 1)
    }

    func testAFailedAutosaveShowsInTheHeaderAndKeepsTheEdits() async {
        let saves = RecordingDraftSession()
        saves.failsNextSave = true
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        composer.bodyMarkdown = "Hi"
        await composer.autosaveNow()
        XCTAssertEqual(composer.saveState, .failed)
        XCTAssertTrue(composer.hasUnsavedChanges)
        await composer.autosaveNow()
        XCTAssertEqual(composer.saveState, .saved, "the next save clears it")
    }

    func testClosingSavesWithoutAsking() async {
        let saves = RecordingDraftSession()
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        composer.subject = "An unfinished note"
        composer.saveOnDismiss()
        await eventually { saves.saved.count == 1 }
        XCTAssertEqual(saves.saved.first?.subject, "An unfinished note")
        XCTAssertNotNil(composer.lastDraftID)
    }

    func testClosingAnEmptyDraftSavesNothingAndDeletesOneEmptied() async {
        let saves = RecordingDraftSession()
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        composer.saveOnDismiss()
        await Task.yield()
        XCTAssertEqual(saves.saved.count, 0, "an empty new draft is simply dropped")

        composer.bodyMarkdown = "Hi"
        await composer.autosaveNow()
        let saved = try? XCTUnwrap(composer.lastDraftID)
        composer.bodyMarkdown = ""
        composer.saveOnDismiss()
        await eventually { saves.discarded.count == 1 }
        XCTAssertEqual(saves.discarded, [saved].compactMap { $0 }, "a draft emptied of everything is deleted, not saved empty")
    }

    func testOnlyAnAutosavingComposerSavesOnClose() async {
        let saves = RecordingDraftSession()
        let composer = ComposerViewModel(composer: saves)
        composer.bodyMarkdown = "Mac keeps asking"
        composer.saveOnDismiss()
        await Task.yield()
        XCTAssertEqual(saves.saved.count, 0)
        XCTAssertTrue(composer.holdsUnfinishedDraft, "without autosave, unsaved edits are what holds the host")
    }

    func testAnAutosavingComposerHoldsTheHostWhileItHasContent() async {
        let composer = ComposerViewModel(composer: RecordingDraftSession())
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        XCTAssertFalse(composer.holdsUnfinishedDraft)
        composer.bodyMarkdown = "Hi"
        await composer.autosaveNow()
        XCTAssertFalse(composer.hasUnsavedChanges)
        XCTAssertTrue(composer.holdsUnfinishedDraft, "saved, but still open: a notification tap waits for the close")
    }

    func testAnAutosaveThatFinishesAfterANewMessageStaysOutOfIt() async {
        let gate = AutosaveGate()
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler(), asyncComposer: GatedAutosaves(gate: gate))
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        composer.bodyMarkdown = "First"
        let first = Task { await composer.autosaveNow() }
        await gate.waitUntilEntered()
        XCTAssertEqual(composer.saveState, .saving)
        composer.prepareNewMessage()
        await gate.release()
        await first.value
        XCTAssertNil(composer.lastDraftID, "the new message isn't the old draft")
        XCTAssertEqual(composer.saveState, .new)
    }

    func testAnUntouchedReplyNeverBecomesADraft() async {
        let saves = RecordingDraftSession()
        let clock = ManualAutosaveClock()
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: clock.sleep)
        composer.prepareReply(context: Self.replyContext)
        composer.prepareReplyAll(context: Self.replyContext)
        composer.markOpened()
        XCTAssertEqual(composer.saveState, .new, "what the reply opened with isn't an edit")
        XCTAssertFalse(composer.holdsUnfinishedDraft)

        clock.advance()
        await composer.autosaveNow()
        composer.saveOnDismiss()
        await Task.yield()
        try? await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(saves.saved.count, 0, "no autosave and no save on close for an untouched reply")
        XCTAssertEqual(clock.waiting, 0, "nothing is waiting to save it")
        XCTAssertNil(composer.lastDraftID)
    }

    func testAReplyWithOneEditAutosaves() async {
        let saves = RecordingDraftSession()
        let clock = ManualAutosaveClock()
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: clock.sleep)
        composer.prepareReply(context: Self.replyContext)
        composer.markOpened()
        composer.bodyMarkdown = "Sounds good"
        XCTAssertEqual(composer.saveState, .editing)
        await eventually { clock.waiting == 1 }
        clock.advance()
        await eventually { saves.saved.count == 1 }
        XCTAssertEqual(saves.saved.first?.subject, "Re: Quarterly planning")
        XCTAssertEqual(composer.saveState, .saved)
    }

    func testAnAIDraftedReplyClosedUntouchedIsSaved() async {
        let saves = RecordingDraftSession()
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        composer.prepareAIDraftReply(context: Self.replyContext, bodyMarkdown: "Thanks Maria, Tuesday works.")
        composer.markOpened()
        XCTAssertTrue(composer.holdsUnfinishedDraft)
        composer.saveOnDismiss()
        await eventually { saves.saved.count == 1 }
        XCTAssertEqual(saves.saved.first?.bodyMarkdown.hasPrefix("Thanks Maria, Tuesday works."), true,
                       "the body the person asked AI for is kept as a draft")
    }

    func testAQuickReplyClosedUntouchedIsSaved() async {
        let saves = RecordingDraftSession()
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        composer.prepareReply(context: Self.replyContext)
        composer.applyTemplate(MailTemplate(id: "t", name: "Thanks", bodyMarkdown: "Thanks, got it.", createdAt: Date(timeIntervalSince1970: 0)))
        composer.markOpened()
        composer.saveOnDismiss()
        await eventually { saves.saved.count == 1 }
        XCTAssertEqual(saves.saved.count, 1, "a template the person picked is kept")

        composer.prepareReply(context: Self.replyContext)
        composer.markOpened()
        composer.saveOnDismiss()
        try? await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(saves.saved.count, 1, "the next plain reply, untouched, still makes no draft")
    }

    func testAnUntouchedForwardClosesWithoutADraft() async {
        let saves = RecordingDraftSession()
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        composer.prepareForward(
            context: ComposerForwardContext(sourceMessageID: MessageID("msg_1"), subject: "Plans", senderName: "Maria",
                                            senderAddress: "maria@northwind.example", dateLabel: "Mon", quotedBody: "Hi"),
            attachments: [], unavailable: []
        )
        composer.markOpened()
        composer.saveOnDismiss()
        try? await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(saves.saved.count, 0)
    }

    func testARestoredUnsavedSnapshotStillSavesOnClose() async {
        let saves = RecordingDraftSession()
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        composer.restore(from: .preview())
        composer.markOpened()
        composer.saveOnDismiss()
        await eventually { saves.saved.count == 1 }
        XCTAssertEqual(saves.saved.count, 1, "a snapshot that was never saved is kept, touched or not")
    }

    func testADeleteStillInFlightLeavesTheNextComposeAlone() async {
        let saveGate = AutosaveGate()
        await saveGate.release()
        let deleteGate = AutosaveGate()
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler(),
                                         asyncComposer: GatedAutosaves(gate: saveGate, discardGate: deleteGate))
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        composer.bodyMarkdown = "First"
        await composer.autosaveNow()
        XCTAssertNotNil(composer.lastDraftID)

        // Emptied and closed: the delete goes to the Node and waits there.
        composer.bodyMarkdown = ""
        composer.saveOnDismiss()
        await deleteGate.waitUntilEntered()
        // A Reply opens meanwhile and the person types.
        composer.prepareReply(context: Self.replyContext)
        composer.markOpened()
        composer.bodyMarkdown = "Typed into the reply"
        await deleteGate.release()
        try? await Task.sleep(for: .milliseconds(50))
        XCTAssertEqual(composer.bodyMarkdown, "Typed into the reply", "the late delete didn't reset the reply")
        XCTAssertEqual(composer.subject, "Re: Quarterly planning")
    }

    func testAReadOnlyAccountsDraftStillAutosaves() async {
        let saves = RecordingDraftSession()
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        composer.sendBlockedReason = "This account is read-only."
        composer.bodyMarkdown = "Notes to finish later"
        await composer.autosaveNow()
        XCTAssertEqual(saves.saved.count, 1, "saving doesn't depend on whether sending is allowed")
        XCTAssertFalse(composer.closeNeedsConfirmation)
    }

    func testClosingAsksWhenTheDraftCantBeSaved() async {
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        XCTAssertFalse(composer.closeNeedsConfirmation, "nothing to lose yet")
        composer.bodyMarkdown = "Words worth keeping"
        XCTAssertTrue(composer.closeNeedsConfirmation, "no store to save to: closing must ask")
        let closed = await composer.saveBeforeClosing()
        XCTAssertFalse(closed)
    }

    func testClosingAsksAfterAFailedSave() async {
        let saves = RecordingDraftSession()
        saves.failsNextSave = true
        let composer = ComposerViewModel(composer: saves)
        composer.enableAutosave(sleep: ManualAutosaveClock().sleep)
        composer.bodyMarkdown = "Hi"
        await composer.autosaveNow()
        XCTAssertTrue(composer.closeNeedsConfirmation)
        let closed = await composer.saveBeforeClosing()
        XCTAssertTrue(closed, "✕ tries again, and closes once it saved")
        XCTAssertFalse(composer.closeNeedsConfirmation)
    }

    private static let replyContext = ComposerReplyContext(
        sourceThreadID: nil, sourceMessageID: MessageID("msg_1"), rfcMessageID: "<a@x>", references: [],
        recipient: "maria@northwind.example", subject: "Quarterly planning", senderName: "Maria", dateLabel: "Mon",
        quotedBody: "Hi", cc: ["tom@okafor.example"]
    )

    func testAttachmentItemsFollowTheAttachmentsWithoutTheirBytes() {
        let composer = ComposerViewModel(composer: RecordingDraftSession())
        composer.attachments = [
            DraftAttachment(id: "a", filename: "photo.jpg", mimeType: "image/jpeg", data: Data(count: 2_048)),
            DraftAttachment(id: "b", filename: "notes.pdf", mimeType: "application/pdf", data: Data(count: 10)),
        ]
        XCTAssertEqual(composer.attachmentItems.map(\.id), ["a", "b"])
        XCTAssertEqual(composer.attachmentItems.map(\.isImage), [true, false])
        XCTAssertEqual(composer.attachmentItems.first?.byteCount, 2_048)
        XCTAssertEqual(composer.attachmentData(id: "b")?.count, 10)
    }

    /// Polls `condition` while the composer's tasks run.
    private func eventually(_ condition: () -> Bool) async {
        for _ in 0..<400 where !condition() {
            try? await Task.sleep(for: .milliseconds(5))
        }
    }
}

/// Counts `withObservationTracking`'s change calls, which may come from any thread.
final class ObservationLog: @unchecked Sendable {
    private let lock = NSLock()
    private var value = 0
    var count: Int { lock.withLock { value } }
    func note() { lock.withLock { value += 1 } }
}

/// The autosave pause, advanced by the test. A cancelled sleep throws, as `Task.sleep` does.
final class ManualAutosaveClock: @unchecked Sendable {
    private let lock = NSLock()
    private var sleepers: [UUID: CheckedContinuation<Void, Error>] = [:]

    var waiting: Int { lock.withLock { sleepers.count } }

    var sleep: @Sendable (Duration) async throws -> Void {
        { [self] _ in try await self.wait() }
    }

    private func wait() async throws {
        let id = UUID()
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                lock.withLock { sleepers[id] = continuation }
                if Task.isCancelled { cancel(id) }
            }
        } onCancel: {
            cancel(id)
        }
    }

    private func cancel(_ id: UUID) {
        lock.withLock { sleepers.removeValue(forKey: id) }?.resume(throwing: CancellationError())
    }

    /// Ends every pause now waiting.
    func advance() {
        let woken = lock.withLock {
            defer { sleepers.removeAll() }
            return Array(sleepers.values)
        }
        woken.forEach { $0.resume() }
    }
}

/// Records each save and delete; one draft ID per session, as the runtime's handlers keep.
private final class RecordingDraftSession: ComposerDraftSessionHandling, @unchecked Sendable {
    private(set) var saved: [ComposerDraftInput] = []
    private(set) var discarded: [String] = []
    var failsNextSave = false
    private let identity = ComposerDraftIdentity()

    func saveDraft(input: ComposerDraftInput) throws -> Draft {
        if failsNextSave {
            failsNextSave = false
            throw CocoaError(.fileWriteUnknown)
        }
        saved.append(input)
        return Draft(
            id: identity.current(orCreate: { DraftID("drf_\(UUID().uuidString.lowercased())") }),
            accountID: AccountID("acc_personal"), from: EmailAddress("me@example.com"),
            to: [], cc: [], bcc: [], subject: input.subject, bodyPlain: input.bodyPlain,
            createdBy: "test", aiGenerated: false, sourceThreadID: nil
        )
    }

    func beginNewDraftSession() { identity.reset() }
    func restoreDraftSession(draftID: String, revision: Int64?) { identity.restore(DraftID(draftID), revision: revision) }
    func discardDraft(draftID: String) throws {
        discarded.append(draftID)
        identity.reset()
    }
}

private actor AutosaveGate {
    private var entered = false
    private var released = false
    private var continuation: CheckedContinuation<Void, Never>?

    func enter() async {
        entered = true
        if !released { await withCheckedContinuation { continuation = $0 } }
    }

    func waitUntilEntered() async {
        for _ in 0..<400 where !entered { try? await Task.sleep(for: .milliseconds(5)) }
    }

    func release() {
        released = true
        continuation?.resume()
        continuation = nil
    }
}

/// A Node-style async draft handler whose save waits for the test.
private struct GatedAutosaves: AsyncComposerHandling {
    let gate: AutosaveGate
    var discardGate: AutosaveGate?

    func discardDraft(draftID _: String) async throws {
        await discardGate?.enter()
    }

    func saveDraft(input: ComposerDraftInput) async throws -> Draft {
        await gate.enter()
        return Draft(
            id: DraftID("drf_gated"), accountID: AccountID("acc_personal"), from: EmailAddress("me@example.com"),
            to: [], cc: [], bcc: [], subject: input.subject, bodyPlain: input.bodyPlain,
            createdBy: "test", aiGenerated: false, sourceThreadID: nil
        )
    }
}
