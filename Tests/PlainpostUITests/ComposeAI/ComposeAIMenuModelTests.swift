import Observation
import XCTest
import PlainpostAI
import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport
@testable import PlainpostUI

@MainActor
final class ComposeAIMenuModelTests: XCTestCase {
    private func newMessage(body: String) -> ComposerViewModel {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.to = "maria@northwind.example"
        composer.subject = "Plans"
        composer.bodyMarkdown = body
        return composer
    }

    private func reply(body: String) -> ComposerViewModel {
        let composer = ComposerViewModel.preview()
        composer.prepareReply(context: ComposerReplyContext(
            sourceThreadID: ThreadID("t1"), sourceMessageID: MessageID("m1"), rfcMessageID: "<m1@x>",
            references: [], recipient: "maria@northwind.example", subject: "Planning",
            senderName: "Maria Chen", dateLabel: "Sep 26", quotedBody: "Secret plans"
        ))
        composer.bodyMarkdown = body
        return composer
    }

    private func model(
        _ composer: ComposerViewModel,
        _ fake: FakeRewrites,
        status: ComposeAIStatus = .available(runsLocally: true, providerName: "Apple Foundation Models"),
        drafts: FakeDrafts? = nil
    ) -> ComposeAIMenuModel {
        var draftReply: (@MainActor @Sendable (MessageID) async throws -> String)?
        if let drafts {
            draftReply = { messageID in try await drafts.draft(messageID) }
        }
        let model = ComposeAIMenuModel(
            composer: composer,
            services: ComposeAIServices(
                status: { status },
                rewrite: { text, action in try await fake.rewrite(text, action) },
                translationLanguages: { [TranslationLanguageOption(id: "de", localizedName: "German")] },
                draftReply: draftReply
            )
        )
        model.refresh()
        return model
    }

    // MARK: Whole body (iPhone; Mac without a selection)

    /// The keyboard bar's AI button reads `canRewrite` on every render: typing on in a body that
    /// already has text must not change what it reads.
    func testTypingDoesNotRedrawTheAIButton() {
        let composer = newMessage(body: "Hi")
        let menu = model(composer, FakeRewrites { $0 })
        XCTAssertTrue(menu.canRewrite)
        let changed = ObservationLog()
        withObservationTracking { _ = menu.canRewrite } onChange: { changed.note() }
        composer.bodyMarkdown = "Hi Maria"
        composer.bodyMarkdown = "Hi Maria, see you"
        XCTAssertEqual(changed.count, 0, "canRewrite reads a flag that only moves when the body gains or loses text")
        composer.bodyMarkdown = ""
        XCTAssertEqual(changed.count, 1)
        XCTAssertFalse(menu.canRewrite)
    }

    func testAQuoteAloneIsNothingToRewrite() {
        let composer = newMessage(body: "\n\n\(TemplateResolver.forwardedMessageHeader)\nFrom: Maria\n\nHi")
        XCTAssertFalse(model(composer, FakeRewrites { $0 }).canRewrite, "only the forwarded message, nothing written")
    }

    func testProofreadReplacesTheBodyAndOffersUndo() async {
        let composer = newMessage(body: "see you tuesday")
        let fake = FakeRewrites { _ in "See you Tuesday." }
        let menu = model(composer, fake)

        await menu.run(.proofread)

        XCTAssertEqual(composer.bodyMarkdown, "See you Tuesday.")
        let texts = await fake.texts
        let actions = await fake.actions
        XCTAssertEqual(texts, ["see you tuesday"])
        XCTAssertEqual(actions, [.proofread])
        XCTAssertTrue(menu.showsUndo)
        XCTAssertEqual(menu.undo?.message, ComposeAIMenuModel.rewriteUndoMessage)
        XCTAssertNil(menu.failure)
        XCTAssertFalse(menu.isConfirmingDraftReply, "a rewrite never asks first; Undo covers it")
        XCTAssertTrue(composer.hasUnsavedChanges)
    }

