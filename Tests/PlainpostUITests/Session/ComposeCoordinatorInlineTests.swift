import XCTest
import PlainpostCore
@testable import PlainpostUI

/// `.inlineReplies`, the Mac's policy: replies open in the thread under the message they
/// answer; New Message, Send Again and restores open windows; leaving a thread sets its reply
/// aside for Continue Draft; ⌥⌘↩ moves the reply into a window on the same draft.
@MainActor
final class ComposeCoordinatorInlineTests: XCTestCase {
    private func message(_ id: String, thread: String = "t1") -> ThreadMessageModel {
        ThreadMessageModel(
            id: id, sender: "maria@northwind.example", senderDisplayName: "Maria Chen", replyTo: nil,
            dateLabel: "Sep 26", body: .plainText("Hello"), sourceThreadID: ThreadID(thread), rfcMessageID: "<\(id)@x>",
            inReplyTo: nil, references: [], attachments: []
        )
    }

    private func thread(_ id: String, messages: [String]) -> ThreadDetailModel {
        ThreadDetailModel(subject: "Planning \(id)", participants: [], summaryStatus: "", actionItems: [],
                          availableActions: [], messages: messages.map { message($0, thread: id) })
    }

    private final class Reader {
        var thread: ThreadDetailModel?
    }

    private func make(_ reader: Reader, session: FanOutDraftSession = FanOutDraftSession()) -> ComposeCoordinator {
        make(reader, composer: ComposerViewModel(composer: session))
    }

    private func make(_ reader: Reader, composer: ComposerViewModel) -> ComposeCoordinator {
        composer.enableAutosave(delay: .seconds(60))
        return ComposeCoordinator(composer: composer, undoSend: .preview(state: .sent), policy: .inlineReplies,
                                  thread: { reader.thread })
    }

    func testRepliesOpenInlineUnderTheMessageTheyAnswer() async {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1", "m2"])
        let coordinator = make(reader)
        for request in [ComposeRequest.reply(messageID: "m1"), .replyAll(messageID: "m1"), .forward(messageID: "m1"),
                        .aiDraftReply(messageID: "m1", bodyMarkdown: "Hi", recipient: "maria@northwind.example")] {
            let presentation = await coordinator.request(request)
            XCTAssertEqual(presentation, .embedded, "\(request)")
            XCTAssertEqual(coordinator.inlineAnchorMessageID, "m1")
            XCTAssertEqual(coordinator.inlineThreadKey, "t1")
        }
        // Closed, so the AI reply isn't parked for this conversation's next reply to go on with.
        coordinator.isPresented = false
        let reply = await coordinator.request(.reply(messageID: "m2"))
        XCTAssertEqual(reply, .embedded)
        XCTAssertEqual(coordinator.inlineAnchorMessageID, "m2")
    }

    private func groupThread() -> ThreadDetailModel {
        let message = ThreadMessageModel(
            id: "m1", sender: "maria@northwind.example", senderDisplayName: "Maria Chen", replyTo: nil,
            dateLabel: "Sep 26", body: .plainText("Hello"), sourceThreadID: ThreadID("t1"), rfcMessageID: "<m1@x>",
            inReplyTo: nil, references: [], attachments: [], to: ["me@x.example", "li@northwind.example"], cc: []
        )
        return ThreadDetailModel(subject: "Planning", participants: [], summaryStatus: "", actionItems: [],
                                 availableActions: [], messages: [message])
    }

