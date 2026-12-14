import XCTest
import PlainpostAI
import PlainpostCore
@testable import PlainpostUI

@MainActor
final class ComposeCoordinatorTests: XCTestCase {
    private func message(id: String = "m1", from: String = "maria@northwind.example") -> ThreadMessageModel {
        ThreadMessageModel(
            id: id, sender: from, senderDisplayName: "Maria Chen", replyTo: nil, dateLabel: "Sep 26",
            body: .plainText("Hello"), sourceThreadID: ThreadID("t1"), rfcMessageID: "<m1@x>",
            inReplyTo: nil, references: [], attachments: []
        )
    }

    private func planningThread(_ messages: [ThreadMessageModel]? = nil) -> ThreadDetailModel {
        ThreadDetailModel(
            subject: "Planning", participants: [], summaryStatus: "", actionItems: [], availableActions: [],
            messages: messages ?? [message()]
        )
    }

    private func make(
        policy: ComposerPresentationPolicy,
        thread: ThreadDetailModel?,
        undoSend: UndoSendCoordinator = .preview(state: .sent),
        ownAddresses: Set<String> = [],
        loadForwardAttachments: @escaping (String) async -> (attachments: [DraftAttachment], unavailable: [String]) = { _ in ([], []) }
    ) -> ComposeCoordinator {
        ComposeCoordinator(
            composer: .preview(), undoSend: undoSend, policy: policy,
            thread: { thread },
            ownAddresses: { ownAddresses },
            loadForwardAttachments: loadForwardAttachments
        )
    }

    // MARK: - An account removed under an open composer

    private final class AccountList {
        var accounts: [Account]
        init(_ accounts: [Account]) { self.accounts = accounts }
    }

    private func account(_ id: String) -> Account {
        Account(id: AccountID(id), displayName: id, email: EmailAddress("\(id)@example.com"),
                imapHost: "imap.example.com", smtpHost: "smtp.example.com")
    }

    /// A coordinator whose composer sends from `list`'s accounts, New Message open from the first.
    private func makeWithAccounts(_ list: AccountList) async -> ComposeCoordinator {
        let composer = ComposerViewModel(
            composer: UnavailableComposerDraftHandler(),
            fromAccounts: ComposerFromAccounts(
                accounts: { list.accounts }, defaultAccountID: { list.accounts.first?.id },
                owner: { _ in nil }, makeComposer: { _ in UnavailableComposerDraftHandler() }
            )
        )
        let coordinator = ComposeCoordinator(
            composer: composer, undoSend: .preview(state: .sent), policy: .embedded,
            thread: { nil }
        )
        _ = await coordinator.request(.new)
        return coordinator
    }

    func testARemovedAccountsEmptyDraftClosesWithoutAsking() async {
        let list = AccountList([account("home"), account("work")])
        let coordinator = await makeWithAccounts(list)
        XCTAssertEqual(coordinator.composer.fromAccountID, AccountID("home"))
        list.accounts = [account("work")]
        coordinator.accountsChanged()
        XCTAssertFalse(coordinator.isPresented)
        XCTAssertFalse(coordinator.asksToDiscardRemovedAccountDraft)
    }

    func testARemovedAccountsDraftWithTextAsksBeforeDiscarding() async {
        let list = AccountList([account("home"), account("work")])
        let coordinator = await makeWithAccounts(list)
        coordinator.composer.bodyMarkdown = "Half a thought"
        list.accounts = [account("work")]
        coordinator.accountsChanged()
        XCTAssertTrue(coordinator.isPresented, "nothing is lost before the user answers")
        XCTAssertTrue(coordinator.asksToDiscardRemovedAccountDraft)
        XCTAssertEqual(coordinator.composer.sendBlockedReason, ComposerViewModel.removedFromAccountReason)
        XCTAssertNil(coordinator.composer.fromAccountID, "never moved to another account")
        coordinator.discardRemovedAccountDraft()
        XCTAssertFalse(coordinator.isPresented)
        XCTAssertFalse(coordinator.asksToDiscardRemovedAccountDraft)
    }