    func testUndoRestoresTheBodyAndIsHiddenOnceTheBodyChanges() async {
        let composer = newMessage(body: "see you tuesday")
        let menu = model(composer, FakeRewrites { _ in "See you Tuesday." })

        await menu.run(.proofread)
        composer.bodyMarkdown = "See you Tuesday. Edited"
        XCTAssertFalse(menu.showsUndo, "the person changed the AI text")

        composer.bodyMarkdown = "see you tuesday"
        await menu.run(.proofread)
        menu.undoLastChange()
        XCTAssertEqual(composer.bodyMarkdown, "see you tuesday")
        XCTAssertFalse(menu.showsUndo)
        XCTAssertNil(menu.undo)
    }

    func testSendWaitsWhileARewriteRunsAndASecondOneIsRefused() async {
        let composer = newMessage(body: "Ready to send")
        let fake = FakeRewrites(holds: true) { _ in "Ready." }
        let menu = model(composer, fake)
        XCTAssertTrue(composer.canSend)

        let pending = Task { await menu.run(.shorten) }
        await fake.waitForRequest()
        XCTAssertTrue(menu.isRunning)
        XCTAssertEqual(menu.progressText, "Shortening with AI…")
        XCTAssertTrue(composer.isDraftingAIBody)
        XCTAssertFalse(composer.canSend, "the body is about to change")
        await menu.run(.expand)
        let requests = await fake.texts
        XCTAssertEqual(requests.count, 1)

        await fake.release()
        await pending.value
        XCTAssertFalse(menu.isRunning)
        XCTAssertFalse(composer.isDraftingAIBody)
        XCTAssertTrue(composer.canSend)
    }

    func testFailureLeavesTheBodyAndOffersNoUndo() async {
        let composer = newMessage(body: "Keep me")
        let menu = model(composer, FakeRewrites { _ in throw RemoteAIError(.openRouter, .requestFailed(status: 401, message: "")) })

        await menu.run(.makeFormal)
        XCTAssertEqual(menu.failure, AIProviderFailure.unauthorized.message(for: .openRouter))
        XCTAssertEqual(composer.bodyMarkdown, "Keep me")
        XCTAssertFalse(menu.showsUndo)

        let long = model(composer, FakeRewrites { _ in throw ComposeAIRewriteError.textTooLong(limit: 6_144) })
        await long.run(.proofread)
        XCTAssertEqual(long.failure, ComposeAIRewriteError.textTooLong(limit: 6_144).message)
        XCTAssertEqual(composer.bodyMarkdown, "Keep me")
    }

    /// The status row's lines are read to VoiceOver as they appear: focus stays in the message.
    func testProgressFailureAndNoticeLinesAreAnnounced() async {
        let composer = newMessage(body: "Keep me")
        let failing = model(composer, FakeRewrites { _ in throw RemoteAIError(.openRouter, .requestFailed(status: 401, message: "")) })
        var announced: [String] = []
        failing.announce = { announced.append($0) }
        await failing.run(.makeFormal)
        XCTAssertEqual(announced, ["Changing the tone with AI…", AIProviderFailure.unauthorized.message(for: .openRouter)])

        let unchanged = model(composer, FakeRewrites { $0 })
        announced = []
        unchanged.announce = { announced.append($0) }
        await unchanged.run(.proofread)
        XCTAssertEqual(announced, ["Proofreading with AI…", ComposeAIMenuModel.noChangeMessage])
    }

    func testAnEmptyOrUnchangedAnswerIsNoChange() async {
        let composer = newMessage(body: "Fine as it is.")
        let empty = model(composer, FakeRewrites { _ in "   " })
        await empty.run(.proofread)
        XCTAssertEqual(empty.notice, ComposeAIMenuModel.noChangeMessage)
        XCTAssertNil(empty.undo)

        let same = model(composer, FakeRewrites { $0 + "\n" })
        await same.run(.proofread)
        XCTAssertEqual(same.notice, ComposeAIMenuModel.noChangeMessage)
        XCTAssertEqual(composer.bodyMarkdown, "Fine as it is.")
        XCTAssertNil(same.undo, "no change, so no Undo row")
    }