    /// The Mac's inline reply has the card's ↩ ▾: Reply All changes who it goes to in place and
    /// keeps what's written; Forward takes the text into a forward and nothing is set aside.
    func testInlineReplySwitchesReplyAllAndForwardInPlace() async {
        let reader = Reader()
        reader.thread = groupThread()
        let coordinator = make(reader)
        _ = await coordinator.request(.reply(messageID: "m1"))
        XCTAssertEqual(coordinator.cardReply, .init(messageID: "m1", mode: .reply))
        coordinator.composer.bodyMarkdown = "Thursday works."

        await coordinator.switchCard(to: .replyAll)
        XCTAssertEqual(coordinator.cardReply?.mode, .replyAll)
        XCTAssertTrue(coordinator.composer.cc.contains("li@northwind.example"), coordinator.composer.cc)
        XCTAssertEqual(coordinator.composer.bodyMarkdown, "Thursday works.")

        await coordinator.switchCard(to: .forward)
        XCTAssertEqual(coordinator.cardReply?.mode, .forward)
        XCTAssertTrue(coordinator.isPresented)
        let forward = coordinator.composer.bodyMarkdown
        XCTAssertTrue(forward.hasPrefix("Thursday works."), forward)
        XCTAssertTrue(forward.contains(MailQuoteParts.forwardMarker), "the forwarded header survives: \(forward)")
        XCTAssertTrue(forward.contains("From: Maria Chen <maria@northwind.example>"), forward)
        XCTAssertTrue(forward.hasSuffix("Hello"), "the original survives: \(forward)")
        XCTAssertNil(coordinator.parkedDrafts["t1"], "the reply left behind isn't offered as Continue Draft")

        coordinator.composer.bodyMarkdown = forward.replacingOccurrences(of: "Thursday works.", with: "Friday, then.")
        await coordinator.switchCard(to: .reply)
        XCTAssertEqual(coordinator.cardReply?.mode, .reply)
        XCTAssertEqual(coordinator.composer.bodyMarkdown, "Friday, then.", "back to a reply carries no forward block")
    }

    /// Reply All while the reply to one is open answers everyone, keeping the text, instead of
    /// reopening the reply to one.
    func testReplyAllWhileAReplyIsOpenSwitchesItsRecipients() async {
        let reader = Reader()
        reader.thread = groupThread()
        let coordinator = make(reader)
        _ = await coordinator.request(.reply(messageID: "m1"))
        coordinator.composer.bodyMarkdown = "Thursday works."
        XCTAssertEqual(coordinator.composer.cc, "")

        let presentation = await coordinator.request(.replyAll(messageID: "m1"))
        XCTAssertEqual(presentation, .embedded)
        XCTAssertEqual(coordinator.cardReply?.mode, .replyAll)
        XCTAssertTrue(coordinator.composer.cc.contains("li@northwind.example"), coordinator.composer.cc)
        XCTAssertTrue(coordinator.composer.bodyMarkdown.hasPrefix("Thursday works."), coordinator.composer.bodyMarkdown)
    }

    /// Reply All on a reply that goes on adds everyone it answers to whoever the user already
    /// put on it, instead of overwriting them.
    func testReplyAllOnAnOpenReplyKeepsRecipientsTheUserAdded() async {
        let reader = Reader()
        reader.thread = groupThread()
        let coordinator = make(reader)
        _ = await coordinator.request(.reply(messageID: "m1"))
        coordinator.composer.to = "maria@northwind.example, Sam Park <sam@x.example>"
        coordinator.composer.cc = "boss@x.example"

        _ = await coordinator.request(.replyAll(messageID: "m1"))
        XCTAssertEqual(coordinator.cardReply?.mode, .replyAll)
        XCTAssertEqual(coordinator.composer.to, "maria@northwind.example, Sam Park <sam@x.example>")
        XCTAssertTrue(coordinator.composer.cc.hasPrefix("boss@x.example, "), coordinator.composer.cc)
        XCTAssertTrue(coordinator.composer.cc.contains("li@northwind.example"), coordinator.composer.cc)
        XCTAssertEqual(coordinator.composer.replyContext?.repliesToAll, true, "the mode goes with the draft")
    }

    /// The mode is recorded with the reply, not guessed from Cc: a Reply All with nobody on Cc
    /// is still Reply All, and it survives the snapshot a parked or popped-out reply keeps.
    func testTheReplyModeIsRecordedWithTheReply() throws {
        let composer = ComposerViewModel(composer: FanOutDraftSession())
        let context = ComposerReplyContext(
            sourceThreadID: ThreadID("t1"), sourceMessageID: MessageID("m1"), rfcMessageID: "<m1@x>", references: [],
            recipient: "maria@northwind.example, li@northwind.example", subject: "Planning", senderName: "Maria",
            dateLabel: "Sep 26", quotedBody: "Hello", cc: []
        )
        composer.prepareReplyAll(context: context)
        XCTAssertEqual(composer.replyContext?.repliesToAll, true)
        let decoded = try JSONDecoder().decode(ComposerRestoreSnapshot.self,
                                               from: JSONEncoder().encode(composer.restorationSnapshot))
        XCTAssertEqual(decoded.replyContext?.repliesToAll, true)
        composer.prepareReply(context: context)
        XCTAssertEqual(composer.replyContext?.repliesToAll, false)
        XCTAssertEqual(ComposeCoordinator.mergingRecipients("A <a@x>, b@x", adding: ["B@x", "c@x"], except: "c@x"), "A <a@x>, b@x")
    }

