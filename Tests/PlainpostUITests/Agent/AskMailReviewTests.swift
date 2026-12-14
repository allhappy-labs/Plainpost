import ParleyCore
import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// Archives m1, m2 and m3 after a review card; remembers what it ran on.
struct ReviewChangeTool: AgentTool {
    let runs: ReviewRuns
    var cardID = "review"
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "archive", title: "Archiving", description: "", parameters: ["type": "object"])
    }
    func confirmation(for arguments: AgentJSON, context: AgentToolContext) async -> ParleyConfirmation? {
        ParleyConfirmation(id: cardID, title: "Archive 3 messages?", detail: "", approveTitle: "Archive", cancelTitle: "Cancel",
                           isDestructive: false, reviewMessageIDs: ["m1", "m2", "m3"])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        await runs.add((arguments["message_ids"]?.array ?? []).compactMap(\.string))
        return AgentToolOutput(content: ["archived": true], summary: "Archived")
    }
}

/// Shows the messages it is given as a list, as show_messages does.
struct ShowListTool: AgentTool {
    var ids = ["m1", "m2", "m3"]
    var numbered: Bool? = nil
    var descriptor: AgentToolDescriptor {
        AgentToolDescriptor(name: "show_list", title: "Showing", description: "", parameters: ["type": "object"])
    }
    func run(_ arguments: AgentJSON, context: AgentToolContext) async throws -> AgentToolOutput {
        let block = MailMessagesBlock(title: "Cleanup candidates", rows: ids.map { .init(id: $0, sender: "A", subject: "S", date: nil, unread: true) },
                                      numbered: numbered)
        return AgentToolOutput(content: ["shown": true], summary: "Shown", blocks: [block.parleyBlock(id: "list-1")])
    }
}

actor ReviewRuns {
    private(set) var ids: [[String]] = []
    func add(_ ids: [String]) { self.ids.append(ids) }
}

@MainActor
final class AskMailReviewTests: XCTestCase {
    private let backend = FakeMailAgentBackend()