    func testAForwardedMessageIsNeverSentAndStays() async {
        let quoted = "---------- Forwarded message ----------\nFrom: Maria <maria@x.example>\n\nSecret plans"
        let composer = newMessage(body: "fyi see below\n\n" + quoted)
        let fake = FakeRewrites { _ in "Please see the message below." }
        let menu = model(composer, fake)

        await menu.run(.makeFormal)

        let texts = await fake.texts
        XCTAssertEqual(texts, ["fyi see below"])
        XCTAssertEqual(composer.bodyMarkdown, "Please see the message below.\n\n" + quoted)
    }

    func testAReopenedReplysQuoteIsNeverSent() async {
        let composer = newMessage(body: "Thanks!\n\nOn Sep 26, Maria Chen wrote:\n> Secret plans")
        let fake = FakeRewrites { _ in "Thank you!" }
        let menu = model(composer, fake)

        await menu.run(.makeFriendlier)

        let texts = await fake.texts
        XCTAssertEqual(texts, ["Thanks!"])
        XCTAssertEqual(composer.bodyMarkdown, "Thank you!\n\nOn Sep 26, Maria Chen wrote:\n> Secret plans")
    }

    func testRewritesNeedTextYouWroteButAdjustCanStartFromNothing() async {
        let composer = newMessage(body: "\n\n---------- Forwarded message ----------\nFrom: M <m@x.example>")
        let fake = FakeRewrites { _ in "Sharing this with you." }
        let menu = model(composer, fake)
        XCTAssertFalse(menu.canRewrite)

        await menu.run(.proofread)
        XCTAssertEqual(menu.failure, ComposeAIMenuModel.needsTextMessage)
        let none = await fake.texts
        XCTAssertEqual(none, [])

        menu.instruction = "  Say I'm sharing this  "
        menu.submitInstruction()
        await fake.waitForRequest()
        while composer.isDraftingAIBody || menu.isRunning { await Task.yield() }
        let texts = await fake.texts
        let actions = await fake.actions
        XCTAssertEqual(texts, [""])
        XCTAssertEqual(actions, [.adjust(instruction: "Say I'm sharing this")])
        XCTAssertEqual(menu.instruction, "")
        XCTAssertTrue(composer.bodyMarkdown.hasPrefix("Sharing this with you.\n\n---------- Forwarded message ----------"))
    }

    func testStopDropsALateAnswerAndUnblocksSend() async {
        let composer = newMessage(body: "Mine")
        let fake = FakeRewrites(holds: true) { _ in "Not mine" }
        let menu = model(composer, fake)

        let pending = Task { await menu.run(.makeClearer) }
        await fake.waitForRequest()
        menu.stop()
        XCTAssertFalse(composer.isDraftingAIBody, "closing unblocks Send at once")
        await fake.release()
        await pending.value

        XCTAssertEqual(composer.bodyMarkdown, "Mine")
        XCTAssertNil(menu.failure)
        XCTAssertNil(menu.undo)
        XCTAssertFalse(menu.isRunning)
    }

    func testTypingWhileAIWritesDropsTheAnswer() async {
        let composer = newMessage(body: "Mine")
        let fake = FakeRewrites(holds: true) { _ in "Not mine" }
        let menu = model(composer, fake)

        let pending = Task { await menu.run(.makeClearer) }
        await fake.waitForRequest()
        composer.bodyMarkdown = "Mine, edited meanwhile"
        await fake.release()
        await pending.value

        XCTAssertEqual(composer.bodyMarkdown, "Mine, edited meanwhile")
        XCTAssertEqual(menu.failure, ComposeAIMenuModel.changedMessage)
    }

    // MARK: Draft reply

    func testDraftReplyShowsFirstForAnyReplyContextIncludingTheMacWindows() {
        // The Mac window's composer is prepared by `runtime.makeComposerReplyContext` +
        // `prepareReply(context:)`, which is what `reply(body:)` does here.
        let macReply = model(reply(body: ""), FakeRewrites { $0 }, drafts: FakeDrafts { _ in "x" })
        XCTAssertTrue(macReply.showsDraftReply)

        let fresh = model(newMessage(body: ""), FakeRewrites { $0 }, drafts: FakeDrafts { _ in "x" })
        XCTAssertFalse(fresh.showsDraftReply, "a new message has nothing to reply to")
        let noAI = model(reply(body: ""), FakeRewrites { $0 })
        XCTAssertFalse(noAI.showsDraftReply, "no draft service, no entry")
    }