    /// ↩ ▾'s rule on both apps: the current mode isn't offered, and nothing switches while the
    /// composer works or its send is scheduled.
    func testReplyModeMenuFollowsOneRuleOnBothApps() async {
        XCTAssertFalse(ComposeCoordinator.ReplyMode.isChoosable(.reply, current: .reply))
        XCTAssertTrue(ComposeCoordinator.ReplyMode.isChoosable(.forward, current: .reply))
        let reader = Reader()
        reader.thread = groupThread()
        let coordinator = make(reader)
        _ = await coordinator.request(.reply(messageID: "m1"))
        XCTAssertTrue(coordinator.switchesReplyMode)
        coordinator.composer.isWorking = true
        XCTAssertFalse(coordinator.switchesReplyMode)
        await coordinator.switchCard(to: .replyAll)
        XCTAssertEqual(coordinator.cardReply?.mode, .reply, "no switch while compose works")
        coordinator.composer.isWorking = false
        coordinator.composer.isSendScheduled = true
        XCTAssertFalse(coordinator.switchesReplyMode)
        coordinator.composer.isSendScheduled = false
        await coordinator.switchCard(to: .replyAll)
        XCTAssertEqual(coordinator.cardReply?.mode, .replyAll)
    }

    /// The one ↩ ▾ both apps render (`ReplyModeMenu`): nothing without an open reply; then its
    /// mode, Reply All only when the answered message has others to answer, off while compose
    /// works, and choosing a mode switches the reply.
    func testReplyModeControlsAreTheOpenReplysOnBothApps() async {
        let reader = Reader()
        reader.thread = groupThread()
        let coordinator = make(reader)
        XCTAssertNil(coordinator.replyModeControls(offersReplyAll: { _ in true }))

        _ = await coordinator.request(.reply(messageID: "m1"))
        var asked: [String] = []
        let controls = coordinator.replyModeControls(offersReplyAll: { asked.append($0); return true })
        XCTAssertEqual(asked, ["m1"], "asked about the message the reply answers")
        XCTAssertEqual(controls?.mode, .reply)
        XCTAssertEqual(controls?.modes, [.reply, .replyAll, .forward])
        XCTAssertEqual(controls?.isEnabled, true)
        XCTAssertEqual(coordinator.replyModeControls(offersReplyAll: { _ in false })?.modes, [.reply, .forward])
        coordinator.composer.isWorking = true
        XCTAssertEqual(coordinator.replyModeControls(offersReplyAll: { _ in true })?.isEnabled, false)
        coordinator.composer.isWorking = false

        controls?.switchMode(.replyAll)
        for _ in 0..<50 where coordinator.cardReply?.mode != .replyAll { await Task.yield() }
        XCTAssertEqual(coordinator.cardReply?.mode, .replyAll)
        XCTAssertEqual(coordinator.replyModeControls(offersReplyAll: { _ in true })?.mode, .replyAll)
        XCTAssertTrue(coordinator.composer.cc.contains("li@northwind.example"), coordinator.composer.cc)
    }

