import PlainpostCore
@testable import PlainpostUI
import XCTest

/// One reply draft per conversation: R after closing a reply goes on with what was saved.
@MainActor
final class ComposeReplyResumeTests: XCTestCase {
    private final class Reader { var thread: ThreadDetailModel? }

    private func detail(_ thread: String = "t1", _ ids: [String] = ["m1"], rfc: Bool = true, to: [String] = []) -> ThreadDetailModel {
        ThreadDetailModel(
            subject: "Plans", participants: [], summaryStatus: "", actionItems: [], availableActions: [],
            messages: ids.map {
                ThreadMessageModel(
                    id: $0, sender: "maria@northwind.example", senderDisplayName: "Maria Chen", replyTo: nil,
                    dateLabel: "Sep 26", body: .plainText("Hello"), sourceThreadID: ThreadID(thread),
                    rfcMessageID: rfc ? "<\($0)@x>" : nil, inReplyTo: nil, references: [], attachments: [], to: to, cc: []
                )
            }
        )
    }

    /// The coordinator over a draft session, finding saved replies as the session does: drafts
    /// that answer one of the conversation's IDs, reopened as Drafts reopens them.
    private func make(
        policy: ComposerPresentationPolicy = .inlineReplies, rfc: Bool = true, to: [String] = []
    ) -> (ComposeCoordinator, ComposerViewModel, FanOutDraftSession) {
        let session = FanOutDraftSession()
        let composer = ComposerViewModel(composer: session)
        composer.enableAutosave(delay: .seconds(60))
        let reader = Reader()
        reader.thread = detail(rfc: rfc, to: to)
        let coordinator = ComposeCoordinator(composer: composer, undoSend: .preview(state: .sent), policy: policy,
                                             thread: { reader.thread })
        coordinator.savedReplyDraft = { conversation in
            session.storedIDs.compactMap(session.stored).first {
                $0.sourceThreadID.map { conversation.contains($0.rawValue) } ?? false
            }
            // Through JSON, as the store keeps it (`drafts.payload_json`).
            .flatMap { try? JSONDecoder().decode(Draft.self, from: JSONEncoder().encode($0)) }
            .map { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: MessageID("m1")) }
        }
        return (coordinator, composer, session)
    }

    /// Esc: what the surface does once the save is through.
    private func close(_ coordinator: ComposeCoordinator, _ composer: ComposerViewModel) async {
        let saved = await composer.saveBeforeClosing()
        XCTAssertTrue(saved)
        coordinator.isPresented = false
    }

    func testThreeOpenCloseCyclesLeaveOneDraftWithItsText() async throws {
        let (coordinator, composer, session) = make()
        for line in ["One.", "Two.", "Three."] {
            _ = await coordinator.request(.reply(messageID: "m1"))
            composer.bodyMarkdown = MailQuoteParts.split(composer.bodyMarkdown).authored + line
            await close(coordinator, composer)
        }
        XCTAssertEqual(session.storedIDs.count, 1)
        let draft = try XCTUnwrap(session.storedIDs.first.flatMap(session.stored))
        XCTAssertTrue(draft.bodyPlain.contains("One.Two.Three."), draft.bodyPlain)
    }

    /// A message with no Message-ID still has a conversation: the draft stays in it when saved again.
    func testAResumedReplyToAMessageWithoutAnIDStaysInItsConversation() async throws {
        let (coordinator, composer, session) = make(rfc: false)
        for line in ["One.", "Two."] {
            _ = await coordinator.request(.reply(messageID: "m1"))
            composer.bodyMarkdown = MailQuoteParts.split(composer.bodyMarkdown).authored + line
            await close(coordinator, composer)
        }
        XCTAssertEqual(session.storedIDs.count, 1)
        let draft = try XCTUnwrap(session.storedIDs.first.flatMap(session.stored))
        XCTAssertEqual(draft.sourceThreadID, ThreadID("t1"))
        XCTAssertTrue(draft.bodyPlain.contains("One.Two."), draft.bodyPlain)
    }

    func testReopeningShowsTheTextAndChangesNothingUntilEdited() async throws {
        let (coordinator, composer, session) = make()
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "Keep me."
        await close(coordinator, composer)
        let id = composer.lastDraftID

        let presentation = await coordinator.request(.reply(messageID: "m1"))
        XCTAssertEqual(presentation, .embedded)
        XCTAssertTrue(composer.bodyMarkdown.contains("Keep me."))
        XCTAssertEqual(composer.lastDraftID, id)
        XCTAssertEqual(composer.replyContext?.sourceThreadID, ThreadID("t1"))
        XCTAssertEqual(coordinator.inlineAnchorMessageID, "m1")
        XCTAssertFalse(composer.hasEditsSinceOpen)
        XCTAssertEqual(session.storedIDs.count, 1)
    }

    func testAReopenedDraftLocksTheSignaturePicker() async {
        let (coordinator, composer, _) = make()
        _ = await coordinator.request(.reply(messageID: "m1"))
        XCTAssertFalse(composer.signatureIsInMessage)
        composer.bodyMarkdown = "Keep me."
        await close(coordinator, composer)
        _ = await coordinator.request(.reply(messageID: "m1"))
        XCTAssertTrue(composer.signatureIsInMessage)
    }

    /// A reply reopened from Drafts reads as it was written: its quote is the quote again, not
    /// text in the body, and saving it again quotes the message once.
    func testAReopenedReplyHoldsOnlyWhatWasWrittenAndQuotesOnce() async throws {
        let (coordinator, composer, session) = make()
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "Keep me."
        await close(coordinator, composer)
        let saved = try XCTUnwrap(session.storedIDs.first.flatMap(session.stored))
        XCTAssertTrue(saved.bodyPlain.contains("> Hello"), "the saved draft holds the quote: \(saved.bodyPlain)")

        _ = await coordinator.request(.reply(messageID: "m1"))
        XCTAssertEqual(composer.bodyMarkdown, "Keep me.")
        XCTAssertTrue(composer.includesQuotedHistory)
        XCTAssertFalse(composer.hasEditsSinceOpen)
        composer.bodyMarkdown = "Keep me. And more."
        await close(coordinator, composer)
        let again = try XCTUnwrap(session.storedIDs.first.flatMap(session.stored))
        XCTAssertEqual(again.bodyPlain.components(separatedBy: "> Hello").count, 2, again.bodyPlain)
        XCTAssertTrue(again.bodyPlain.hasPrefix("Keep me. And more."), again.bodyPlain)
    }

    /// A saved reply ending in a library signature gets it back as the chosen signature; one whose
    /// quote was left out stays as it was saved.
    func testReclaimingASavedReplysSignatureAndQuote() throws {
        let signature = try MailSignature.validated(id: "sig_work", name: "Work", bodyMarkdown: "Best regards,\nOleh",
                                                    updatedAt: Date())
        let context = ComposerReplyContext(
            sourceThreadID: ThreadID("t1"), sourceMessageID: MessageID("m1"), rfcMessageID: "<m1@x>", references: [],
            recipient: "maria@northwind.example", subject: "Plans", senderName: "Maria Chen", dateLabel: "Sep 26",
            quotedBody: "Hello"
        )
        func saved(_ body: String) -> ComposerRestoreSnapshot {
            ComposerRestoreSnapshot(to: "maria@northwind.example", cc: "", bcc: "", subject: "Re: Plans", bodyMarkdown: body,
                                    presentationMode: .reply(recipient: "maria@northwind.example", subject: "Re: Plans"),
                                    replyContext: context, includesQuotedHistory: false, draftID: "drf_1")
        }
        let whole = saved("Thanks!\n\nBest regards,\nOleh\n\nOn Sep 26, Maria Chen wrote:\n> Hello")
            .reclaimingReplyParts(quoting: context, signatures: [signature])
        XCTAssertEqual(whole.bodyMarkdown, "Thanks!")
        XCTAssertTrue(whole.includesQuotedHistory)
        XCTAssertEqual(whole.signatureID, "sig_work")
        XCTAssertEqual(whole.signatureWasChosen, true)

        let unknownSignature = saved("Thanks!\n\nCheers, O.\n\nOn Sep 26, Maria Chen wrote:\n> Hello")
            .reclaimingReplyParts(quoting: context, signatures: [signature])
        XCTAssertEqual(unknownSignature.bodyMarkdown, "Thanks!\n\nCheers, O.")
        XCTAssertNil(unknownSignature.signatureWasChosen, "a signature it can't name stays in the message")

        let noQuote = saved("Thanks!\n\nBest regards,\nOleh")
        XCTAssertEqual(noQuote.reclaimingReplyParts(quoting: context, signatures: [signature]), noQuote)
    }

    func testClosingAnUntouchedReplySavesNothing() async {
        let (coordinator, composer, session) = make()
        for _ in 0..<2 {
            _ = await coordinator.request(.reply(messageID: "m1"))
            await close(coordinator, composer)
        }
        XCTAssertEqual(session.storedIDs, [])
    }

    func testClearingAResumedReplyStaysOneDraft() async {
        let (coordinator, composer, session) = make()
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "Keep me."
        await close(coordinator, composer)
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = ""
        await close(coordinator, composer)
        XCTAssertEqual(session.storedIDs.count, 1)
        XCTAssertEqual(session.storedIDs.first.flatMap(session.stored)?.bodyPlain.contains("Keep me."), false)
    }

    func testReplyAllResumesTooButAnAIReplyStartsItsOwn() async {
        let (coordinator, composer, session) = make()
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "Keep me."
        await close(coordinator, composer)
        _ = await coordinator.request(.replyAll(messageID: "m1"))
        XCTAssertTrue(composer.bodyMarkdown.contains("Keep me."))
        await close(coordinator, composer)
        _ = await coordinator.request(.aiDraftReplyAll(messageID: "m1", bodyMarkdown: "From the Auto Draft."))
        XCTAssertTrue(composer.bodyMarkdown.contains("From the Auto Draft."))
        XCTAssertFalse(composer.bodyMarkdown.contains("Keep me."))
        XCTAssertFalse(composer.signatureIsInMessage)
        XCTAssertEqual(session.storedIDs.count, 1)
    }

    func testAParkedReplyComesBack() async throws {
        let (coordinator, composer, session) = make()
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "Newer."
        await coordinator.setAsideInlineDraft()
        XCTAssertNotNil(coordinator.parkedDrafts["t1"])
        _ = await coordinator.request(.reply(messageID: "m1"))
        XCTAssertTrue(composer.bodyMarkdown.contains("Newer."))
        XCTAssertNil(coordinator.parkedDrafts["t1"])
        XCTAssertEqual(session.storedIDs.count, 1)
    }

    /// A message to the user and Li: Reply All has someone more to answer.
    private static let toGroup = ["me@x.example", "li@northwind.example"]

    /// A Reply All saved to Drafts and reopened later goes on as Reply All: on the Mac's inline
    /// reply and the iPhone's card alike, its ↩ ▾ shows Reply All and Li stays on Cc.
    func testAReplyAllReopenedFromDraftsGoesOnAsReplyAll() async throws {
        for policy in [ComposerPresentationPolicy.inlineReplies, .embedded] {
            let (coordinator, composer, session) = make(policy: policy, to: Self.toGroup)
            _ = await coordinator.request(.replyAll(messageID: "m1"))
            composer.bodyMarkdown = "All of you."
            await close(coordinator, composer)
            let saved = try XCTUnwrap(session.storedIDs.first.flatMap(session.stored))
            XCTAssertTrue(saved.repliesToAll, "\(policy)")

            if policy == .embedded {
                await coordinator.requestCard(.reply, messageID: "m1")
            } else {
                _ = await coordinator.request(.reply(messageID: "m1"))
            }
            XCTAssertEqual(coordinator.cardReply?.mode, .replyAll, "\(policy)")
            XCTAssertTrue(composer.cc.contains("li@northwind.example"), "\(policy): \(composer.cc)")
            XCTAssertEqual(composer.replyContext?.repliesToAll, true, "\(policy)")
            XCTAssertEqual(session.storedIDs.count, 1, "\(policy)")
        }
    }

    /// A Reply saved to Drafts reopens as Reply; asking for Reply All on it switches it there,
    /// adding everyone, on both apps.
    func testAReplyReopenedFromDraftsGoesOnAsReplyUntilReplyAllIsAsked() async throws {
        for policy in [ComposerPresentationPolicy.inlineReplies, .embedded] {
            let (coordinator, composer, session) = make(policy: policy, to: Self.toGroup)
            _ = await coordinator.request(.reply(messageID: "m1"))
            composer.bodyMarkdown = "Just you."
            await close(coordinator, composer)
            XCTAssertEqual(session.storedIDs.first.flatMap(session.stored)?.repliesToAll, false, "\(policy)")

            if policy == .embedded {
                await coordinator.requestCard(.reply, messageID: "m1")
            } else {
                _ = await coordinator.request(.reply(messageID: "m1"))
            }
            XCTAssertEqual(coordinator.cardReply?.mode, .reply, "\(policy)")
            await close(coordinator, composer)

            if policy == .embedded {
                await coordinator.requestCard(.replyAll, messageID: "m1")
            } else {
                _ = await coordinator.request(.replyAll(messageID: "m1"))
            }
            XCTAssertEqual(coordinator.cardReply?.mode, .replyAll, "\(policy)")
            XCTAssertTrue(composer.cc.contains("li@northwind.example"), "\(policy): \(composer.cc)")
            XCTAssertTrue(composer.bodyMarkdown.hasPrefix("Just you."), "\(policy): \(composer.bodyMarkdown)")
        }
    }

    func testEscClosesOnlyTheInnermostThing() {
        XCTAssertEqual(ComposeEscape.action(showsPalette: true, showsSchedulePopover: true), .closePalette)
        XCTAssertEqual(ComposeEscape.action(showsPalette: false, showsSchedulePopover: true), .closeSchedulePopover)
        XCTAssertEqual(ComposeEscape.action(showsPalette: false, showsSchedulePopover: false), .closeCompose)
        XCTAssertEqual(
            ComposeEscape.action(showsPalette: false, showsSchedulePopover: false, schedulePopoverJustClosed: true),
            .closeSchedulePopover, "a popover without the keyboard closes on the key before compose hears it"
        )
    }

    func testThePopoverCloseClockCoversOneKeyPress() {
        let clock = ComposePopoverCloseClock()
        let now = Date()
        XCTAssertFalse(clock.justClosed(at: now))
        clock.noteClosed(at: now)
        XCTAssertTrue(clock.justClosed(at: now.addingTimeInterval(0.1)))
        XCTAssertFalse(clock.justClosed(at: now.addingTimeInterval(1)))
    }
}