    func testDraftReplyFillsOnlyTheBodyForTheRepliedToMessage() async throws {
        let replying = reply(body: "")
        replying.cc = "ops@northwind.example"
        replying.attachments = [DraftAttachment(id: "a1", filename: "agenda.pdf", mimeType: "application/pdf", data: Data([1]))]
        replying.bodyMarkdown = "My own words"
        try await replying.saveDraft()
        let draftID = replying.lastDraftID
        let context = replying.replyContext
        let drafts = FakeDrafts { _ in "Tuesday at 10 works." }
        let menu = model(replying, FakeRewrites { $0 }, drafts: drafts)

        await menu.runDraftReply()

        let requested = await drafts.requested
        XCTAssertEqual(requested, [MessageID("m1")])
        XCTAssertEqual(replying.bodyMarkdown, "Tuesday at 10 works.")
        XCTAssertEqual(replying.to, "maria@northwind.example")
        XCTAssertEqual(replying.cc, "ops@northwind.example")
        XCTAssertEqual(replying.attachments.map(\.id), ["a1"])
        XCTAssertEqual(replying.lastDraftID, draftID, "the saved draft keeps its identity")
        XCTAssertEqual(replying.replyContext, context)
        XCTAssertTrue(replying.hasUnsavedChanges)
        XCTAssertEqual(menu.undo?.message, ComposeAIMenuModel.draftUndoMessage)
    }

    func testDraftReplyAsksOnlyBeforeReplacingText() async {
        let replying = reply(body: "")
        let drafts = FakeDrafts { _ in "Tuesday works." }
        let menu = model(replying, FakeRewrites { $0 }, drafts: drafts)

        await menu.requestDraftReply()
        var requested = await drafts.requested
        XCTAssertEqual(requested.count, 1, "an empty reply is drafted without asking")
        XCTAssertFalse(menu.isConfirmingDraftReply)

        replying.bodyMarkdown = "My own words"
        await menu.requestDraftReply()
        requested = await drafts.requested
        XCTAssertEqual(requested.count, 1)
        XCTAssertTrue(menu.isConfirmingDraftReply, "Draft reply asks before replacing text")

        await menu.runDraftReply()  // what the alert's "Replace with AI Draft" calls
        XCTAssertEqual(replying.bodyMarkdown, "Tuesday works.")
        menu.undoLastChange()
        XCTAssertEqual(replying.bodyMarkdown, "My own words")
    }

    func testDraftReplyFailureLeavesTheBodyAndSaysWhy() async {
        let unavailable = model(reply(body: "Keep me"), FakeRewrites { $0 },
                                drafts: FakeDrafts { _ in throw ComposerAIDraftFailure(message: "Apple Intelligence is off.") })
        await unavailable.runDraftReply()
        XCTAssertEqual(unavailable.failure, "Apple Intelligence is off.")
        XCTAssertEqual(unavailable.composer.bodyMarkdown, "Keep me")
        XCTAssertNil(unavailable.undo)

        struct Other: Error {}
        let other = model(reply(body: ""), FakeRewrites { $0 }, drafts: FakeDrafts { _ in throw Other() })
        await other.runDraftReply()
        XCTAssertEqual(other.failure, "Reply draft unavailable. Try again.")
    }

    func testSaveAndSendWaitWhileDraftReplyWrites() async {
        let replying = reply(body: "")
        replying.subject = "Re: Planning"
        let drafts = FakeDrafts(holds: true) { _ in "Gated reply" }
        let menu = model(replying, FakeRewrites { $0 }, drafts: drafts)

        let pending = Task { await menu.runDraftReply() }
        await drafts.waitForRequest()
        XCTAssertEqual(menu.progressText, ComposeAIMenuModel.draftProgress)
        XCTAssertTrue(replying.isDraftingAIBody)
        XCTAssertFalse(replying.canSend)
        XCTAssertFalse(replying.canSaveDraft)
        await menu.runDraftReply()
        let requested = await drafts.requested
        XCTAssertEqual(requested.count, 1, "a second Draft reply is refused while one writes")

        await drafts.release()
        await pending.value
        XCTAssertFalse(replying.isDraftingAIBody)
        XCTAssertTrue(replying.canSend)
    }