    /// Auto Draft's place, decided once for both apps (the Mac's inline slot and the iPhone's
    /// card): under the last message only, and not while a reply is open or set aside there.
    func testAutoDraftPlacementIsTheLastMessageWithNoReplyOpenOrParked() async {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1", "m2"])
        let coordinator = make(reader)
        let t1 = thread("t1", messages: ["m1", "m2"])
        var placement = coordinator.autoDraftPlacement(in: t1)
        XCTAssertEqual(placement.lastMessageID, "m2")
        XCTAssertTrue(placement.showsCard(draftMessageID: "m2"))
        XCTAssertFalse(placement.showsCard(draftMessageID: "m1"), "an older message's draft isn't shown")
        XCTAssertFalse(placement.showsCard(draftMessageID: nil), "no draft, no card")

        _ = await coordinator.request(.reply(messageID: "m2"))
        XCTAssertFalse(coordinator.autoDraftPlacement(in: t1).showsCard(draftMessageID: "m2"), "a reply is open")

        coordinator.composer.bodyMarkdown = "Half a reply"
        reader.thread = thread("t2", messages: ["n1"])
        await coordinator.readerShowsThread("t2")
        XCTAssertNotNil(coordinator.parkedDrafts["t1"])
        placement = coordinator.autoDraftPlacement(in: t1)
        XCTAssertFalse(placement.composerOpen)
        XCTAssertTrue(placement.hasParkedDraft)
        XCTAssertFalse(placement.showsCard(draftMessageID: "m2"), "a reply is set aside there")
        XCTAssertTrue(coordinator.autoDraftPlacement(in: thread("t2", messages: ["n1"])).showsCard(draftMessageID: "n1"))
    }

    func testReplyModesOfferReplyAllOnlyWithOthersToAnswer() {
        XCTAssertEqual(ComposeCoordinator.ReplyMode.offered(offersReplyAll: true), [.reply, .replyAll, .forward])
        XCTAssertEqual(ComposeCoordinator.ReplyMode.offered(offersReplyAll: false), [.reply, .forward])
        XCTAssertEqual(ComposeCoordinator.ReplyMode.replyAll.title, "Reply All")
    }

    func testNewMessageSendAgainAndRestoreOpenWindows() async {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1"])
        let coordinator = make(reader)
        let new = await coordinator.request(.new)
        XCTAssertEqual(new, .window(.newMessage))
        let again = await coordinator.request(.sendAgain(messageID: "m1"))
        XCTAssertEqual(again, .window(.sendAgain(sourceMessageID: "m1")))
        let snapshot = ComposerRestoreSnapshot.preview()
        let restore = await coordinator.request(.restore(snapshot))
        XCTAssertEqual(restore, .window(.restore(snapshot)))
        XCTAssertFalse(coordinator.isPresented, "a window has its own composer; the inline one stays closed")
        XCTAssertNil(coordinator.inlineAnchorMessageID)
    }

    func testPopOutKeepsTheDraftIDSoNothingIsDuplicated() async throws {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1"])
        let session = FanOutDraftSession()
        let coordinator = make(reader, session: session)
        _ = await coordinator.request(.reply(messageID: "m1"))
        coordinator.composer.bodyMarkdown = "Thanks, see you then."

        let request = await coordinator.popOutInlineDraft()
        guard case let .restore(snapshot)? = request else { return XCTFail("expected a restore window") }
        XCTAssertEqual(session.storedIDs, ["drf_1"], "saved once, before the window takes it")
        XCTAssertEqual(snapshot.draftID, "drf_1")
        XCTAssertEqual(snapshot.bodyMarkdown, "Thanks, see you then.")
        XCTAssertFalse(coordinator.isPresented)

        // The window's own composer restores the same draft and saves into it.
        let window = ComposerViewModel(composer: session)
        window.restore(from: snapshot)
        window.bodyMarkdown = "Thanks, see you then. Bringing the slides."
        try await window.saveDraft()
        XCTAssertEqual(session.storedIDs, ["drf_1"])
        XCTAssertEqual(session.stored("drf_1")?.bodyMarkdown?.hasPrefix("Thanks, see you then. Bringing the slides."), true)
    }

    func testLeavingTheThreadParksTheReplyAndContinueDraftBringsItBack() async {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1"])
        let session = FanOutDraftSession()
        let coordinator = make(reader, session: session)
        _ = await coordinator.request(.reply(messageID: "m1"))
        coordinator.composer.bodyMarkdown = "Half a reply"

        reader.thread = thread("t2", messages: ["n1"])
        await coordinator.readerShowsThread("t2")
        XCTAssertFalse(coordinator.isPresented)
        XCTAssertEqual(coordinator.parkedDrafts["t1"]?.anchorMessageID, "m1")
        XCTAssertEqual(session.storedIDs, ["drf_1"], "saved as it was set aside")

        reader.thread = thread("t1", messages: ["m1"])
        let continued = await coordinator.continueParkedDraft(threadKey: "t1")
        XCTAssertTrue(continued)
        XCTAssertTrue(coordinator.isPresented)
        XCTAssertEqual(coordinator.inlineAnchorMessageID, "m1")
        XCTAssertEqual(coordinator.composer.bodyMarkdown, "Half a reply")
        XCTAssertEqual(coordinator.composer.lastDraftID, "drf_1")
        XCTAssertNil(coordinator.parkedDrafts["t1"])
    }

