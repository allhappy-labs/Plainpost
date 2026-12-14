@testable import PlainpostAgent
import PlainpostAI
import XCTest

final class OpenRouterStreamParserTests: XCTestCase {
    private func feed(_ lines: [String]) throws -> (events: [OpenRouterStreamParser.Event], parser: OpenRouterStreamParser) {
        var parser = OpenRouterStreamParser()
        var events: [OpenRouterStreamParser.Event] = []
        for line in lines { events += try parser.consume(line: line) }
        return (events, parser)
    }

    func testTextDeltasAndDone() throws {
        let (events, parser) = try feed([
            #"data: {"choices":[{"delta":{"content":"Hel"}}]}"#,
            "",
            #"data: {"choices":[{"delta":{"content":"lo"},"finish_reason":"stop"}]}"#,
            "data: [DONE]",
        ])
        XCTAssertEqual(events, [.text("Hel"), .text("lo"), .done])
        XCTAssertEqual(parser.finish().text, "Hello")
        XCTAssertEqual(parser.finish().finishReason, "stop")
    }

    func testProcessingCommentsAndBlankLinesAreIgnored() throws {
        let (events, _) = try feed([": OPENROUTER PROCESSING", "", ": OPENROUTER PROCESSING"])
        XCTAssertEqual(events, [])
    }

    func testFragmentedParallelToolCallsAreReassembledByIndex() throws {
        let (_, parser) = try feed([
            #"data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"search_mail","arguments":""}}]}}]}"#,
            #"data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"list_accounts","arguments":"{}"}}]}}]}"#,
            #"data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"query\":"}}]}}]}"#,
            #"data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"from:slack\"}"}}]}}]}"#,
            #"data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}]}"#,
            "data: [DONE]",
        ])
        let result = parser.finish()
        XCTAssertEqual(result.finishReason, "tool_calls")
        XCTAssertEqual(result.toolCalls, [
            AgentToolCall(id: "call_a", name: "search_mail", argumentsJSON: #"{"query":"from:slack"}"#),
            AgentToolCall(id: "call_b", name: "list_accounts", argumentsJSON: "{}"),
        ])
    }

    func testMidStreamErrorThrowsTypedError() {
        var parser = OpenRouterStreamParser()
        XCTAssertThrowsError(try parser.consume(line: #"data: {"error":{"code":429,"message":"Rate limited"}}"#)) { error in
            XCTAssertEqual((error as? RemoteAIError)?.reason, .requestFailed(status: 429, message: "Rate limited"))
        }
    }

    func testReasoningDeltasAreNotShown() throws {
        let (events, parser) = try feed([#"data: {"choices":[{"delta":{"reasoning":"thinking…","content":""}}]}"#])
        XCTAssertEqual(events, [])
        XCTAssertEqual(parser.finish().text, "")
    }

    func testMissingToolCallIDGetsAStableFallback() throws {
        let (_, parser) = try feed([
            #"data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"list_accounts","arguments":"{}"}}]}}]}"#,
        ])
        XCTAssertEqual(parser.finish().toolCalls.first?.id, "call_0")
    }

    func testARepeatedNameFragmentIsNotDoubled() throws {
        let (_, parser) = try feed([
            #"data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"search_mail","arguments":""}}]}}]}"#,
            #"data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"search_mail","arguments":"{}"}}]}}]}"#,
        ])
        XCTAssertEqual(parser.finish().toolCalls.first?.name, "search_mail")
    }
}
