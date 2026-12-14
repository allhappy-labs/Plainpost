import XCTest
import PlainpostCore
@testable import PlainpostUI

/// Send Again: a sent message's recipients, subject, body and files in a new draft that the
/// user reviews and sends. It never sends by itself.
@MainActor
final class SendAgainTests: XCTestCase {
    private func context() -> ComposerSendAgainContext {
        ComposerSendAgainContext(
            sourceMessageID: MessageID("sent-1"), to: ["Maria Chen <maria@northwind.example>"],
            cc: ["tom@x.example"], bcc: ["boss@mine.example"], subject: "Re: Plan", body: "See you Thursday."
        )
    }

    func testSendAgainIsANewDraftWithTheSentMessagesRecipientsSubjectAndBody() {
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        composer.prepareSendAgain(context: context(), attachments: [], unavailable: [])
        XCTAssertEqual(composer.to, "Maria Chen <maria@northwind.example>")
        XCTAssertEqual(composer.cc, "tom@x.example")
        XCTAssertEqual(composer.bcc, "boss@mine.example", "the user's own Bcc comes along")
        XCTAssertEqual(composer.subject, "Re: Plan", "kept as sent, not prefixed")
        XCTAssertEqual(composer.bodyMarkdown, "See you Thursday.")
        XCTAssertNil(composer.replyContext)
        XCTAssertEqual(composer.presentationMode, .newMessage)
        XCTAssertFalse(composer.isSendScheduled, "Send Again never sends by itself")
        XCTAssertNil(composer.lastSentMessageID)
    }

    func testSendAgainCarriesTheFilesAndNamesThoseNoLongerStored() {
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        let file = DraftAttachment(id: "f1", filename: "agenda.pdf", mimeType: "application/pdf", data: Data([1]))
        composer.prepareSendAgain(context: context(), attachments: [file], unavailable: ["old.zip"])
        XCTAssertEqual(composer.attachments.map(\.filename), ["agenda.pdf"])
        XCTAssertEqual(composer.statusMessage, "Couldn't attach old.zip. Sending this again without it.")
    }

    /// The Mac composer window loads the files after the body; the notice still says Send Again.
    func testFilesArrivingLateKeepTheSendAgainNotice() {
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        composer.prepareSendAgain(context: context(), attachments: [], unavailable: [])
        composer.beginAttachingForwardedFiles(count: 2)
        composer.attachForwardedFiles([], unavailable: ["old.zip", "notes.txt"])
        XCTAssertEqual(composer.statusMessage, "Couldn't attach old.zip, notes.txt. Sending this again without them.")
    }

    func testAForwardAfterSendAgainKeepsTheForwardNotice() {
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        composer.prepareSendAgain(context: context(), attachments: [], unavailable: [])
        composer.prepareForward(
            context: ComposerForwardContext(
                sourceMessageID: MessageID("m1"), subject: "Photos", senderName: "Aisha", senderAddress: "aisha@x.example",
                dateLabel: "Sep 25", quotedBody: "Here"
            ),
            attachments: [], unavailable: ["lake.png"]
        )
        XCTAssertEqual(composer.statusMessage, "Couldn't attach lake.png. Forwarding without it.")
    }

    private func coordinator(
        sender: String, ownAddresses: Set<String>, inSentFolder: Bool = false, files: [DraftAttachment] = [], unavailable: [String] = []
    ) -> ComposeCoordinator {
        let sent = ThreadMessageModel(
            id: "sent-1", sender: sender, senderDisplayName: nil, replyTo: nil, dateLabel: "Sep 26",
            body: .plainText("See you Thursday."), sourceThreadID: ThreadID("t1"), rfcMessageID: "<sent-1@x>",
            inReplyTo: nil, references: [], attachments: [], to: ["maria@northwind.example"], cc: []
        )
        let thread = ThreadDetailModel(
            subject: "Plan", participants: [], summaryStatus: "", actionItems: [], availableActions: [], messages: [sent]
        )
        let coordinator = ComposeCoordinator(
            composer: ComposerViewModel(composer: UnavailableComposerDraftHandler()),
            undoSend: .preview(state: .sent), policy: .embedded, thread: { thread },
            ownAddresses: { ownAddresses },
            loadForwardAttachments: { _ in (files, unavailable) }
        )
        coordinator.isInSentFolder = { _ in inSentFolder }
        coordinator.messageSummary = { id in
            id == "sent-1" ? MessageSummary(
                id: MessageID("sent-1"), threadID: nil, from: EmailAddress(sender), subject: "Re: Plan",
                preview: "", smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "Sent", isDeleted: false
            ).withBcc([EmailAddress("boss@mine.example")]) : nil
        }
        return coordinator
    }