    func testAnUntouchedReplyIsntParked() async {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1"])
        let session = FanOutDraftSession()
        let coordinator = make(reader, session: session)
        _ = await coordinator.request(.reply(messageID: "m1"))
        await coordinator.readerShowsThread("t2")
        XCTAssertFalse(coordinator.isPresented)
        XCTAssertTrue(coordinator.parkedDrafts.isEmpty)
        XCTAssertTrue(session.storedIDs.isEmpty)
    }

    func testStayingInTheThreadKeepsTheReplyOpen() async {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1"])
        let coordinator = make(reader)
        _ = await coordinator.request(.reply(messageID: "m1"))
        await coordinator.readerShowsThread("t1")
        XCTAssertTrue(coordinator.isPresented)
    }

    func testTheInlinePolicyRoutesWindowRequests() {
        let snapshot = ComposerRestoreSnapshot.preview()
        XCTAssertNil(ComposerPresentationPolicy.inlineReplies.windowRequest(runtimeRequest: .reply(sourceMessageID: "m"), snapshot: snapshot))
        XCTAssertNil(ComposerPresentationPolicy.inlineReplies.windowRequest(
            runtimeRequest: .quickReply(sourceMessageID: "m", templateID: "t"), snapshot: snapshot))
        XCTAssertEqual(ComposerPresentationPolicy.inlineReplies.windowRequest(runtimeRequest: .newMessage, snapshot: snapshot), .newMessage)
        XCTAssertEqual(ComposerPresentationPolicy.inlineReplies.windowRequest(runtimeRequest: .restore(snapshot), snapshot: snapshot),
                       .restore(snapshot))
    }

    // MARK: Review fixes

    /// An autosave already writing when the reply pops out is waited for: the window gets the
    /// draft it made, and the inline composer never writes that draft again.
    func testPopOutWaitsForAnAutosaveAlreadyWriting() async throws {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1"])
        let saves = HeldSaves(holdFirst: true)
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler(), asyncComposer: saves)
        let coordinator = make(reader, composer: composer)
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "First words"
        let autosave = Task { await composer.autosaveNow() }
        await saves.waitUntilHeld()
        composer.bodyMarkdown = "First words, and more"

        let popping = Task { await coordinator.popOutInlineDraft() }
        for _ in 0..<20 { await Task.yield() }
        saves.release()
        await autosave.value
        let request = await popping.value
        guard case let .restore(snapshot)? = request else { return XCTFail("expected a restore window") }
        XCTAssertEqual(snapshot.draftID, "drf_1", "the draft the running save made")
        XCTAssertEqual(snapshot.bodyMarkdown.hasPrefix("First words, and more"), true)
        XCTAssertEqual(saves.ids, ["drf_1", "drf_1"], "the latest text saved onto the same draft")