    func testDraftReplyIsDroppedWhenTheReplyChangesOrTheComposerCloses() async {
        let replying = reply(body: "")
        let drafts = FakeDrafts(holds: true) { _ in "Late reply" }
        let menu = model(replying, FakeRewrites { $0 }, drafts: drafts)

        let movedOn = Task { await menu.runDraftReply() }
        await drafts.waitForRequest()
        replying.prepareReply(context: ComposerReplyContext(
            sourceThreadID: ThreadID("t1"), sourceMessageID: MessageID("m2"), rfcMessageID: "<m2@x>",
            references: [], recipient: "lee@northwind.example", subject: "Planning",
            senderName: "Lee", dateLabel: "Sep 27", quotedBody: "Other"
        ))
        await drafts.release()
        await movedOn.value
        XCTAssertEqual(replying.bodyMarkdown, "")
        XCTAssertEqual(menu.failure, ComposeAIMenuModel.draftChangedMessage)

        let closingDrafts = FakeDrafts(holds: true) { _ in "Late" }
        let closing = model(reply(body: "Mine"), FakeRewrites { $0 }, drafts: closingDrafts)
        let closed = Task { await closing.runDraftReply() }
        await closingDrafts.waitForRequest()
        closing.stop()
        XCTAssertFalse(closing.composer.isDraftingAIBody, "closing unblocks Save and Send at once")
        await closingDrafts.release()
        await closed.value
        XCTAssertEqual(closing.composer.bodyMarkdown, "Mine")
        XCTAssertNil(closing.undo)
        XCTAssertNil(closing.failure)
    }

    func testCancellingADraftReplyDropsTheLateAnswerAndFreesSend() async {
        let replying = reply(body: "")
        let drafts = FakeDrafts(holds: true) { _ in "Late reply" }
        let menu = model(replying, FakeRewrites { $0 }, drafts: drafts)
        let running = Task { await menu.runDraftReply() }
        await drafts.waitForRequest()
        XCTAssertTrue(replying.isDraftingAIBody)
        menu.cancelDraftReply()
        XCTAssertFalse(replying.isDraftingAIBody, "Send is free at once")
        XCTAssertNil(menu.progressText)
        await drafts.release()
        await running.value
        XCTAssertEqual(replying.bodyMarkdown, "")
        XCTAssertNil(menu.failure)
    }

    func testUndoingADraftReplyOnASavedDraftLeavesItSaved() async throws {
        let replying = reply(body: "My own words")
        replying.subject = "Re: Planning"
        try await replying.saveDraft()
        XCTAssertFalse(replying.hasUnsavedChanges)
        let menu = model(replying, FakeRewrites { $0 }, drafts: FakeDrafts { _ in "AI words" })

        await menu.runDraftReply()
        XCTAssertTrue(replying.hasUnsavedChanges)
        menu.undoLastChange()

        XCTAssertEqual(replying.bodyMarkdown, "My own words")
        XCTAssertFalse(replying.hasUnsavedChanges, "the draft is back to what was saved")
        XCTAssertNotNil(replying.lastDraftID)
    }