    func testTheCoordinatorUsesTheMessagesOwnSubjectAndFiles() async {
        let file = DraftAttachment(id: "f1", filename: "agenda.pdf", mimeType: "application/pdf", data: Data([1]))
        let coordinator = coordinator(
            sender: "me@mine.example", ownAddresses: ["me@mine.example"], files: [file], unavailable: ["old.zip"]
        )

        let presentation = await coordinator.request(.sendAgain(messageID: "sent-1"))

        XCTAssertEqual(presentation, .embedded)
        XCTAssertEqual(coordinator.composer.subject, "Re: Plan", "the message's own subject, not the thread's")
        XCTAssertEqual(coordinator.composer.to, "maria@northwind.example")
        XCTAssertEqual(coordinator.composer.bcc, "boss@mine.example")
        XCTAssertEqual(coordinator.composer.bodyMarkdown, "See you Thursday.")
        XCTAssertEqual(coordinator.composer.attachments.map(\.filename), ["agenda.pdf"])
        XCTAssertEqual(coordinator.composer.statusMessage, "Couldn't attach old.zip. Sending this again without it.")
    }

    /// The Ask Mail source reader's conversation isn't the mailbox's: Send Again reads it from the
    /// thread the request names.
    func testSendAgainReadsTheMessageFromTheGivenConversation() async {
        let shown = coordinator(sender: "me@mine.example", ownAddresses: ["me@mine.example"])
        let sourceThread = shown.thread()
        let coordinator = ComposeCoordinator(
            composer: ComposerViewModel(composer: UnavailableComposerDraftHandler()),
            undoSend: .preview(state: .sent), policy: .embedded, thread: { nil }
        )

        let presentation = await coordinator.request(.sendAgain(messageID: "sent-1"), in: sourceThread)

        XCTAssertEqual(presentation, .embedded)
        XCTAssertEqual(coordinator.composer.to, "maria@northwind.example")
        XCTAssertEqual(coordinator.composer.bodyMarkdown, "See you Thursday.")
    }

    func testAnAliasMessageFiledInSentKeepsItsBcc() async {
        let coordinator = coordinator(sender: "alias@mine.example", ownAddresses: ["me@mine.example"], inSentFolder: true)
        _ = await coordinator.request(.sendAgain(messageID: "sent-1"))
        XCTAssertEqual(coordinator.composer.bcc, "boss@mine.example")
    }

    /// Bcc is the sender's secret: another person's message never donates a Bcc to a draft.
    func testSomeoneElsesMessageNeverCopiesItsBcc() async {
        let coordinator = coordinator(sender: "maria@northwind.example", ownAddresses: ["me@mine.example"])
        _ = await coordinator.request(.sendAgain(messageID: "sent-1"))
        XCTAssertEqual(coordinator.composer.bcc, "")
        XCTAssertEqual(coordinator.composer.to, "maria@northwind.example")
    }

    func testTheMacRuntimeOpensSendAgainInAComposerWindow() async {
        let coordinator = ComposeCoordinator(
            composer: ComposerViewModel(composer: UnavailableComposerDraftHandler()),
            undoSend: .preview(state: .sent), policy: .runtimeWindow, thread: { nil }
        )
        let presentation = await coordinator.request(.sendAgain(messageID: "sent-1"))
        XCTAssertEqual(presentation, .window(.sendAgain(sourceMessageID: "sent-1")))
    }
}