    func testKeepingTheDraftLeavesItOpenWithSendBlocked() async {
        let list = AccountList([account("home"), account("work")])
        let coordinator = await makeWithAccounts(list)
        coordinator.composer.bodyMarkdown = "Half a thought"
        list.accounts = [account("work")]
        coordinator.accountsChanged()
        coordinator.asksToDiscardRemovedAccountDraft = false
        XCTAssertTrue(coordinator.isPresented)
        XCTAssertFalse(coordinator.composer.canSend)
        XCTAssertEqual(coordinator.composer.bodyMarkdown, "Half a thought")
    }

    func testAnotherAccountsRemovalLeavesTheComposerAlone() async {
        let list = AccountList([account("home"), account("work")])
        let coordinator = await makeWithAccounts(list)
        coordinator.composer.bodyMarkdown = "Half a thought"
        list.accounts = [account("home")]
        coordinator.accountsChanged()
        XCTAssertTrue(coordinator.isPresented)
        XCTAssertFalse(coordinator.asksToDiscardRemovedAccountDraft)
        XCTAssertEqual(coordinator.composer.fromAccountID, AccountID("home"))
        XCTAssertNil(coordinator.composer.sendBlockedReason)
    }

    func testNewMessageIsEmbeddedForEmbeddedPolicy() async {
        let coordinator = make(policy: .embedded, thread: nil)
        let presentation = await coordinator.request(.new)
        XCTAssertEqual(presentation, .embedded)
        XCTAssertTrue(coordinator.isPresented)
    }

    func testReplyBuildsContextFromTheSelectedMessage() async {
        let coordinator = make(policy: .embedded, thread: planningThread())
        let presentation = await coordinator.request(.reply(messageID: "m1"))
        XCTAssertEqual(presentation, .embedded)
        XCTAssertEqual(coordinator.composer.replyContext?.recipient, "maria@northwind.example")
        XCTAssertEqual(coordinator.composer.subject, "Re: Planning")
    }

    func testReplyToUnknownMessagePresentsNothing() async {
        let coordinator = make(policy: .embedded, thread: nil)
        let presentation = await coordinator.request(.reply(messageID: "missing"))
        XCTAssertEqual(presentation, ComposePresentation.none)
        XCTAssertFalse(coordinator.isPresented)
    }

    /// The Reply menu's Draft with AI opens a reply whose sheet starts Draft reply once; a plain
    /// Reply, a second read or a close leaves nothing to start.
    func testReplyDraftingWithAIOpensAReplyThatStartsTheDraftOnce() async {
        let coordinator = make(policy: .embedded, thread: planningThread())

        let presentation = await coordinator.request(.replyDraftingWithAI(messageID: "m1"))

        XCTAssertEqual(presentation, .embedded)
        XCTAssertEqual(coordinator.composer.replyContext?.sourceMessageID, MessageID("m1"))
        XCTAssertTrue(coordinator.takeAIDraftOnOpen())
        XCTAssertFalse(coordinator.takeAIDraftOnOpen(), "it starts only once")

        _ = await coordinator.request(.replyDraftingWithAI(messageID: "m1"))
        coordinator.isPresented = false
        XCTAssertFalse(coordinator.takeAIDraftOnOpen(), "a closed composer starts nothing")

        _ = await coordinator.request(.replyDraftingWithAI(messageID: "m1"))
        _ = await coordinator.request(.reply(messageID: "m1"))
        XCTAssertFalse(coordinator.takeAIDraftOnOpen(), "a plain Reply doesn't draft")
    }

    func testReplyDraftingWithAIWithoutTheMessageStartsNothing() async {
        let coordinator = make(policy: .embedded, thread: nil)
        let presentation = await coordinator.request(.replyDraftingWithAI(messageID: "m1"))
        XCTAssertEqual(presentation, ComposePresentation.none)
        XCTAssertFalse(coordinator.takeAIDraftOnOpen())
    }