    /// The Mac window's path end to end, short of the runtime: `ComposeAIServices.draftReplyBody`
    /// over the reader's `ThreadAIAssistantViewModel`, as `PlainpostAppRuntime.makeComposeAIServices()`
    /// wires it, with an assistant that answers one fixed reply.
    func testTheMacWindowDraftsAReplyThroughTheReadersAssistant() async {
        let assistant = ThreadAIAssistantViewModel(assistant: FixedReplyAssistant(body: "Hi Alice,\n\nTuesday works for me.\n\nBest,"))
        let composer = ComposerViewModel.preview()
        composer.prepareReply(context: ComposerReplyContext(
            sourceThreadID: ThreadID("thr_alice_1"), sourceMessageID: MessageID("msg_alice_1"), rfcMessageID: nil,
            references: [], recipient: "alice@example.com", subject: "Availability",
            senderName: "Alice", dateLabel: "", quotedBody: "Are you free Tuesday?"
        ))
        let menu = ComposeAIMenuModel(composer: composer, services: ComposeAIServices(
            status: { .available(runsLocally: true, providerName: "Deterministic Local") },
            rewrite: { _, _ in throw AIProviderError.unavailable },
            translationLanguages: { [] },
            draftReply: { messageID in try await ComposeAIServices.draftReplyBody(from: assistant, for: messageID) }
        ))
        menu.refresh()
        XCTAssertTrue(menu.showsDraftReply)

        await menu.requestDraftReply()

        XCTAssertNil(menu.failure)
        XCTAssertEqual(composer.bodyMarkdown, "Hi Alice,\n\nTuesday works for me.\n\nBest,")
        XCTAssertTrue(menu.showsUndo)
        XCTAssertFalse(composer.isDraftingAIBody)
    }

    // MARK: Mac selection

    func testASelectionChangesOnlyTheSelectionAndKeepsItsSpacing() async {
        let composer = newMessage(body: "Hello team.\n\nsee you tuesday\n\nBest, Emily")
        let selection = FakeSelection(composer: composer, range: NSRange(location: 12, length: 17))
        let fake = FakeRewrites { _ in "See you Tuesday." }
        let menu = model(composer, fake)
        menu.textSelection = selection

        await menu.run(.proofread)

        let texts = await fake.texts
        XCTAssertEqual(texts, ["\nsee you tuesday\n"])
        XCTAssertEqual(composer.bodyMarkdown, "Hello team.\n\nSee you Tuesday.\n\nBest, Emily")
        menu.undoLastChange()
        XCTAssertEqual(composer.bodyMarkdown, "Hello team.\n\nsee you tuesday\n\nBest, Emily")
    }

    func testASelectionInsideQuotedMailIsRefused() async {
        let composer = newMessage(body: "Thanks!\n\nOn Sep 26, Maria Chen wrote:\n> Secret plans")
        let selection = FakeSelection(composer: composer, range: NSRange(location: 39, length: 14))
        let fake = FakeRewrites { _ in "x" }
        let menu = model(composer, fake)
        menu.textSelection = selection

        await menu.run(.proofread)

        let texts = await fake.texts
        XCTAssertEqual(texts, [])
        XCTAssertEqual(menu.failure, ComposeAIMenuModel.quotedSelectionMessage)
    }

    func testASelectionThatMovedIsNotReplaced() async {
        let composer = newMessage(body: "Hello team, see you")
        let selection = FakeSelection(composer: composer, range: NSRange(location: 6, length: 4))
        let fake = FakeRewrites(holds: true) { _ in "everyone" }
        let menu = model(composer, fake)
        menu.textSelection = selection

        let pending = Task { await menu.run(.makeFormal) }
        await fake.waitForRequest()
        selection.range = NSRange(location: 0, length: 5)
        await fake.release()
        await pending.value

        XCTAssertEqual(composer.bodyMarkdown, "Hello team, see you")
        XCTAssertEqual(menu.failure, ComposeAIMenuModel.changedMessage)
    }

    func testASelectionThatGrewIsNotReplaced() async {
        let composer = newMessage(body: "Hello team, see you")
        let selection = FakeSelection(composer: composer, range: NSRange(location: 6, length: 4))
        let fake = FakeRewrites(holds: true) { _ in "everyone" }
        let menu = model(composer, fake)
        menu.textSelection = selection

        let pending = Task { await menu.run(.makeFormal) }
        await fake.waitForRequest()
        selection.range = NSRange(location: 0, length: 19)  // now a superset of the one that was read
        await fake.release()
        await pending.value

        XCTAssertEqual(composer.bodyMarkdown, "Hello team, see you")
        XCTAssertEqual(menu.failure, ComposeAIMenuModel.changedMessage)
        XCTAssertNil(menu.undo)
        XCTAssertFalse(composer.isDraftingAIBody)
    }

