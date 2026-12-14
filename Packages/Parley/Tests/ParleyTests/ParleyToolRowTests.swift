@testable import Parley
import ParleyCore
import XCTest

final class ParleyToolRowTests: XCTestCase {
    private let show = ParleyToolCall(id: "t", name: "show_messages", title: "Showing messages", argumentsJSON: "{}",
                                      systemImage: "list.bullet.rectangle", doneTitle: "Showed messages",
                                      failedTitle: "Couldn't show messages")

    func testTheLineSaysWhatTheStepIsDoingOrDid() {
        XCTAssertEqual(ParleyToolRow.line(show, .running), "Showing messages")
        XCTAssertEqual(ParleyToolRow.line(show, .succeeded(summary: "5 shown", detail: "")), "Showed messages · 5 shown")
        XCTAssertEqual(ParleyToolRow.line(show, .succeeded(summary: "", detail: "")), "Showed messages")
        XCTAssertEqual(ParleyToolRow.line(show, .cancelled(message: "Stopped")), "Showing messages · Stopped")
    }

    /// A failure reads as a short human line; the technical message is only in the details.
    func testAFailureShowsTheHumanLineNotTheRawError() {
        let failed = ParleyToolState.failed(message: "These IDs did not come from an earlier tool result: m7")
        XCTAssertEqual(ParleyToolRow.line(show, failed), "Couldn't show messages")
        XCTAssertEqual(ParleyToolRow.resultLine(failed)?.value, "These IDs did not come from an earlier tool result: m7")
    }

    func testAToolWithoutDoneOrFailedTitlesFallsBackToItsTitle() {
        let plain = ParleyToolCall(id: "t", name: "x", title: "Searching", argumentsJSON: "{}")
        XCTAssertNil(plain.systemImage)
        XCTAssertEqual(ParleyToolRow.line(plain, .succeeded(summary: "3", detail: "")), "Searching · 3")
        XCTAssertEqual(ParleyToolRow.line(plain, .failed(message: "Offline")), "Searching failed")
    }

    /// Details read as labelled lines: ID lists as a count with their short IDs, plain strings
    /// without quotes, long values cut short.
    func testArgumentsReadAsLabelledLines() {
        let query = String(repeating: "deposit ", count: 20)
        let json = #"{"message_ids":["m1","m2","m3","m4","m5","m6","m7"],"title":"Orders","limit":10,"query":""# + query + #""}"#
        let lines = ParleyToolRow.argumentLines(json)
        XCTAssertEqual(lines.map(\.label), ["Limit", "Messages", "Query", "Title"])
        XCTAssertEqual(lines.map(\.value), ["10", "7 messages: m1, m2, m3, m4, m5, m6, …",
                                            String(query.prefix(80)) + "…", "Orders"])
        XCTAssertEqual(lines.map(\.isCode), [true, false, false, false])
    }