    /// The source reader over the Ask Mail chat replies to a message the mailbox doesn't have selected.
    func testReplyCanUseAThreadTheReaderDoesNotShow() async {
        let coordinator = make(policy: .embedded, thread: nil)
        let presentation = await coordinator.request(.reply(messageID: "m1"), in: planningThread())
        XCTAssertEqual(presentation, .embedded)
        XCTAssertEqual(coordinator.composer.replyContext?.recipient, "maria@northwind.example")
        XCTAssertEqual(coordinator.composer.subject, "Re: Planning")
    }

    func testReplyAllAndForwardUseTheGivenThreadToo() async {
        let coordinator = make(policy: .embedded, thread: nil)
        let replyAll = await coordinator.request(.replyAll(messageID: "m1"), in: planningThread())
        XCTAssertEqual(replyAll, .embedded)
        XCTAssertEqual(coordinator.composer.subject, "Re: Planning")
        let forward = await coordinator.request(.forward(messageID: "m1"), in: planningThread())
        XCTAssertEqual(forward, .embedded)
        XCTAssertEqual(coordinator.composer.subject, "Fwd: Planning")
    }

    func testRuntimeWindowPolicyAsksForAWindow() async {
        let coordinator = make(policy: .runtimeWindow, thread: nil)
        guard case .window = await coordinator.request(.new) else {
            return XCTFail("expected a window request")
        }
    }

    func testRuntimeWindowReplyNeedsNoLoadedThread() async {
        let coordinator = make(policy: .runtimeWindow, thread: nil)
        let presentation = await coordinator.request(.reply(messageID: "m9"))
        XCTAssertEqual(presentation, .window(.reply(sourceMessageID: "m9")))
        XCTAssertFalse(coordinator.isPresented)
    }

    func testRuntimeWindowReplyAllNeedsNoLoadedThread() async {
        let coordinator = make(policy: .runtimeWindow, thread: nil)
        let presentation = await coordinator.request(.replyAll(messageID: "m9"))
        XCTAssertEqual(presentation, .window(.replyAll(sourceMessageID: "m9")))
        XCTAssertFalse(coordinator.isPresented)
    }

    func testSnapshotWindowPolicyOpensThePreparedDraft() async {
        let coordinator = make(policy: .snapshotWindow, thread: planningThread())
        let presentation = await coordinator.request(.reply(messageID: "m1"))
        XCTAssertEqual(presentation, .window(.restore(coordinator.composer.restorationSnapshot)))
        XCTAssertEqual(coordinator.composer.subject, "Re: Planning")
        XCTAssertFalse(coordinator.isPresented)
    }

    func testReplySourceFallsBackToTheLastMessage() {
        let thread = planningThread([message(id: "m1"), message(id: "m2")])
        XCTAssertEqual(ComposeCoordinator.replySourceMessageID(selectedMessageID: "m1", in: thread), "m1")
        XCTAssertEqual(ComposeCoordinator.replySourceMessageID(selectedMessageID: "gone", in: thread), "m2")
        XCTAssertEqual(ComposeCoordinator.replySourceMessageID(selectedMessageID: nil, in: thread), "m2")
        XCTAssertNil(ComposeCoordinator.replySourceMessageID(selectedMessageID: nil, in: planningThread([])))
    }

    func testReplyContextUsesTheGivenRecipient() {
        let context = ComposeCoordinator.replyContext(for: message(), subject: "Planning", recipient: "team@x.example")
        XCTAssertEqual(context?.recipient, "team@x.example")
        XCTAssertEqual(context?.senderName, "Maria Chen")
        XCTAssertEqual(context?.sourceMessageID, MessageID("m1"))
        XCTAssertEqual(
            ComposeCoordinator.replyContext(for: message(), subject: "Planning", recipient: nil)?.recipient,
            "maria@northwind.example"
        )
    }

    func testAskMailDraftReplyPrefillsTheGivenBody() async {
        let coordinator = make(policy: .embedded, thread: planningThread())
        let presentation = await coordinator.request(
            .aiDraftReply(messageID: "m1", bodyMarkdown: "Sounds good.", recipient: "maria@northwind.example")
        )
        XCTAssertEqual(presentation, .embedded)
        XCTAssertTrue(coordinator.isPresented)
        XCTAssertEqual(coordinator.composer.replyContext?.sourceMessageID, MessageID("m1"))
        XCTAssertTrue(coordinator.composer.bodyMarkdown.contains("Sounds good."))
    }

