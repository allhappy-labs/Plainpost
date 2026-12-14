import XCTest
import PlainpostCore
@testable import PlainpostUI

@MainActor
final class ReplyAllTests: XCTestCase {
    private func message(from: String, replyTo: String? = nil, to: [String], cc: [String]) -> ThreadMessageModel {
        ThreadMessageModel(
            id: "m1", sender: from, senderDisplayName: nil, replyTo: replyTo, dateLabel: "Sep 26",
            body: .plainText("Hi"), sourceThreadID: nil, rfcMessageID: "<m1@x>", inReplyTo: nil,
            references: [], attachments: [], to: to, cc: cc
        )
    }

    func testReplyAllExcludesOwnAddressesAndDeduplicates() {
        let m = message(from: "maria@x.example", to: ["me@mine.example", "tom@x.example"], cc: ["MARIA@x.example", "ann@x.example", "me@mine.example"])
        let result = ComposeCoordinator.replyAllRecipients(message: m, ownAddresses: ["me@mine.example"])
        XCTAssertEqual(result.to, "maria@x.example")
        XCTAssertEqual(result.cc, ["tom@x.example", "ann@x.example"])
    }

    func testReplyAllHonoursReplyTo() {
        let m = message(from: "noreply@list.example", replyTo: "team@list.example", to: ["me@mine.example"], cc: [])
        let result = ComposeCoordinator.replyAllRecipients(message: m, ownAddresses: ["me@mine.example"])
        XCTAssertEqual(result.to, "team@list.example")
        XCTAssertEqual(result.cc, [])
    }

    func testPrepareReplyAllFillsCc() {
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        let context = ComposerReplyContext(
            sourceThreadID: nil, sourceMessageID: MessageID("m1"), rfcMessageID: "<m1@x>", references: [],
            recipient: "maria@x.example", subject: "Plan", senderName: "Maria", dateLabel: "Sep 26",
            quotedBody: "Hi", cc: ["tom@x.example", "ann@x.example"]
        )
        composer.prepareReplyAll(context: context)
        XCTAssertEqual(composer.to, "maria@x.example")
        XCTAssertEqual(composer.cc, "tom@x.example, ann@x.example")
        XCTAssertEqual(composer.subject, "Re: Plan")
    }

    func testStoredReplyContextWithoutCcStillDecodes() throws {
        let json = #"{"sourceMessageID":"m1","references":[],"recipient":"a@x","subject":"s","senderName":"n","dateLabel":"d","quotedBody":"q"}"#
        let context = try JSONDecoder().decode(ComposerReplyContext.self, from: Data(json.utf8))
        XCTAssertEqual(context.cc, [])
    }

    // MARK: - Replying to your own message

    private func threadMessage(_ id: String, from: String, to: [String], cc: [String] = []) -> ThreadMessageModel {
        ThreadMessageModel(
            id: id, sender: from, senderDisplayName: nil, replyTo: nil, dateLabel: "Sep 26",
            body: .plainText("Body of \(id)"), sourceThreadID: nil, rfcMessageID: "<\(id)@x>", inReplyTo: nil,
            references: [], attachments: [], to: to, cc: cc
        )
    }

    private func coordinator(_ messages: [ThreadMessageModel]) -> ComposeCoordinator {
        let thread = ThreadDetailModel(
            subject: "Plan", participants: [], summaryStatus: "", actionItems: [], availableActions: [], messages: messages
        )
        return ComposeCoordinator(
            composer: ComposerViewModel(composer: UnavailableComposerDraftHandler()),
            undoSend: .preview(state: .sent), policy: .embedded,
            thread: { thread }, ownAddresses: { ["me@mine.example"] }
        )
    }

    func testOwnMessageReplyGoesToTheOriginalTo() async {
        let compose = coordinator([threadMessage("m1", from: "Me <me@mine.example>", to: ["maria@x.example"], cc: ["tom@x.example"])])
        _ = await compose.request(.reply(messageID: "m1"))
        XCTAssertEqual(compose.composer.to, "maria@x.example")
        XCTAssertEqual(compose.composer.cc, "")
    }

    func testOwnMessageReplyAllKeepsCcAsCc() async {
        let compose = coordinator([threadMessage(
            "m1", from: "me@mine.example", to: ["maria@x.example", "ann@x.example", "me@mine.example"], cc: ["tom@x.example"]
        )])
        _ = await compose.request(.replyAll(messageID: "m1"))
        XCTAssertEqual(compose.composer.to, "maria@x.example, ann@x.example")
        XCTAssertEqual(compose.composer.cc, "tom@x.example")
    }

    func testOwnMessageSentOnlyToYourselfRepliesToYourself() async {
        let compose = coordinator([threadMessage("m1", from: "me@mine.example", to: ["me@mine.example"])])
        _ = await compose.request(.reply(messageID: "m1"))
        XCTAssertEqual(compose.composer.to, "me@mine.example")
    }

    /// The Mac's Reply on a conversation answers its last message when none is selected.
    func testAThreadEndingInYourOwnMessageRepliesToItsRecipients() async throws {
        let messages = [
            threadMessage("m1", from: "maria@x.example", to: ["me@mine.example"]),
            threadMessage("m2", from: "me@mine.example", to: ["maria@x.example"], cc: ["tom@x.example"]),
        ]
        let thread = ThreadDetailModel(
            subject: "Plan", participants: [], summaryStatus: "", actionItems: [], availableActions: [], messages: messages
        )
        let source = try XCTUnwrap(ComposeCoordinator.replySourceMessageID(selectedMessageID: nil, in: thread))
        XCTAssertEqual(source, "m2")
        let compose = coordinator(messages)
        _ = await compose.request(.reply(messageID: source))
        XCTAssertEqual(compose.composer.to, "maria@x.example")
    }

    func testAnAliasInSentIsYoursWhenTheSessionSaysSo() async {
        let compose = coordinator([threadMessage("m1", from: "alias@other.example", to: ["maria@x.example"])])
        compose.isInSentFolder = { $0 == "m1" }
        _ = await compose.request(.reply(messageID: "m1"))
        XCTAssertEqual(compose.composer.to, "maria@x.example")
    }

    func testOwnMessageToYourselfCopyingOthersRepliesToTheCopiedPeople() async {
        let reply = coordinator([threadMessage("m1", from: "me@mine.example", to: ["me@mine.example"], cc: ["maria@x.example"])])
        _ = await reply.request(.reply(messageID: "m1"))
        XCTAssertEqual(reply.composer.to, "maria@x.example")
        XCTAssertEqual(reply.composer.cc, "")
        let replyAll = coordinator([threadMessage("m1", from: "me@mine.example", to: ["me@mine.example"], cc: ["maria@x.example", "tom@x.example"])])
        _ = await replyAll.request(.replyAll(messageID: "m1"))
        XCTAssertEqual(replyAll.composer.to, "maria@x.example, tom@x.example", "no empty To")
        XCTAssertEqual(replyAll.composer.cc, "")
    }

    func testSomeoneElsesMessageStillRepliesToTheSender() async {
        let compose = coordinator([threadMessage("m1", from: "maria@x.example", to: ["me@mine.example", "tom@x.example"])])
        _ = await compose.request(.reply(messageID: "m1"))
        XCTAssertEqual(compose.composer.to, "maria@x.example")
    }
}