    func testOneIDReadsAsItselfAndOddArgumentsStillShow() {
        XCTAssertEqual(ParleyToolRow.argumentLines(#"{"message_id":"m3"}"#), [.init(label: "Message", value: "m3", isCode: true)])
        XCTAssertEqual(ParleyToolRow.argumentLines(#"{"message_ids":["m3"]}"#), [.init(label: "Messages", value: "1 message: m3", isCode: false)])
        XCTAssertEqual(ParleyToolRow.argumentLines(#"{"flag":true,"due":null}"#),
                       [.init(label: "Due", value: "none", isCode: true), .init(label: "Flag", value: "true", isCode: true)])
        XCTAssertEqual(ParleyToolRow.argumentLines("{}"), [])
        XCTAssertEqual(ParleyToolRow.argumentLines("not json"), [.init(label: "Arguments", value: "not json", isCode: true)])
    }

    /// With a block showing the messages, the ID arguments leave the details; the rest stay.
    func testOmittingIDsLeavesTheOtherArguments() {
        let json = #"{"message_id":"m21","message_ids":["m1"],"offset":4000,"query":"venue"}"#
        XCTAssertEqual(ParleyToolRow.argumentLines(json, omittingIDs: true).map(\.label), ["Offset", "Query"])
        XCTAssertEqual(ParleyToolRow.argumentLines(json).map(\.label), ["Message", "Messages", "Offset", "Query"])
    }

    func testTheResultLineIsTheSummaryDetail() {
        XCTAssertEqual(ParleyToolRow.resultLine(.succeeded(summary: "5", detail: "query: venue")), .init(label: "Result", value: "query: venue", isCode: false))
        XCTAssertNil(ParleyToolRow.resultLine(.succeeded(summary: "5", detail: "")))
        XCTAssertNil(ParleyToolRow.resultLine(.running))
        XCTAssertEqual(ParleyToolRow.resultLine(.cancelled(message: "Cancelled"))?.value, "Cancelled")
    }

    /// Consecutive steps fold into one row, which keeps its first step's ID and spaces as it;
    /// text or a block between steps starts a new run.
    func testConsecutiveStepsFoldIntoOneRow() {
        let second = ParleyToolCall(id: "t2", name: "x", title: "X", argumentsJSON: "{}")
        let third = ParleyToolCall(id: "t3", name: "y", title: "Y", argumentsJSON: "{}")
        let items: [ParleyItem] = [.user(id: "u", text: "Hi"), .tool(show, state: .running), .tool(second, state: .running),
                                   .assistant(id: "a", text: "Let me look", isStreaming: false), .tool(third, state: .running),
                                   .assistant(id: "b", text: "Done", isStreaming: false)]
        let rows = ParleyChatRow.rows(items, showsToolSteps: true)
        XCTAssertEqual(rows.map(\.id), ["u", "tool:t", "a", "tool:t3", "b"])
        XCTAssertEqual(rows[1], .steps([ParleyStep(call: show, state: .running), ParleyStep(call: second, state: .running)]))
        let leads = rows.map(\.lead)
        XCTAssertEqual(ParleyChatSpacing.before(0, in: leads), 0)
        XCTAssertEqual(ParleyChatSpacing.before(1, in: leads), ParleyStyle.turnSpacing, "a question has room under it")
        XCTAssertEqual(ParleyChatSpacing.before(2, in: leads), ParleyStyle.spacing)
    }

    /// Without step rows, the steps take no row and leave no gap: the answer sits under the
    /// question as if they weren't there.
    func testHiddenToolRowsLeaveNoGap() {
        let items: [ParleyItem] = [.user(id: "u", text: "Hi"), .tool(show, state: .running),
                                   .tool(ParleyToolCall(id: "t2", name: "x", title: "X", argumentsJSON: "{}"), state: .running),
                                   .assistant(id: "a", text: "Done", isStreaming: false),
                                   .user(id: "u2", text: "More?")]
        let visible = ParleyChatRow.rows(items, showsToolSteps: false).map(\.lead)
        XCTAssertEqual(visible.map(\.id), ["u", "a", "u2"])
        XCTAssertEqual(ParleyChatSpacing.before(1, in: visible), ParleyStyle.turnSpacing, "as under the question, with no steps")
        XCTAssertEqual(ParleyChatSpacing.before(2, in: visible), ParleyStyle.turnSpacing)
        XCTAssertEqual(ParleyChatSpacing.thinking(after: .user(id: "u", text: "Hi")), ParleyStyle.turnSpacing)
        XCTAssertEqual(ParleyChatSpacing.thinking(after: .assistant(id: "a", text: "Done", isStreaming: true)), ParleyStyle.spacing)
    }

    /// "Thinking…" shows on its own line while a turn waits for text and the last row isn't a
    /// run of steps: that run's line says what is happening instead.
    func testThinkingShowsWhileNoRunIsLast() {
        let asked: [ParleyEvent] = [.userMessage(id: "u", text: "Hey")]
        func transcript(_ events: [ParleyEvent]) -> ParleyTranscript {
            var t = ParleyTranscript(); events.forEach { t.apply($0) }; return t
        }
        XCTAssertTrue(ParleyChatSpacing.showsThinking(transcript(asked), showsToolSteps: true))
        let running = transcript(asked + [.toolStarted(show)])
        XCTAssertFalse(ParleyChatSpacing.showsThinking(running, showsToolSteps: true))
        XCTAssertTrue(ParleyChatSpacing.showsThinking(running, showsToolSteps: false))
        let done = transcript(asked + [.toolStarted(show), .toolFinished(id: "t", state: .succeeded(summary: "5", detail: ""))])
        XCTAssertFalse(ParleyChatSpacing.showsThinking(done, showsToolSteps: true), "the run's line says Thinking…")
        let toldThenDone = transcript(asked + [.toolStarted(show), .toolFinished(id: "t", state: .succeeded(summary: "5", detail: "")),
                                               .textDelta(id: "a", text: "Let me look further."), .toolStarted(ParleyToolCall(id: "t2", name: "x", title: "X", argumentsJSON: "{}")),
                                               .toolFinished(id: "t2", state: .succeeded(summary: "", detail: ""))])
        XCTAssertFalse(ParleyChatSpacing.showsThinking(toldThenDone, showsToolSteps: true))
    }

    /// A run's line: the running step, "Thinking…" between steps, then what was done.
    func testARunsLineFollowsItsSteps() {
        let read = ParleyToolCall(id: "r", name: "read", title: "Reading message", argumentsJSON: "{}", doneTitle: "Read message")
        let searched = ParleyStep(call: show, state: .succeeded(summary: "5 shown", detail: ""))
        func line(_ steps: [ParleyStep], active: Bool) -> String {
            ParleyStepGroupRow.line(steps, isActive: active, thinkingLabel: "Thinking…")
        }
        XCTAssertEqual(line([ParleyStep(call: show, state: .running)], active: true), "Showing messages…")
        XCTAssertEqual(line([searched], active: true), "Thinking…")
        XCTAssertEqual(line([searched], active: false), "Showed messages · 5 shown", "one step settles to its own line")
        XCTAssertEqual(line([searched, ParleyStep(call: read, state: .running)], active: true), "Reading message…")
        XCTAssertEqual(line([searched, ParleyStep(call: read, state: .succeeded(summary: "", detail: ""))], active: false),
                       "Done thinking · 2 steps")
        XCTAssertEqual(line([searched, ParleyStep(call: read, state: .failed(message: "x"))], active: false),
                       "Done thinking · 2 steps, 1 failed")
        XCTAssertEqual(line([searched, ParleyStep(call: read, state: .cancelled(message: "Stopped"))], active: false),
                       "Stopped · 2 steps")
    }
}