    func testRuntimeWindowAskMailDraftNeedsNoLoadedThread() async {
        let coordinator = make(policy: .runtimeWindow, thread: nil)
        let presentation = await coordinator.request(
            .aiDraftReply(messageID: "m1", bodyMarkdown: "Body", recipient: "a@x.example")
        )
        XCTAssertEqual(
            presentation,
            .window(.aiReply(sourceMessageID: "m1", bodyMarkdown: "Body", recipient: "a@x.example"))
        )
    }

    func testClosingTheSheetDropsAnAttachmentImportInProgress() async {
        let coordinator = make(policy: .embedded, thread: nil)
        _ = await coordinator.request(.new)
        let reader = BlockingAttachmentReader()
        let composer = coordinator.composer
        let importing = Task {
            await composer.importAttachments(from: [URL(fileURLWithPath: "/picked/late.pdf")], read: reader.read)
        }
        await reader.waitForReads(1)

        coordinator.isPresented = false
        reader.releaseOne()
        _ = await importing.value

        XCTAssertTrue(composer.attachments.isEmpty, "a file read after the sheet closed isn't attached")
        XCTAssertNil(composer.attachmentImport)
        XCTAssertFalse(composer.hasUnsavedChanges)
    }

    func testUndoLatestSendRestoresTheDraft() async {
        let snapshot = ComposerRestoreSnapshot.preview()
        let undoSend = UndoSendCoordinator.preview(state: .pending(snapshot: snapshot, deadline: .distantFuture))
        let coordinator = make(policy: .embedded, thread: nil, undoSend: undoSend)

        let presentation = await coordinator.request(.undoLatestSend)

        XCTAssertEqual(presentation, .embedded)
        XCTAssertEqual(coordinator.composer.subject, "Undo send")
        XCTAssertNil(undoSend.snackbarState)
    }

    func testUndoWithNothingPendingPresentsNothing() async {
        let coordinator = make(policy: .embedded, thread: nil)
        let presentation = await coordinator.request(.undoLatestSend)
        XCTAssertEqual(presentation, ComposePresentation.none)
        XCTAssertFalse(coordinator.isPresented)
    }

    func testRestoreFailedSendUsesRuntimeWindow() async {
        let snapshot = ComposerRestoreSnapshot.preview()
        let undoSend = UndoSendCoordinator.preview(state: .failed(snapshot: snapshot))
        let coordinator = make(policy: .runtimeWindow, thread: nil, undoSend: undoSend)

        let presentation = await coordinator.request(.restoreFailedSend)

        XCTAssertEqual(presentation, .window(.restore(snapshot)))
        XCTAssertFalse(coordinator.isPresented)
    }

    func testForwardQuotesTheMessageAndAttachesItsFiles() async {
        let file = DraftAttachment(id: "a1", filename: "plan.pdf", mimeType: "application/pdf", data: Data([1]))
        var requestedIDs: [String] = []
        let coordinator = make(policy: .embedded, thread: planningThread()) { messageID in
            requestedIDs.append(messageID)
            return ([file], ["photo.heic"])
        }

        let presentation = await coordinator.request(.forward(messageID: "m1"))

        XCTAssertEqual(presentation, .embedded)
        XCTAssertTrue(coordinator.isPresented)
        XCTAssertEqual(requestedIDs, ["m1"])
        XCTAssertEqual(coordinator.composer.subject, "Fwd: Planning")
        XCTAssertEqual(coordinator.composer.to, "")
        XCTAssertNil(coordinator.composer.replyContext)
        XCTAssertTrue(coordinator.composer.bodyMarkdown.contains("From: Maria Chen <maria@northwind.example>"))
        XCTAssertTrue(coordinator.composer.bodyMarkdown.contains("Hello"))
        XCTAssertEqual(coordinator.composer.attachments, [file])
        XCTAssertEqual(coordinator.composer.statusMessage, "Couldn't attach photo.heic. Forwarding without it.")
    }