        let count = saves.ids.count
        composer.saveOnDismiss()
        await composer.autosaveNow()
        for _ in 0..<20 { await Task.yield() }
        XCTAssertEqual(saves.ids.count, count, "the inline composer let the draft go")
        XCTAssertNil(composer.lastDraftID)
    }

    /// Leaving thread A while a new Reply in thread B comes in: A is parked with A's text, and
    /// B opens; neither closes nor swallows the other.
    func testSettingAsideAndANewReplyDontInterleave() async {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1"])
        let saves = HeldSaves(holdFirst: true)
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler(), asyncComposer: saves)
        composer.enableAutosave(delay: .seconds(60))
        let coordinator = make(reader, composer: composer)
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "Reply to A"

        reader.thread = thread("t2", messages: ["n1"])
        let leaving = Task { await coordinator.readerShowsThread("t2") }
        await saves.waitUntilHeld()
        let replying = Task { await coordinator.request(.reply(messageID: "n1")) }
        for _ in 0..<20 { await Task.yield() }
        saves.release()
        await leaving.value
        let presentation = await replying.value

        XCTAssertEqual(presentation, .embedded)
        XCTAssertTrue(coordinator.isPresented)
        XCTAssertEqual(coordinator.inlineThreadKey, "t2")
        XCTAssertEqual(coordinator.composer.replyContext?.sourceMessageID.rawValue, "n1")
        XCTAssertEqual(coordinator.parkedDrafts["t1"]?.snapshot.bodyMarkdown.hasPrefix("Reply to A"), true)
        XCTAssertFalse(coordinator.composer.bodyMarkdown.hasPrefix("Reply to A"), "B doesn't carry A's text")
    }

    /// A reply whose save failed when its thread was left stays parked, marked unsaved, even
    /// when a new reply opens in that thread; continuing it reopens it as unsaved.
    func testAParkedReplyWhoseSaveFailedIsKept() async {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1", "m2"])
        let saves = HeldSaves(holdFirst: false, failing: true)
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler(), asyncComposer: saves)
        composer.enableAutosave(delay: .seconds(60))
        let coordinator = make(reader, composer: composer)
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "Not saved anywhere"
        await coordinator.readerShowsThread("t2")
        XCTAssertEqual(coordinator.parkedDrafts["t1"]?.isSaved, false)

        // Replying in the same conversation goes on with it, still needing a save.
        _ = await coordinator.request(.reply(messageID: "m2"))
        XCTAssertNil(coordinator.parkedDrafts["t1"])
        XCTAssertTrue(composer.bodyMarkdown.hasPrefix("Not saved anywhere"))
        XCTAssertTrue(composer.hasUnsavedChanges, "it still needs saving")

        await coordinator.readerShowsThread("t2")
        XCTAssertEqual(coordinator.parkedDrafts["t1"]?.isSaved, false, "offered as Continue Draft or Discard, not dropped")
        coordinator.forgetParkedDraft(threadKey: "t1")
        XCTAssertNil(coordinator.parkedDrafts["t1"])
    }

    /// The reader showing no thread at all sets the reply aside rather than leaving it open
    /// with no view.
    func testNoThreadAtAllSetsTheReplyAside() async {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1"])
        let coordinator = make(reader)
        _ = await coordinator.request(.reply(messageID: "m1"))
        coordinator.composer.bodyMarkdown = "Reply"
        await coordinator.readerShowsThread(nil)
        XCTAssertFalse(coordinator.isPresented)
        XCTAssertNotNil(coordinator.parkedDrafts["t1"])
    }

    /// Opening from Drafts the draft an inline reply holds hands it to the window with what
    /// was written since; a parked copy of a draft another composer sent or deleted goes.
    func testOneDraftIsNeverInTwoComposers() async throws {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1"])
        let session = FanOutDraftSession()
        let coordinator = make(reader, session: session)
        _ = await coordinator.request(.reply(messageID: "m1"))
        coordinator.composer.bodyMarkdown = "Inline text"
        _ = await coordinator.composer.saveBeforeClosing()
        let saved = try XCTUnwrap(coordinator.composer.lastDraftID)
        coordinator.composer.bodyMarkdown = "Inline text, newer"

        let older = ComposerRestoreSnapshot(
            to: "maria@northwind.example", cc: "", bcc: "", subject: "Re: Planning t1", bodyMarkdown: "Inline text",
            presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true, draftID: saved)
        let presentation = await coordinator.request(.restore(older))
        guard case let .window(.restore(handed)) = presentation else { return XCTFail("expected a window") }
        XCTAssertEqual(handed.draftID, saved)
        XCTAssertTrue(handed.bodyMarkdown.hasPrefix("Inline text, newer"))
        XCTAssertFalse(coordinator.isPresented)
        XCTAssertNil(coordinator.composer.lastDraftID, "the inline composer let it go")

        _ = await coordinator.request(.reply(messageID: "m1"))
        coordinator.composer.bodyMarkdown = "Parked"
        await coordinator.readerShowsThread("t2")
        let parkedID = try XCTUnwrap(coordinator.parkedDrafts["t1"]?.snapshot.draftID)
        ComposeDraftEvents.postEnded(parkedID, by: nil)
        XCTAssertNil(coordinator.parkedDrafts["t1"], "sent or deleted elsewhere")
    }

    // MARK: Second review round

    #if os(macOS)
    /// Handing an inline reply to a window when its save fails: the window gets the newer
    /// text marked unsaved, so it autosaves and asks before closing.
    func testAHandOverWhoseSaveFailedReachesTheWindowUnsaved() async throws {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1"])
        let saves = HeldSaves(holdFirst: false)
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler(), asyncComposer: saves)
        let coordinator = make(reader, composer: composer)
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "Saved once"
        _ = await composer.saveBeforeClosing()
        let draftID = try XCTUnwrap(composer.lastDraftID)
        composer.bodyMarkdown = "Saved once, then more while offline"
        saves.failing = true

        let older = ComposerRestoreSnapshot(
            to: "maria@northwind.example", cc: "", bcc: "", subject: "Re: Planning t1", bodyMarkdown: "Saved once",
            presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true, draftID: draftID)
        guard case let .window(.restore(handed)) = await coordinator.request(.restore(older)) else {
            return XCTFail("expected a window")
        }
        XCTAssertEqual(handed.hasUnsavedEdits, true)
        let window = ComposerViewModel(composer: UnavailableComposerDraftHandler(), asyncComposer: saves)
        window.enableAutosave(delay: .seconds(60))
        window.restore(from: handed)
        window.markOpened()
        XCTAssertTrue(window.hasUnsavedChanges, "the window knows the text isn't saved")
        XCTAssertEqual(window.lastDraftID, draftID, "same draft, no copy")
        XCTAssertNotEqual(window.windowCloseDecision, .close, "closing saves or asks")
    }
    #endif

    /// A parked reply whose save failed, opened from Drafts, reaches the window unsaved too.
    func testAnUnsavedParkedReplyReachesTheWindowUnsaved() async throws {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1"])
        let saves = HeldSaves(holdFirst: false)
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler(), asyncComposer: saves)
        let coordinator = make(reader, composer: composer)
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "First"
        _ = await composer.saveBeforeClosing()
        let draftID = try XCTUnwrap(composer.lastDraftID)
        composer.bodyMarkdown = "First, and more"
        saves.failing = true
        await coordinator.readerShowsThread("t2")
        XCTAssertEqual(coordinator.parkedDrafts["t1"]?.isSaved, false)

        let fromDrafts = ComposerRestoreSnapshot(
            to: "", cc: "", bcc: "", subject: "Re: Planning t1", bodyMarkdown: "First",
            presentationMode: .newMessage, replyContext: nil, includesQuotedHistory: true, draftID: draftID)
        guard case let .window(.restore(handed)) = await coordinator.request(.restore(fromDrafts)) else {
            return XCTFail("expected a window")
        }
        XCTAssertEqual(handed.hasUnsavedEdits, true)
        XCTAssertTrue(handed.bodyMarkdown.hasPrefix("First, and more"))
        let window = ComposerViewModel(composer: UnavailableComposerDraftHandler(), asyncComposer: saves)
        window.restore(from: handed)
        XCTAssertTrue(window.hasUnsavedChanges)
    }

    /// Offline, leaving the thread and a new Reply arriving during that save cost one save
    /// attempt, not two back to back.
    func testASupersededSetAsideSavesOnce() async {
        let reader = Reader()
        reader.thread = thread("t1", messages: ["m1"])
        let saves = HeldSaves(holdFirst: true, failing: true)
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler(), asyncComposer: saves)
        composer.enableAutosave(delay: .seconds(60))
        let coordinator = make(reader, composer: composer)
        _ = await coordinator.request(.reply(messageID: "m1"))
        composer.bodyMarkdown = "Reply to A"

        reader.thread = thread("t2", messages: ["n1"])
        let leaving = Task { await coordinator.readerShowsThread("t2") }
        await saves.waitUntilHeld()
        let replying = Task { await coordinator.request(.reply(messageID: "n1")) }
        for _ in 0..<20 { await Task.yield() }
        saves.release()
        await leaving.value
        _ = await replying.value

        XCTAssertEqual(saves.attempts, 1, "one save attempt for one set-aside")
        XCTAssertEqual(coordinator.parkedDrafts["t1"]?.isSaved, false)
        XCTAssertEqual(coordinator.inlineThreadKey, "t2")
    }

    /// The same text that just failed isn't saved again straight away.
    func testAFailedSaveIsntRetriedRightAwayWithTheSameText() async {
        let saves = HeldSaves(holdFirst: false, failing: true)
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler(), asyncComposer: saves)
        composer.enableAutosave(delay: .seconds(60))
        composer.prepareNewMessage()
        composer.markOpened()
        composer.bodyMarkdown = "Offline"
        var clock = Date(timeIntervalSince1970: 1_000)
        composer.saveClock = { clock }
        await composer.autosaveNow(retryingRecentFailure: false)
        await composer.autosaveNow(retryingRecentFailure: false)
        XCTAssertEqual(saves.attempts, 1)
        composer.bodyMarkdown = "Offline, edited"
        await composer.autosaveNow(retryingRecentFailure: false)
        XCTAssertEqual(saves.attempts, 2, "new text tries again")
        clock = clock.addingTimeInterval(10)
        await composer.autosaveNow(retryingRecentFailure: false)
        XCTAssertEqual(saves.attempts, 3, "and after a moment, the same text too")
        _ = await composer.saveBeforeClosing()
        XCTAssertEqual(saves.attempts, 4, "a person's ✕ or Try Again retries at once")
    }

    /// Only a cleared selection makes a missing thread "no thread"; a reload whose snapshot
    /// briefly lacks it leaves the reply alone.
    func testATransientlyMissingThreadLeavesTheReplyOpen() {
        XCTAssertEqual(ComposeCoordinator.readerChange(threadKey: "t2", selectionCleared: false), .some("t2"))
        XCTAssertEqual(ComposeCoordinator.readerChange(threadKey: nil, selectionCleared: true), .some(nil))
        XCTAssertNil(ComposeCoordinator.readerChange(threadKey: nil, selectionCleared: false))
    }
}