    func testASelectionReachingIntoQuotedMailIsCutBackToWhatYouWrote() async {
        let authored = "Hello team.\n\nsee you tuesday\n\n"
        let quote = "On Sep 26, Maria Chen wrote:\n> Secret plans"
        let composer = newMessage(body: authored + quote)
        let start = ("Hello team.\n\n" as NSString).length
        let length = ((authored + quote) as NSString).length - start
        let selection = FakeSelection(composer: composer, range: NSRange(location: start, length: length))
        let fake = FakeRewrites { _ in "See you Tuesday." }
        let menu = model(composer, fake)
        menu.textSelection = selection

        await menu.run(.proofread)

        let texts = await fake.texts
        XCTAssertEqual(texts, ["see you tuesday\n\n"], "the quote never travels, though it was selected")
        XCTAssertEqual(composer.bodyMarkdown, "Hello team.\n\nSee you Tuesday.\n\n" + quote)
        XCTAssertNil(menu.failure)
        menu.undoLastChange()
        XCTAssertEqual(composer.bodyMarkdown, authored + quote)
    }

    func testASelectionWithNothingYouWroteBeforeTheQuoteIsRefused() async {
        let body = "Thanks!\n\nOn Sep 26, Maria Chen wrote:\n> Secret plans"
        let composer = newMessage(body: body)
        // Only the blank lines above the quote, then all of the quote.
        let selection = FakeSelection(composer: composer, range: NSRange(location: 7, length: (body as NSString).length - 7))
        let fake = FakeRewrites { _ in "x" }
        let menu = model(composer, fake)
        menu.textSelection = selection

        await menu.run(.shorten)

        let texts = await fake.texts
        XCTAssertEqual(texts, [])
        XCTAssertEqual(menu.failure, ComposeAIMenuModel.quotedSelectionMessage)
        XCTAssertEqual(composer.bodyMarkdown, body)
        XCTAssertFalse(composer.isDraftingAIBody)
    }

    // MARK: Nothing usable comes back

    func testNoResultAndAnUnsupportedLanguageAreReadableFailuresThatLeaveTheBody() async {
        let composer = newMessage(body: "Keep me")
        let noResult = model(composer, FakeRewrites { _ in throw ComposeAIRewriteError.noResult })
        await noResult.run(.proofread)
        XCTAssertEqual(noResult.failure, "AI didn't return any text. Your text is unchanged.")
        XCTAssertNil(noResult.undo)
        XCTAssertFalse(noResult.showsUndo)
        XCTAssertEqual(composer.bodyMarkdown, "Keep me")
        XCTAssertFalse(composer.isDraftingAIBody)

        let language = model(composer, FakeRewrites { _ in throw ComposeAIRewriteError.invalidLanguage })
        await language.run(.translate(languageCode: "zz"))
        XCTAssertEqual(language.failure, "AI can't translate into that language.")
        XCTAssertNil(language.undo)
        XCTAssertEqual(composer.bodyMarkdown, "Keep me")
    }

    func testAnEmptyAnswerNeverReplacesTheBodyOrLeavesUndo() async {
        let quote = "On Sep 26, Maria Chen wrote:\n> Secret plans"
        let composer = newMessage(body: "Keep me\n\n" + quote)
        let menu = model(composer, FakeRewrites { _ in " \n " })

        await menu.run(.shorten)

        XCTAssertEqual(composer.bodyMarkdown, "Keep me\n\n" + quote)
        XCTAssertNil(menu.undo)
        XCTAssertFalse(menu.showsUndo)
        XCTAssertEqual(menu.notice, ComposeAIMenuModel.noChangeMessage)
    }

    // MARK: Visibility and footer

    func testTheMenuHidesWhenAIIsUnavailableAndSaysWhereTextGoes() {
        let hidden = model(newMessage(body: "x"), FakeRewrites { $0 }, status: .hidden)
        XCTAssertFalse(hidden.isVisible)
        XCTAssertNil(hidden.footer)

        XCTAssertEqual(ComposeAIMenuModel.footer(for: .available(runsLocally: true, providerName: "Apple Foundation Models"), device: "iPhone"), "On this iPhone")
        XCTAssertEqual(ComposeAIMenuModel.footer(for: .available(runsLocally: false, providerName: "OpenRouter"), device: "Mac"), "Sent to OpenRouter")
        XCTAssertNil(ComposeAIMenuModel.footer(for: .hidden, device: "Mac"))

        let shown = model(newMessage(body: "x"), FakeRewrites { $0 })
        XCTAssertTrue(shown.isVisible)
        XCTAssertEqual(shown.translationLanguages.map(\.id), ["de"])
    }
}

