import ParleyCore
import XCTest

final class ParleyTranscriptTests: XCTestCase {
    private func transcript(_ events: [ParleyEvent]) -> ParleyTranscript {
        var transcript = ParleyTranscript()
        events.forEach { transcript.apply($0) }
        return transcript
    }

    func testUserMessageStartsAResponse() {
        let t = transcript([.userMessage(id: "u1", text: "Hey")])
        XCTAssertEqual(t.items, [.user(id: "u1", text: "Hey")])
        XCTAssertTrue(t.isResponding)
    }

    /// A turn waits for the user while its card is pending; answered, or with the turn over, it doesn't.
    func testAwaitingConfirmationWhileACardIsPending() {
        let card = ParleyConfirmation(id: "c1", title: "Delete?", detail: "", approveTitle: "Delete", cancelTitle: "Cancel", isDestructive: true)
        XCTAssertFalse(transcript([.userMessage(id: "u", text: "Hey")]).isAwaitingConfirmation)
        XCTAssertTrue(transcript([.userMessage(id: "u", text: "Hey"), .confirmationRequested(card)]).isAwaitingConfirmation)
        XCTAssertFalse(transcript([.userMessage(id: "u", text: "Hey"), .confirmationRequested(card),
                                   .confirmationResolved(id: "c1", approved: false)]).isAwaitingConfirmation)
        XCTAssertFalse(transcript([.userMessage(id: "u", text: "Hey"), .confirmationRequested(card), .turnFinished]).isAwaitingConfirmation)
    }

    /// A card's host block is saved with it; cards saved before it load without one.
    func testConfirmationDetailBlockRoundTrips() throws {
        var card = ParleyConfirmation(id: "c1", title: "Delete?", detail: "", approveTitle: "Delete", cancelTitle: "Cancel", isDestructive: true)
        card.detailBlock = ParleyBlock(id: "b", kind: "k", payload: Data("{}".utf8))
        let decoded = try JSONDecoder().decode(ParleyConfirmation.self, from: JSONEncoder().encode(card))
        XCTAssertEqual(decoded, card)
        let old = #"{"id":"c1","title":"T","detail":"","approveTitle":"A","cancelTitle":"C","isDestructive":false}"#
        XCTAssertNil(try JSONDecoder().decode(ParleyConfirmation.self, from: Data(old.utf8)).detailBlock)
    }

    func testTextDeltasAppendToOneStreamingAssistantItem() {
        let t = transcript([
            .userMessage(id: "u1", text: "Hey"),
            .textDelta(id: "a1", text: "Hi"),
            .textDelta(id: "a1", text: " there"),
        ])
        XCTAssertEqual(t.items.last, .assistant(id: "a1", text: "Hi there", isStreaming: true))
    }