/// A Node-style draft handler whose first save can wait for the test, and whose saves can fail.
private final class HeldSaves: AsyncComposerHandling, @unchecked Sendable {
    private let lock = NSLock()
    private let identity = ComposerDraftIdentity()
    private var holds: Bool
    private var held: CheckedContinuation<Void, Never>?
    private var isHeld = false
    private var saved: [String] = []
    private var tries = 0
    private var next = 0
    private var _failing: Bool

    init(holdFirst: Bool, failing: Bool = false) {
        holds = holdFirst
        _failing = failing
    }

    var failing: Bool {
        get { lock.withLock { _failing } }
        set { lock.withLock { _failing = newValue } }
    }

    var ids: [String] { lock.withLock { saved } }
    /// Every save asked for, failed ones included.
    var attempts: Int { lock.withLock { tries } }

    func waitUntilHeld() async {
        for _ in 0..<400 where !lock.withLock({ isHeld }) { try? await Task.sleep(for: .milliseconds(5)) }
    }

    func release() {
        let continuation = lock.withLock { () -> CheckedContinuation<Void, Never>? in
            holds = false
            let held = self.held
            self.held = nil
            return held
        }
        continuation?.resume()
    }

    func saveDraft(input: ComposerDraftInput) async throws -> Draft {
        lock.withLock { tries += 1 }
        let holdThis = lock.withLock { () -> Bool in
            let hold = holds
            holds = false
            return hold
        }
        if holdThis {
            await withCheckedContinuation { continuation in
                lock.withLock {
                    held = continuation
                    isHeld = true
                }
            }
        }
        if failing { throw PlainpostError.validationFailed("offline") }
        let id = identity.current(orCreate: { [self] in lock.withLock { next += 1; return DraftID("drf_\(next)") } })
        lock.withLock { saved.append(id.rawValue) }
        return try ComposerDraftBuilder.makeDraft(
            input: input, id: id, accountID: AccountID("acc_node"), from: EmailAddress("me@x.test"),
            actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser))
    }

    func beginNewDraftSession() { identity.reset() }
    func restoreDraftSession(draftID: String, revision: Int64?) { identity.restore(DraftID(draftID), revision: revision) }
    func discardDraft(draftID _: String) async throws { identity.reset() }
}