/// Answers each rewrite with `answer(text)`, optionally holding it until `release()`.
private actor FakeRewrites {
    private(set) var texts: [String] = []
    private(set) var actions: [ComposeAIAction] = []
    private let holds: Bool
    private let answer: @Sendable (String) throws -> String
    private var gate: CheckedContinuation<Void, Never>?

    init(holds: Bool = false, answer: @escaping @Sendable (String) throws -> String) {
        self.holds = holds
        self.answer = answer
    }

    func rewrite(_ text: String, _ action: ComposeAIAction) async throws -> String {
        texts.append(text)
        actions.append(action)
        if holds { await withCheckedContinuation { gate = $0 } }
        return try answer(text)
    }

    func waitForRequest() async {
        while texts.isEmpty || (holds && gate == nil) { await Task.yield() }
    }

    func release() {
        gate?.resume()
        gate = nil
    }
}

/// Answers each Draft reply with `answer(messageID)`, optionally holding it until `release()`.
private actor FakeDrafts {
    private(set) var requested: [MessageID] = []
    private let holds: Bool
    private let answer: @Sendable (MessageID) throws -> String
    private var gate: CheckedContinuation<Void, Never>?

    init(holds: Bool = false, answer: @escaping @Sendable (MessageID) throws -> String) {
        self.holds = holds
        self.answer = answer
    }

    func draft(_ messageID: MessageID) async throws -> String {
        requested.append(messageID)
        if holds { await withCheckedContinuation { gate = $0 } }
        return try answer(messageID)
    }

    func waitForRequest() async {
        while requested.isEmpty || (holds && gate == nil) { await Task.yield() }
    }

    func release() {
        gate?.resume()
        gate = nil
    }
}

/// Stands in for the Mac editor: holds its text and selection, and sets the composer's body
/// on a replacement, as the editor's text change does.
@MainActor
private final class FakeSelection: ComposeAITextSelecting {
    let composer: ComposerViewModel
    var source: String
    var range: NSRange

    init(composer: ComposerViewModel, range: NSRange) {
        self.composer = composer
        self.source = composer.bodyMarkdown
        self.range = range
    }

    func selectedText() -> MarkdownEditorSelection? {
        MarkdownEditorFormatting.selection(in: source, range: range)
    }

    func replaceSelection(_ original: MarkdownEditorSelection, subrange: NSRange, with replacement: String) -> Bool {
        // As the real editor: its text and selection must be exactly what was read.
        guard original.source == source, original.range == range,
              NSIntersectionRange(subrange, original.range) == subrange,
              let part = MarkdownEditorFormatting.selection(in: source, range: subrange) else { return false }
        let result = MarkdownEditorFormatting.replacing(part, with: replacement)
        source = result.markdown
        range = result.selection
        composer.bodyMarkdown = MarkdownEmailRenderer.canonicalize(source)
        return true
    }
}

/// A reader assistant that drafts one fixed reply and does nothing else.
private struct FixedReplyAssistant: ThreadAIAssistantHandling {
    let body: String

    func summarize(messageID: MessageID) async throws -> ThreadAIAssistantSummaryResult {
        throw PlainpostError.validationFailed("No summaries here.")
    }

    func draftReply(messageID: MessageID, tone: DraftTone, instructions: String) async throws -> Draft {
        Draft(
            id: DraftID("drf_fixed"), accountID: AccountID("acct"), from: EmailAddress("me@example.com"),
            to: [EmailAddress("alice@example.com")], cc: [], bcc: [], subject: "Re: Availability", bodyPlain: body,
            createdBy: "test", aiGenerated: true, sourceThreadID: ThreadID("thr_alice_1"))
    }
}