    func testForwardOfUnknownMessagePresentsNothingAndLoadsNoFiles() async {
        var loaded = false
        let coordinator = make(policy: .embedded, thread: planningThread()) { _ in
            loaded = true
            return ([], [])
        }
        let presentation = await coordinator.request(.forward(messageID: "missing"))
        XCTAssertEqual(presentation, ComposePresentation.none)
        XCTAssertFalse(coordinator.isPresented)
        XCTAssertFalse(loaded)
    }

    func testRuntimeWindowForwardNeedsNoLoadedThread() async {
        var loaded = false
        let coordinator = make(policy: .runtimeWindow, thread: nil) { _ in
            loaded = true
            return ([], [])
        }
        let presentation = await coordinator.request(.forward(messageID: "m9"))
        XCTAssertEqual(presentation, .window(.forward(sourceMessageID: "m9")))
        XCTAssertFalse(coordinator.isPresented)
        XCTAssertFalse(loaded)
    }

    func testSnapshotWindowForwardOpensThePreparedDraftWithItsFiles() async {
        let file = DraftAttachment(id: "a1", filename: "plan.pdf", mimeType: "application/pdf", data: Data([1]))
        let coordinator = make(policy: .snapshotWindow, thread: planningThread()) { _ in ([file], []) }
        let presentation = await coordinator.request(.forward(messageID: "m1"))
        XCTAssertEqual(presentation, .window(.restore(coordinator.composer.restorationSnapshot)))
        XCTAssertEqual(coordinator.composer.restorationSnapshot.attachments, [file])
        XCTAssertEqual(coordinator.composer.subject, "Fwd: Planning")
        XCTAssertFalse(coordinator.isPresented)
    }

    /// A Reply issued while a Forward's files load wins: the late forward is dropped and
    /// the reply the user is typing survives, sendable and without a loading status.
    func testForwardSupersededByAReplyIsDroppedAndTheReplySurvives() async {
        let gate = ForwardFileGate()
        let coordinator = make(policy: .embedded, thread: planningThread()) { await gate.load($0) }

        let forward = Task { await coordinator.request(.forward(messageID: "m1")) }
        await gate.waitForLoads(1)
        let reply = await coordinator.request(.reply(messageID: "m1"))
        XCTAssertEqual(reply, .embedded)
        coordinator.composer.bodyMarkdown = "Typed while the forward loaded"

        let file = DraftAttachment(id: "a1", filename: "plan.pdf", mimeType: "application/pdf", data: Data([1]))
        gate.resolve(0, with: ([file], ["photo.heic"]))
        let presentation = await forward.value

        XCTAssertEqual(presentation, ComposePresentation.none)
        XCTAssertTrue(coordinator.isPresented)
        XCTAssertEqual(coordinator.composer.subject, "Re: Planning")
        XCTAssertEqual(coordinator.composer.replyContext?.recipient, "maria@northwind.example")
        XCTAssertEqual(coordinator.composer.bodyMarkdown, "Typed while the forward loaded")
        XCTAssertEqual(coordinator.composer.attachments, [])
        XCTAssertFalse(coordinator.composer.isLoadingForwardAttachments)
        XCTAssertTrue(coordinator.composer.canSend)
        XCTAssertEqual(coordinator.composer.displayStatusMessage, "Unsaved changes")
    }