    func testToolLifecycleUpdatesTheSameRow() {
        let call = ParleyToolCall(id: "t1", name: "search", title: "Searching", argumentsJSON: #"{"q":"x"}"#)
        let t = transcript([
            .toolStarted(call),
            .toolFinished(id: "t1", state: .succeeded(summary: "6 results", detail: "→ 6")),
        ])
        XCTAssertEqual(t.items, [.tool(call, state: .succeeded(summary: "6 results", detail: "→ 6"))])
    }

    /// A step's details block lands on its row, whether the row finished or still runs, and an
    /// unknown step ignores it.
    func testToolDetailSetsTheStepsBlock() {
        let call = ParleyToolCall(id: "t1", name: "read_message", title: "Reading message", argumentsJSON: #"{"message_id":"m1"}"#)
        let block = ParleyBlock(id: "b1", kind: "list", payload: Data("[]".utf8))
        var withBlock = call
        withBlock.detailBlock = block
        let finished = transcript([
            .toolStarted(call),
            .toolFinished(id: "t1", state: .succeeded(summary: "Hello", detail: "")),
            .toolDetail(id: "t1", block: block),
            .toolDetail(id: "missing", block: block),
        ])
        XCTAssertEqual(finished.items, [.tool(withBlock, state: .succeeded(summary: "Hello", detail: ""))])
        let running = transcript([.toolStarted(call), .toolDetail(id: "t1", block: block)])
        XCTAssertEqual(running.items, [.tool(withBlock, state: .running)])
    }

    /// A transcript saved before steps had a details block still reads, with none.
    func testATranscriptSavedBeforeDetailBlocksStillDecodes() throws {
        let saved = #"""
        {"isResponding":false,"items":[{"tool":{"_0":{"id":"t1","name":"read_message","title":"Reading message",
        "argumentsJSON":"{}","doneTitle":"Read message"},"state":{"succeeded":{"summary":"Hello","detail":""}}}}]}
        """#
        let decoded = try JSONDecoder().decode(ParleyTranscript.self, from: Data(saved.utf8))
        let call = ParleyToolCall(id: "t1", name: "read_message", title: "Reading message", argumentsJSON: "{}", doneTitle: "Read message")
        XCTAssertEqual(decoded.items, [.tool(call, state: .succeeded(summary: "Hello", detail: ""))])
        XCTAssertNil(call.detailBlock)

        var withBlock = call
        withBlock.detailBlock = ParleyBlock(id: "b1", kind: "list", payload: Data("[]".utf8))
        let roundTrip = ParleyTranscript(items: [.tool(withBlock, state: .running)])
        XCTAssertEqual(try JSONDecoder().decode(ParleyTranscript.self, from: JSONEncoder().encode(roundTrip)), roundTrip)
    }

    func testUnknownToolFinishAndRepeatedConfirmationAreIgnored() {
        let confirmation = ParleyConfirmation(id: "c1", title: "Delete 6?", detail: "", approveTitle: "Delete",
                                              cancelTitle: "Cancel", isDestructive: true)
        let t = transcript([
            .toolFinished(id: "missing", state: .failed(message: "x")),
            .confirmationRequested(confirmation),
            .confirmationResolved(id: "c1", approved: false),
            .confirmationResolved(id: "c1", approved: true),
        ])
        XCTAssertEqual(t.items, [.confirmation(confirmation, state: .cancelled)])
    }

    func testTurnFinishedStopsStreamingAndCancelsPendingConfirmations() {
        let confirmation = ParleyConfirmation(id: "c1", title: "Send?", detail: "", approveTitle: "Send",
                                              cancelTitle: "Cancel", isDestructive: false)
        let call = ParleyToolCall(id: "t1", name: "read", title: "Reading", argumentsJSON: "{}")
        let t = transcript([
            .userMessage(id: "u1", text: "Go"),
            .textDelta(id: "a1", text: "Partial"),
            .toolStarted(call),
            .confirmationRequested(confirmation),
            .turnFinished,
        ])
        XCTAssertFalse(t.isResponding)
        XCTAssertTrue(t.items.contains(.assistant(id: "a1", text: "Partial", isStreaming: false)))
        XCTAssertTrue(t.items.contains(.confirmation(confirmation, state: .cancelled)))
        XCTAssertTrue(t.items.contains(.tool(call, state: .cancelled(message: "Stopped"))))
    }

    func testBlocksUndoScopeAndErrorsAppendInOrder() {
        let block = ParleyBlock(id: "b1", kind: "list", payload: Data("[]".utf8))
        let undo = ParleyUndo(id: "u1", label: "Archived 6", expiresAt: Date(timeIntervalSince1970: 10))
        let error = ParleyError(id: "e1", title: "Bad key", detail: "401", actions: [ParleyAction(id: "settings", title: "Open Settings")])
        let t = transcript([
            .block(block),
            .undoOffered(undo),
            .undoResolved(id: "u1", state: .used),
            .scopeChanged(id: "s1", title: "All mail"),
            .failed(error),
        ])
        XCTAssertEqual(t.items, [
            .block(block),
            .undo(undo, state: .used),
            .scopeDivider(id: "s1", title: "All mail"),
            .error(error),
        ])
        XCTAssertFalse(t.isResponding)
    }

    func testTranscriptRoundTripsThroughJSON() throws {
        let t = transcript([.userMessage(id: "u1", text: "Hey"), .textDelta(id: "a1", text: "Hi"), .turnFinished])
        let decoded = try JSONDecoder().decode(ParleyTranscript.self, from: JSONEncoder().encode(t))
        XCTAssertEqual(decoded, t)
    }
}

extension ParleyTranscriptTests {
    private func twoTurns() -> ParleyTranscript {
        var t = ParleyTranscript()
        t.apply(.userMessage(id: "u1", text: "Find invoices"))
        t.apply(.textDelta(id: "a1", text: "Looking."))
        t.apply(.toolStarted(ParleyToolCall(id: "t1", name: "search", title: "Searching", argumentsJSON: "{}")))
        t.apply(.toolFinished(id: "t1", state: .succeeded(summary: "2 results", detail: "")))
        t.apply(.textDelta(id: "a1-1", text: "Found two."))
        t.apply(.turnFinished)
        t.apply(.userMessage(id: "u2", text: "Thanks"))
        t.apply(.textDelta(id: "a2", text: "Any time."))
        t.apply(.turnFinished)
        return t
    }

    /// Copy takes the whole reply as read: its texts in order, without the steps between them.
    func testReplyTextJoinsTheTurnsTextWithoutItsSteps() {
        let t = twoTurns()
        XCTAssertEqual(t.replyText(containing: "a1-1"), "Looking.\n\nFound two.")
        XCTAssertEqual(t.replyText(containing: "a1"), "Looking.\n\nFound two.")
        XCTAssertEqual(t.replyText(containing: "a2"), "Any time.")
        XCTAssertEqual(t.replyText(containing: "nope"), "")
    }

    func testTheLastReplyIsKnownOnlyOnceItHasFinished() {
        var t = twoTurns()
        XCTAssertEqual(t.lastReplyItemID, "a2")
        t.apply(.userMessage(id: "u3", text: "Archive them"))
        XCTAssertNil(t.lastReplyItemID, "nothing while the next reply is coming")
        t.apply(.toolStarted(ParleyToolCall(id: "t2", name: "archive", title: "Archiving", argumentsJSON: "{}")))
        t.apply(.turnFinished)
        XCTAssertNil(t.lastReplyItemID, "a turn with only steps has no text to copy")
    }

    /// A host can rewrite a finished reply's text; other items and unknown IDs stay as they are.
    func testReplacingAnAnswersText() {
        var t = twoTurns()
        t.replaceAssistantText(id: "a2", with: "Any time!")
        XCTAssertEqual(t.replyText(containing: "a2"), "Any time!")
        let before = t
        t.replaceAssistantText(id: "u1", with: "Not a reply")
        t.replaceAssistantText(id: "nope", with: "Nothing")
        XCTAssertEqual(t, before)
    }

    /// A running turn waits for text after the question and after each step, not while text
    /// comes in, a confirmation waits for the user, or once the turn is over.
    func testWaitingForTextFollowsTheTurn() {
        let call = ParleyToolCall(id: "t1", name: "search", title: "Searching", argumentsJSON: "{}")
        let confirmation = ParleyConfirmation(id: "c", title: "Archive?", detail: "", approveTitle: "Archive",
                                              cancelTitle: "Cancel", isDestructive: false)
        XCTAssertFalse(transcript([]).isWaitingForText)
        XCTAssertTrue(transcript([.userMessage(id: "u", text: "Hey")]).isWaitingForText)
        XCTAssertTrue(transcript([.userMessage(id: "u", text: "Hey"), .toolStarted(call)]).isWaitingForText)
        XCTAssertTrue(transcript([.userMessage(id: "u", text: "Hey"), .textDelta(id: "a", text: "  ")]).isWaitingForText)
        XCTAssertFalse(transcript([.userMessage(id: "u", text: "Hey"), .textDelta(id: "a", text: "Hi")]).isWaitingForText)
        XCTAssertTrue(transcript([.userMessage(id: "u", text: "Hey"), .textDelta(id: "a", text: "Hi"), .toolStarted(call)]).isWaitingForText,
                      "back to work after some text")
        XCTAssertFalse(transcript([.userMessage(id: "u", text: "Hey"), .confirmationRequested(confirmation)]).isWaitingForText)
        XCTAssertFalse(transcript([.userMessage(id: "u", text: "Hey"), .textDelta(id: "a", text: "Hi"), .turnFinished]).isWaitingForText)
        XCTAssertFalse(transcript([.userMessage(id: "u", text: "Hey"), .failed(ParleyError(id: "e", title: "No", detail: ""))]).isWaitingForText)
    }

    /// Cards saved before they could carry the emails to review still load.
    func testAConfirmationSavedWithoutReviewIDsDecodes() throws {
        let json = #"{"id":"c","title":"Delete 6?","detail":"","approveTitle":"Delete","cancelTitle":"Cancel","isDestructive":true}"#
        let card = try JSONDecoder().decode(ParleyConfirmation.self, from: Data(json.utf8))
        XCTAssertNil(card.reviewMessageIDs)
    }

    func testReviewIDsRoundTrip() throws {
        let card = ParleyConfirmation(id: "c", title: "Archive 2?", detail: "", approveTitle: "Archive", cancelTitle: "Cancel",
                                      isDestructive: false, reviewMessageIDs: ["m1", "m2"])
        XCTAssertEqual(try JSONDecoder().decode(ParleyConfirmation.self, from: JSONEncoder().encode(card)), card)
    }

    /// An approved review card keeps the messages it was approved for.
    func testAReviewCardCanBeNarrowed() {
        var t = ParleyTranscript()
        t.apply(.confirmationRequested(ParleyConfirmation(id: "c", title: "Delete 3?", detail: "", approveTitle: "Delete", cancelTitle: "Cancel",
                                                          isDestructive: true, reviewMessageIDs: ["a", "b", "c"])))
        t.narrowConfirmation(id: "c", to: ["a", "c"])
        guard case let .confirmation(card, _)? = t.items.last else { return XCTFail("no card") }
        XCTAssertEqual(card.reviewMessageIDs, ["a", "c"])
    }
}