    private func seed(_ ids: [String]) {
        for id in ids {
            backend.messages[MessageID(id)] = MessageSummary(
                id: MessageID(id), threadID: nil, from: EmailAddress("a@example.com"), subject: "S \(id)", preview: "",
                smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX", isDeleted: false, body: "b")
        }
    }

    /// A chat whose next turn calls the review tool, waiting until its review shows.
    private func reviewing(_ runs: ReviewRuns, reviewsInList: Bool = true) async -> AgentChatModel {
        seed(["m1", "m2", "m3"])
        let turns = TurnsModel([.call("archive")])
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .success(turns) }, store: .temporary(for: self),
                                   activity: AgentAppActivity(), backgroundTask: .none)
        model.reviewsInList = reviewsInList
        model.extraTools = { _ in [ReviewChangeTool(runs: runs)] }
        model.attach(backend: backend)
        model.send("Archive the newsletters")
        // The card shows at once and its review once its messages are read (a later task): wait for the review.
        await waitFor { model.review != nil }
        return model
    }

    private func waitFor(_ condition: () async -> Bool) async {
        for _ in 0..<300 {
            if await condition() { return }
            try? await Task.sleep(for: .milliseconds(10))
        }
        XCTFail("timed out")
    }

    func testReviewCardCreatesAReviewWithEveryEmailTicked() async throws {
        let model = await reviewing(ReviewRuns())
        let review = try XCTUnwrap(model.review)
        XCTAssertEqual(review.rows.map(\.id), ["m1", "m2", "m3"])
        XCTAssertEqual(review.selection, ParleyConfirmationSelection(selected: 3, total: 3))
        XCTAssertEqual(model.confirmationSelection("review"), review.selection)
        XCTAssertNil(model.confirmationSelection("other"))
    }

    func testUntickedEmailIsLeftOutOfTheAction() async throws {
        let runs = ReviewRuns()
        let model = await reviewing(runs)
        model.toggleReview("m2")
        XCTAssertEqual(model.review?.selection, ParleyConfirmationSelection(selected: 2, total: 3))
        model.resolveConfirmation("review", approved: true)
        XCTAssertNil(model.review)
        await waitFor { await runs.ids.count == 1 }
        let ran = await runs.ids
        XCTAssertEqual(ran, [["m1", "m3"]])
    }

    func testStopDeclinesTheReview() async {
        let runs = ReviewRuns()
        let model = await reviewing(runs)
        model.stop()
        XCTAssertNil(model.review)
        await model.settled()
        let ran = await runs.ids
        XCTAssertEqual(ran, [])
    }

    func testNewChatDeclinesTheReview() async {
        let runs = ReviewRuns()
        let model = await reviewing(runs)
        model.newChat()
        XCTAssertNil(model.review)
        let ran = await runs.ids
        XCTAssertEqual(ran, [])
    }

    func testCancelReviewDeclinesIt() async {
        let runs = ReviewRuns()
        let model = await reviewing(runs)
        model.cancelReview()
        XCTAssertNil(model.review)
        await model.settled()
        let ran = await runs.ids
        XCTAssertEqual(ran, [])
        XCTAssertTrue(model.transcript.items.contains { if case .confirmation(_, .cancelled) = $0 { true } else { false } })
    }

    func testMissingEmailDropsOutOfTheReview() async throws {
        let model = await reviewing(ReviewRuns())
        backend.messages[MessageID("m2")] = nil
        await model.refreshSourceRows()
        XCTAssertEqual(model.review?.rows.map(\.id), ["m1", "m3"])
        XCTAssertEqual(model.review?.selection, ParleyConfirmationSelection(selected: 2, total: 2))
    }

    /// An email that left its folder while the card waited (filed on another device) is never
    /// changed, even when nothing refreshed the review before the approval.
    func testApprovingSkipsEmailsThatLeftMeanwhile() async {
        let runs = ReviewRuns()
        let model = await reviewing(runs)
        backend.messages[MessageID("m2")] = MessageSummary(
            id: MessageID("m2"), threadID: nil, from: EmailAddress("a@example.com"), subject: "S m2", preview: "",
            smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "Taxes", isDeleted: false, body: "b")
        model.resolveConfirmation("review", approved: true)
        await waitFor { await runs.ids.count == 1 }
        let ran = await runs.ids
        XCTAssertEqual(ran, [["m1", "m3"]])
    }

    func testResolvingAnotherCardKeepsTheReview() async {
        let model = await reviewing(ReviewRuns())
        model.resolveConfirmation("stale", approved: true)
        XCTAssertEqual(model.review?.confirmationID, "review")
    }

    /// Without the mail list (iPhone) the card itself reviews: each message ticked at first, an
    /// unticked one left out of the change, and nothing for the mail list to show.
    func testWithoutTheMailListTheCardReviews() async throws {
        let runs = ReviewRuns()
        let model = await reviewing(runs, reviewsInList: false)
        await waitFor { model.review != nil }
        XCTAssertNil(model.reviewInList)
        XCTAssertEqual(model.isTicked("m2", onCard: "review"), true)
        XCTAssertNil(model.isTicked("m2", onCard: "other"))
        XCTAssertNil(model.isTicked("m9", onCard: "review"))
        model.toggleReview("m2")
        XCTAssertEqual(model.isTicked("m2", onCard: "review"), false)
        XCTAssertEqual(model.confirmationSelection("review"), ParleyConfirmationSelection(selected: 2, total: 3))
        model.resolveConfirmation("review", approved: true)
        await waitFor { await runs.ids.count == 1 }
        let ran = await runs.ids
        XCTAssertEqual(ran, [["m1", "m3"]])
    }

    func testTheMailListShowsItsOwnReview() async {
        let model = await reviewing(ReviewRuns())
        XCTAssertEqual(model.reviewInList?.confirmationID, "review")
        model.stop()
    }

    // MARK: Writing while a card waits

    /// Writing while a card waits answers it: Send shows instead of Stop, nothing is changed,
    /// the model hears that the user replied instead, and the message is asked next.
    func testWritingWhileACardWaitsRepliesInsteadOfApproving() async throws {
        let runs = ReviewRuns()
        seed(["m1", "m2", "m3"])
        let turns = TurnsModel([.call("archive"), .reply("Here is the corrected list.")])
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .success(turns) }, store: .temporary(for: self),
                                   activity: AgentAppActivity(), backgroundTask: .none)
        model.extraTools = { _ in [ReviewChangeTool(runs: runs)] }
        model.attach(backend: backend)
        model.send("Archive the newsletters")
        await waitFor { model.isAwaitingApproval }
        XCTAssertTrue(model.transcript.isAwaitingConfirmation)

        model.send("Not the one from Ana")
        XCTAssertEqual(model.draft, "")
        XCTAssertFalse(model.isAwaitingApproval, "the card is answered at once")
        await waitFor { model.transcript.items.contains { if case .user(_, "Not the one from Ana") = $0 { true } else { false } } }
        await waitFor { !model.transcript.isResponding }
        await model.settled()

        let ran = await runs.ids
        XCTAssertEqual(ran, [], "nothing changes")
        XCTAssertTrue(model.transcript.items.contains { if case .confirmation(_, .cancelled) = $0 { true } else { false } })
        let texts = model.transcript.items.compactMap { if case let .assistant(_, text, _) = $0 { text } else { nil } }
        XCTAssertEqual(texts, ["Here is the corrected list."], "the replied-to turn says nothing more")
        let asked = await turns.state.lastMessages
        XCTAssertEqual(asked.last, .user("Not the one from Ana"))
        let declined = asked.compactMap { if case let .tool(_, "archive", content) = $0 { content } else { nil } }
        XCTAssertEqual(declined.count, 1)
        XCTAssertTrue(declined[0].contains("instead of approving"), declined[0])
    }

    /// Without a card waiting, a message sent while a reply comes in is refused, as before.
    func testWritingWhileAReplyRunsStillWaits() async {
        let turns = TurnsModel([.waitForStop])
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .success(turns) }, store: .temporary(for: self),
                                   activity: AgentAppActivity(), backgroundTask: .none)
        model.attach(backend: backend)
        model.send("First")
        await waitFor { model.transcript.isResponding }
        model.draft = "Second"
        model.send("Second")
        XCTAssertEqual(model.draft, "Second")
        XCTAssertFalse(model.isAwaitingApproval)
        model.stop()
        await model.settled()
    }

    func testBannerText() {
        let rows = (1...17).map { MessageRowModel(message: MessageSummary(
            id: MessageID("m\($0)"), threadID: nil, from: EmailAddress("a@example.com"), subject: "S", preview: "",
            smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX", isDeleted: false, body: "b")) }
        let markRead = AskMailReview(confirmationID: "c", approveTitle: "Mark as read", rows: rows)
        XCTAssertEqual(markRead.bannerText, "Ask Mail · 17 emails to mark as read")
        let delete = AskMailReview(confirmationID: "c", approveTitle: "Delete", rows: Array(rows.prefix(1)))
        XCTAssertEqual(delete.bannerText, "Ask Mail · 1 email to delete")
    }

    // MARK: Messages shown in the mail list

    private func showing(_ tool: ShowListTool = ShowListTool(), reviewsInList: Bool = true) async -> AgentChatModel {
        seed(["m1", "m2", "m3"])
        let turns = TurnsModel([.call("show_list")])
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .success(turns) }, store: .temporary(for: self),
                                   activity: AgentAppActivity(), backgroundTask: .none)
        model.reviewsInList = reviewsInList
        model.extraTools = { _ in [tool, ReviewChangeTool(runs: ReviewRuns())] }
        model.attach(backend: backend)
        model.send("Which can I clean up?")
        await waitFor { !model.transcript.isResponding && !model.transcript.items.isEmpty }
        await model.settled()
        return model
    }

    /// On the Mac, messages Ask Mail shows go to the mail list, Gmail-style.
    func testShownMessagesGoToTheMailList() async throws {
        let model = await showing()
        await waitFor { model.shownList != nil }
        let list = try XCTUnwrap(model.shownList)
        XCTAssertEqual(list.rows.map(\.id), ["m1", "m2", "m3"])
        XCTAssertEqual(list.bannerText, "Ask Mail · Cleanup candidates · 3 emails")
    }

    /// One message, or a reply's numbered sources, stay in the chat.
    func testOneMessageOrSourcesStayInTheChat() async {
        let one = await showing(ShowListTool(ids: ["m1"]))
        XCTAssertNil(one.shownList)
        let sources = await showing(ShowListTool(numbered: true))
        XCTAssertNil(sources.shownList)
    }

    func testShownListIsOffWithoutReviewsInList() async {
        let model = await showing(reviewsInList: false)
        XCTAssertNil(model.shownList)
    }

    func testClosingOrANewChatClearsTheShownList() async {
        let model = await showing()
        await waitFor { model.shownList != nil }
        model.closeShownList()
        XCTAssertNil(model.shownList)
        model.showInList(MailMessagesBlock(title: "Again", rows: ["m1", "m2"].map { .init(id: $0, sender: "A", subject: "S", date: nil, unread: true) }))
        await waitFor { model.shownList != nil }
        XCTAssertEqual(model.shownList?.rows.count, 2)
        model.newChat()
        XCTAssertNil(model.shownList)
    }

    /// An approved change ends the list it was made from; a cancelled one goes back to it.
    func testAnApprovedChangeEndsTheShownList() async {
        let runs = ReviewRuns()
        let model = await reviewing(runs)
        model.showInList(MailMessagesBlock(title: "Found", rows: ["m1", "m2"].map { .init(id: $0, sender: "A", subject: "S", date: nil, unread: true) }))
        await waitFor { model.shownList != nil }
        model.resolveConfirmation("review", approved: true)
        XCTAssertNil(model.shownList)
    }

    func testACancelledChangeKeepsTheShownList() async {
        let model = await reviewing(ReviewRuns())
        model.showInList(MailMessagesBlock(title: "Found", rows: ["m1", "m2"].map { .init(id: $0, sender: "A", subject: "S", date: nil, unread: true) }))
        await waitFor { model.shownList != nil }
        model.cancelReview()
        XCTAssertNotNil(model.shownList)
    }

    /// While the mail list shows Ask Mail's messages, they are what "these" means to the chat.
    func testTheShownListIsTheChatsScope() async throws {
        let model = await showing()
        await waitFor { model.shownList != nil }
        let scope = MailAgentScreenContext.shownList(try XCTUnwrap(model.shownList))
        XCTAssertEqual(scope.kind, .list)
        XCTAssertEqual(scope.title, "Ask Mail · Cleanup candidates")
        XCTAssertEqual(scope.messageIDs, ["m1", "m2", "m3"])
    }

    /// In the chat a list that moved to the mail list is one line; sources and single
    /// messages keep their rows.
    func testTheChatSaysWhereAListWent() {
        let rows = ["m1", "m2"].map { MailMessagesBlock.Row(id: $0, sender: "A", subject: "S", date: nil, unread: true) }
        XCTAssertTrue(AgentChatView.listsInMail(MailMessagesBlock(title: "", rows: rows), reviewsInList: true))
        XCTAssertFalse(AgentChatView.listsInMail(MailMessagesBlock(title: "", rows: rows), reviewsInList: false))
        XCTAssertFalse(AgentChatView.listsInMail(MailMessagesBlock(title: "", rows: rows, numbered: true), reviewsInList: true))
        XCTAssertFalse(AgentChatView.listsInMail(MailMessagesBlock(title: "", rows: Array(rows.prefix(1))), reviewsInList: true))
    }

    /// New chat puts the cursor in the composer, ready to type.
    func testNewChatAsksForTheComposer() async {
        let model = await reviewing(ReviewRuns())
        let before = model.composerFocusRequest
        model.newChat()
        XCTAssertEqual(model.composerFocusRequest, before + 1)
    }

    // MARK: Ticking shown messages

    /// Shown messages start ticked; unticked ones aren't what "these" means to the chat.
    func testUntickedShownMessagesLeaveTheScope() async throws {
        let model = await showing()
        await waitFor { model.shownList != nil }
        XCTAssertEqual(model.shownList?.selected, ["m1", "m2", "m3"])
        model.toggleShown("m2")
        let list = try XCTUnwrap(model.shownList)
        XCTAssertEqual(list.orderedSelection, ["m1", "m3"])
        XCTAssertEqual(MailAgentScreenContext.shownList(list).messageIDs, ["m1", "m3"])
    }

    /// A change proposed on shown messages keeps the user's unticks in its review.
    func testAReviewKeepsTheShownUnticks() async throws {
        let model = await reviewingAfterShowing(untick: "m2")
        let review = try XCTUnwrap(model.review)
        XCTAssertEqual(review.rows.map(\.id), ["m1", "m2", "m3"])
        XCTAssertEqual(review.orderedSelection, ["m1", "m3"])
    }

    private func reviewingAfterShowing(untick id: String) async -> AgentChatModel {
        seed(["m1", "m2", "m3"])
        let turns = TurnsModel([.call("show_list"), .call("archive")])
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .success(turns) }, store: .temporary(for: self),
                                   activity: AgentAppActivity(), backgroundTask: .none)
        model.reviewsInList = true
        model.extraTools = { _ in [ShowListTool(), ReviewChangeTool(runs: ReviewRuns())] }
        model.attach(backend: backend)
        model.send("Which can I clean up?")
        await waitFor { !model.transcript.isResponding && !model.transcript.items.isEmpty }
        await model.settled()
        await waitFor { model.shownList != nil }
        model.toggleShown(id)
        model.send("Archive these")
        await waitFor { model.review != nil }
        return model
    }

    /// The answered card says how many were approved, not how many were proposed.
    func testTheAnsweredCardKeepsTheApprovedMessages() async throws {
        let model = await reviewing(ReviewRuns())
        model.toggleReview("m2")
        model.resolveConfirmation("review", approved: true)
        let card = model.transcript.items.compactMap { if case let .confirmation(card, _) = $0 { card } else { nil } }.last
        XCTAssertEqual(card?.reviewMessageIDs, ["m1", "m3"])
    }
}