    /// Tapping Forward twice: whichever load finishes last, only the newest forward is shown,
    /// and an older one arriving late never wipes what the user typed into it.
    func testOlderForwardFinishingLateDoesNotOverwriteTheNewerForward() async {
        let gate = ForwardFileGate()
        let coordinator = make(
            policy: .embedded,
            thread: planningThread([message(id: "m1"), message(id: "m2")])
        ) { await gate.load($0) }

        let first = Task { await coordinator.request(.forward(messageID: "m1")) }
        await gate.waitForLoads(1)
        let second = Task { await coordinator.request(.forward(messageID: "m2")) }
        await gate.waitForLoads(2)
        XCTAssertEqual(gate.requestedIDs, ["m1", "m2"])

        let newer = DraftAttachment(id: "a2", filename: "newer.pdf", mimeType: "application/pdf", data: Data([2]))
        gate.resolve(1, with: ([newer], []))
        let secondPresentation = await second.value
        XCTAssertEqual(secondPresentation, .embedded)
        coordinator.composer.to = "ben@x.example"
        coordinator.composer.bodyMarkdown = "FYI\n" + coordinator.composer.bodyMarkdown

        let older = DraftAttachment(id: "a1", filename: "older.pdf", mimeType: "application/pdf", data: Data([1]))
        gate.resolve(0, with: ([older], []))
        let firstPresentation = await first.value

        XCTAssertEqual(firstPresentation, ComposePresentation.none)
        XCTAssertEqual(coordinator.composer.to, "ben@x.example")
        XCTAssertTrue(coordinator.composer.bodyMarkdown.hasPrefix("FYI\n"))
        XCTAssertEqual(coordinator.composer.attachments, [newer])
        XCTAssertFalse(coordinator.composer.isLoadingForwardAttachments)
        XCTAssertTrue(coordinator.composer.canSend)
    }

    func testReplyAllBuildsContextWithCcFromTheSelectedMessage() async {
        let m = message()
        let withRecipients = ThreadMessageModel(
            id: m.id, sender: m.sender, senderDisplayName: m.senderDisplayName, replyTo: m.replyTo,
            dateLabel: m.dateLabel, body: .plainText("Hello"), sourceThreadID: m.sourceThreadID,
            rfcMessageID: m.rfcMessageID, inReplyTo: m.inReplyTo, references: m.references,
            attachments: m.attachments, to: ["me@northwind.example", "tom@northwind.example"], cc: ["ann@northwind.example"]
        )
        let coordinator = make(
            policy: .embedded, thread: planningThread([withRecipients]),
            ownAddresses: ["me@northwind.example"]
        )
        let presentation = await coordinator.request(.replyAll(messageID: "m1"))
        XCTAssertEqual(presentation, .embedded)
        XCTAssertEqual(coordinator.composer.replyContext?.recipient, "maria@northwind.example")
        XCTAssertEqual(coordinator.composer.subject, "Re: Planning")
        XCTAssertEqual(coordinator.composer.cc, "tom@northwind.example, ann@northwind.example")
    }

    func testReplyAllToUnknownMessagePresentsNothing() async {
        let coordinator = make(policy: .embedded, thread: nil)
        let presentation = await coordinator.request(.replyAll(messageID: "missing"))
        XCTAssertEqual(presentation, ComposePresentation.none)
        XCTAssertFalse(coordinator.isPresented)
    }

    // MARK: - Quick Reply

    private func thanksLibrary() -> SnippetsViewModel {
        .preview(templates: [MailTemplate(id: "tpl_thanks", name: "Thanks",
                                          subject: "Ignored", bodyMarkdown: "Hi {{recipient.first_name}}, thanks!",
                                          createdAt: Date(timeIntervalSince1970: 0))])
    }

    func testQuickReplyOpensAReplyWithTheTemplateApplied() async {
        let coordinator = make(policy: .embedded, thread: planningThread())
        let library = thanksLibrary()
        coordinator.composer.templates = library

        let presentation = await coordinator.request(.quickReply(messageID: "m1", templateID: "tpl_thanks"))

        XCTAssertEqual(presentation, .embedded)
        XCTAssertTrue(coordinator.isPresented)
        XCTAssertEqual(coordinator.composer.replyContext?.sourceMessageID, MessageID("m1"))
        XCTAssertEqual(coordinator.composer.subject, "Re: Planning")
        XCTAssertEqual(coordinator.composer.bodyMarkdown, "Hi Maria, thanks!")
        XCTAssertNotNil(library.template(id: "tpl_thanks")?.lastUsedAt)
    }

    func testAIReplySourceIsTheNewestIncomingMessageEvenWhenYouWroteLast() {
        let coordinator = make(policy: .embedded, thread: nil, ownAddresses: ["me@northwind.example"])
        let thread = planningThread([message(id: "m1"), message(id: "m2", from: "me@northwind.example")])
        XCTAssertEqual(coordinator.aiReplySourceMessageID(in: thread), "m1")
    }

    func testAIReplySourceSkipsAMessageFiledInSent() {
        let coordinator = make(policy: .embedded, thread: nil, ownAddresses: ["me@northwind.example"])
        coordinator.isInSentFolder = { $0 == "m2" }
        let thread = planningThread([message(id: "m1"), message(id: "m2", from: "alias@other.example")])
        XCTAssertEqual(coordinator.aiReplySourceMessageID(in: thread), "m1")
    }

    func testAIReplySourceIsNilWithoutIncomingMail() {
        let coordinator = make(policy: .embedded, thread: nil, ownAddresses: ["me@northwind.example"])
        XCTAssertNil(coordinator.aiReplySourceMessageID(in: planningThread([message(id: "m1", from: "me@northwind.example")])))
    }

    func testReplyDraftingWithAIOnTheMacOpensAWindowThatDrafts() async {
        let thread = planningThread([message(id: "m1"), message(id: "m2", from: "me@northwind.example")])
        let coordinator = make(policy: .runtimeWindow, thread: thread, ownAddresses: ["me@northwind.example"])
        let presentation = await coordinator.request(.replyDraftingWithAI(messageID: "m2"))
        XCTAssertEqual(presentation, .window(.replyDraftingWithAI(sourceMessageID: "m1")), "it answers the newest message sent to you")
    }

    func testReplyDraftingWithAIOnTheIPhoneRepliesToTheNewestIncomingMessage() async {
        let thread = planningThread([message(id: "m1"), message(id: "m2", from: "me@northwind.example")])
        let coordinator = make(policy: .embedded, thread: thread, ownAddresses: ["me@northwind.example"])
        let presentation = await coordinator.request(.replyDraftingWithAI(messageID: "m2"))
        XCTAssertEqual(presentation, .embedded)
        XCTAssertEqual(coordinator.composer.replyContext?.sourceMessageID, MessageID("m1"))
        XCTAssertTrue(coordinator.takeAIDraftOnOpen())
    }

    func testQuickReplyToYourOwnMessageAnswersThePeopleYouWroteTo() async {
        let own = ThreadMessageModel(
            id: "m1", sender: "me@northwind.example", senderDisplayName: "Me", replyTo: nil, dateLabel: "Sep 26",
            body: .plainText("Hello"), sourceThreadID: ThreadID("t1"), rfcMessageID: "<m1@x>",
            inReplyTo: nil, references: [], attachments: [], to: ["tom@northwind.example"], cc: []
        )
        let coordinator = make(policy: .embedded, thread: planningThread([own]), ownAddresses: ["me@northwind.example"])
        coordinator.composer.templates = thanksLibrary()

        _ = await coordinator.request(.quickReply(messageID: "m1", templateID: "tpl_thanks"))

        XCTAssertEqual(coordinator.composer.to, "tom@northwind.example")
    }

    func testQuickReplyInTheMacRuntimeOpensAWindowForTheTemplate() async {
        let coordinator = make(policy: .runtimeWindow, thread: nil)
        let presentation = await coordinator.request(.quickReply(messageID: "m1", templateID: "tpl_thanks"))
        XCTAssertEqual(presentation, .window(.quickReply(sourceMessageID: "m1", templateID: "tpl_thanks")))
    }

    func testQuickReplyWithADeletedTemplateStillOpensTheReplyAndSaysSo() async {
        let coordinator = make(policy: .embedded, thread: planningThread())
        coordinator.composer.templates = thanksLibrary()

        let presentation = await coordinator.request(.quickReply(messageID: "m1", templateID: "tpl_gone"))

        XCTAssertEqual(presentation, .embedded)
        XCTAssertEqual(coordinator.composer.bodyMarkdown, "")
        XCTAssertEqual(coordinator.composer.statusMessage, ComposerViewModel.templateUnavailableStatus)
    }

    func testQuickReplyToUnknownMessagePresentsNothing() async {
        let coordinator = make(policy: .embedded, thread: planningThread())
        let presentation = await coordinator.request(.quickReply(messageID: "missing", templateID: "tpl_thanks"))
        XCTAssertEqual(presentation, ComposePresentation.none)
        XCTAssertFalse(coordinator.isPresented)
    }
}

// MARK: - mailto links (Plainpost as the default mail app)

@MainActor
final class ComposeCoordinatorMailtoTests: XCTestCase {
    private let link = MailtoLink(
        to: ["anna@example.com", "bo@example.org"], cc: ["cy@example.net"], bcc: ["di@example.com"],
        subject: "Lunch on Friday?", body: "Hi Anna,\n\nSee you there."
    )

    private func composer() -> ComposerViewModel {
        let accounts = [
            Account(id: AccountID("home"), displayName: "Home", email: EmailAddress("me@home.example"),
                    imapHost: "imap.example.com", smtpHost: "smtp.example.com"),
            Account(id: AccountID("work"), displayName: "Work", email: EmailAddress("me@work.example"),
                    imapHost: "imap.example.com", smtpHost: "smtp.example.com"),
        ]
        return ComposerViewModel(
            composer: UnavailableComposerDraftHandler(),
            fromAccounts: ComposerFromAccounts(
                accounts: { accounts }, defaultAccountID: { AccountID("work") },
                owner: { _ in nil }, makeComposer: { _ in UnavailableComposerDraftHandler() }
            )
        )
    }

    func testMailtoOpensNewDraftWithFields() async {
        let embedded = ComposeCoordinator(composer: composer(), undoSend: .preview(state: .sent), policy: .embedded, thread: { nil })
        let presentation = await embedded.request(.mailto(link))
        XCTAssertEqual(presentation, .embedded)
        XCTAssertTrue(embedded.isPresented)
        let draft = embedded.composer
        XCTAssertEqual(draft.to, "anna@example.com, bo@example.org")
        XCTAssertEqual(draft.cc, "cy@example.net")
        XCTAssertEqual(draft.bcc, "di@example.com")
        XCTAssertEqual(draft.subject, "Lunch on Friday?")
        XCTAssertTrue(draft.bodyMarkdown.contains("See you there."))
        XCTAssertNil(draft.replyContext, "a new message, not a reply")
        XCTAssertEqual(draft.fromAccountID, AccountID("work"), "from the default account")

        // The Mac: a window of its own, and an inline reply open in the thread is left alone.
        let mac = ComposeCoordinator(composer: composer(), undoSend: .preview(state: .sent), policy: .inlineReplies, thread: { nil })
        mac.composer.to = "someone@example.com"
        guard case .window(.restore(let snapshot)) = await mac.request(.mailto(link)) else {
            return XCTFail("a mailto draft opens a window")
        }
        XCTAssertEqual(snapshot.to, "anna@example.com, bo@example.org")
        XCTAssertEqual(snapshot.cc, "cy@example.net")
        XCTAssertEqual(snapshot.bcc, "di@example.com")
        XCTAssertEqual(snapshot.subject, "Lunch on Friday?")
        XCTAssertTrue(snapshot.bodyMarkdown.contains("See you there."))
        XCTAssertEqual(snapshot.presentationMode, .newMessage)
        XCTAssertNil(snapshot.replyContext)
        XCTAssertNil(snapshot.draftID)
        XCTAssertEqual(snapshot.fromAccountID, AccountID("work"))
        XCTAssertEqual(snapshot.signatureWasChosen, false, "a new draft takes the account's default signature")
        XCTAssertEqual(mac.composer.to, "someone@example.com", "the main window's composer is untouched")
    }
}

/// Holds each forward's file load until the test resolves it, in any order.
@MainActor
private final class ForwardFileGate {
    typealias Files = (attachments: [DraftAttachment], unavailable: [String])
    private(set) var requestedIDs: [String] = []
    private var continuations: [Int: CheckedContinuation<Files, Never>] = [:]

    func load(_ messageID: String) async -> Files {
        let index = requestedIDs.count
        requestedIDs.append(messageID)
        return await withCheckedContinuation { continuations[index] = $0 }
    }

    func waitForLoads(_ count: Int) async {
        while continuations.count < count || requestedIDs.count < count {
            await Task.yield()
        }
    }

    func resolve(_ index: Int, with files: Files) {
        continuations.removeValue(forKey: index)?.resume(returning: files)
    }
}
