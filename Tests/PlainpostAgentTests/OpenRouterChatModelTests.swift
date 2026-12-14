@testable import PlainpostAgent
import PlainpostAI
import PlainpostCore
import XCTest

final class OpenRouterChatModelTests: XCTestCase {
    override func tearDown() { SSEStub.reset(); super.tearDown() }

    private func model() -> OpenRouterChatModel {
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [SSEStub.self]
        return OpenRouterChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "test/model"),
                                   session: URLSession(configuration: config), checksToolSupport: false)
    }

    func testRequestBodyCarriesToolsHistoryAndStreaming() throws {
        let body = OpenRouterChatModel.requestBody(
            model: "test/model",
            messages: [.system("S"), .user("U"),
                       .assistant(text: "", toolCalls: [AgentToolCall(id: "c1", name: "list_accounts", argumentsJSON: "{}")]),
                       .tool(callID: "c1", name: "list_accounts", content: "[]")],
            tools: [AgentToolDescriptor(name: "list_accounts", title: "Listing accounts", description: "d",
                                        parameters: ["type": "object", "properties": [:]])]
        )
        XCTAssertEqual(body["stream"] as? Bool, true)
        XCTAssertEqual(body["tool_choice"] as? String, "auto")
        let messages = try XCTUnwrap(body["messages"] as? [[String: Any]])
        XCTAssertEqual(messages.map { $0["role"] as? String }, ["system", "user", "assistant", "tool"])
        XCTAssertEqual(messages[3]["tool_call_id"] as? String, "c1")
        let toolCalls = try XCTUnwrap(messages[2]["tool_calls"] as? [[String: Any]])
        XCTAssertEqual((toolCalls[0]["function"] as? [String: Any])?["name"] as? String, "list_accounts")
        let tools = try XCTUnwrap(body["tools"] as? [[String: Any]])
        XCTAssertEqual((tools[0]["function"] as? [String: Any])?["name"] as? String, "list_accounts")
    }

    func testGreetingStreamsTextWithoutTools() async throws {
        SSEStub.enqueue(status: 200, lines: [
            #"data: {"choices":[{"delta":{"content":"Hi! "}}]}"#,
            #"data: {"choices":[{"delta":{"content":"How can I help?"},"finish_reason":"stop"}]}"#,
            "data: [DONE]",
        ])
        let collected = TextCollector()
        let added = try await model().respond(messages: [.user("Hey")], tools: [], onText: { await collected.add($0) },
                                              executeTool: { _ in XCTFail("no tools"); return "" })
        let text = await collected.text
        XCTAssertEqual(text, "Hi! How can I help?")
        XCTAssertEqual(added, [.assistant(text: "Hi! How can I help?", toolCalls: [])])
    }

    func testToolCallRoundTripThenAnswer() async throws {
        SSEStub.enqueue(status: 200, lines: [
            #"data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"list_accounts","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}"#,
            "data: [DONE]",
        ])
        SSEStub.enqueue(status: 200, lines: [
            #"data: {"choices":[{"delta":{"content":"You have one account."},"finish_reason":"stop"}]}"#,
            "data: [DONE]",
        ])
        let added = try await model().respond(messages: [.user("Accounts?")], tools: [], onText: { _ in },
                                              executeTool: { call in call.name == "list_accounts" ? #"[{"id":"a1"}]"# : "" })
        XCTAssertEqual(added, [
            .assistant(text: "", toolCalls: [AgentToolCall(id: "c1", name: "list_accounts", argumentsJSON: "{}")]),
            .tool(callID: "c1", name: "list_accounts", content: #"[{"id":"a1"}]"#),
            .assistant(text: "You have one account.", toolCalls: []),
        ])
        let second = try XCTUnwrap(SSEStub.requests.last).sseJSONBody()
        XCTAssertEqual((second["messages"] as? [[String: Any]])?.last?["role"] as? String, "tool")
    }

    /// A model still calling tools when the rounds run out is asked once more with tools
    /// switched off, so the turn always ends in an answer instead of in silence.
    func testRunningOutOfRoundsAsksForAnAnswerWithoutTools() async throws {
        let call = #"data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"search_mail","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}"#
        SSEStub.enqueue(status: 200, lines: [call, "data: [DONE]"])
        SSEStub.enqueue(status: 200, lines: [call, "data: [DONE]"])
        SSEStub.enqueue(status: 200, lines: [#"data: {"choices":[{"delta":{"content":"Here is what I found."},"finish_reason":"stop"}]}"#, "data: [DONE]"])
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [SSEStub.self]
        let twoRounds = OpenRouterChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "test/model"),
                                            session: URLSession(configuration: config), maxRounds: 2, checksToolSupport: false)
        let tools = [AgentToolDescriptor(name: "search_mail", title: "Searching", description: "d", parameters: ["type": "object"])]
        let found = String(repeating: "m", count: 800)
        let added = try await twoRounds.respond(messages: [.user("Clean up?")], tools: tools, onText: { _ in }, executeTool: { _ in found })
        XCTAssertEqual(added.last, .assistant(text: "Here is what I found.", toolCalls: []))
        XCTAssertEqual(SSEStub.requests.count, 3)
        let last = try XCTUnwrap(SSEStub.requests.last).sseJSONBody()
        XCTAssertEqual(last["tool_choice"] as? String, "none")
        // What the turn found reaches the model whole, and the prompt to answer comes last.
        let sent = try XCTUnwrap(last["messages"] as? [[String: Any]])
        XCTAssertEqual(sent.last?["role"] as? String, "user")
        XCTAssertEqual(sent.filter { $0["role"] as? String == "tool" }.map { ($0["content"] as? String)?.count }, [800, 800])
    }

    /// Ask Mail's own cap (50 tool calls a turn) is the one that stops a turn, not the rounds.
    func testRoundsOutlastTheToolCallCap() {
        XCTAssertGreaterThan(OpenRouterChatModel.defaultMaxRounds, 50)
    }

    /// An answer followed by a follow-ups call may end with an empty message: the turn was
    /// answered, so that isn't "no answer".
    func testAnEmptyEndAfterTheAnswerIsFine() async throws {
        SSEStub.enqueue(status: 200, lines: [
            #"data: {"choices":[{"delta":{"content":"Here are 11 to clean up.","tool_calls":[{"index":0,"id":"f1","function":{"name":"suggest_followups","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}"#,
            "data: [DONE]",
        ])
        SSEStub.enqueue(status: 200, lines: [#"data: {"choices":[{"delta":{},"finish_reason":"stop"}]}"#, "data: [DONE]"])
        let added = try await model().respond(messages: [.user("Clean up?")], tools: [], onText: { _ in }, executeTool: { _ in "{}" })
        XCTAssertEqual(added.first, .assistant(text: "Here are 11 to clean up.", toolCalls: [AgentToolCall(id: "f1", name: "suggest_followups", argumentsJSON: "{}")]))
    }

    func testHTTPErrorBeforeStreamIsTyped() async {
        SSEStub.enqueue(status: 401, lines: [#"{"error":{"code":401,"message":"No auth credentials found"}}"#])
        do {
            _ = try await model().respond(messages: [.user("x")], tools: [], onText: { _ in }, executeTool: { _ in "" })
            XCTFail("expected failure")
        } catch let error as RemoteAIError {
            XCTAssertEqual(error.failure, .unauthorized)
        } catch { XCTFail("\(error)") }
    }

    func testLengthStopWithNothingSaidIsTruncated() async {
        SSEStub.enqueue(status: 200, lines: [#"data: {"choices":[{"delta":{},"finish_reason":"length"}]}"#, "data: [DONE]"])
        do {
            _ = try await model().respond(messages: [.user("x")], tools: [], onText: { _ in }, executeTool: { _ in "" })
            XCTFail("expected failure")
        } catch {
            XCTAssertEqual((error as? RemoteAIError)?.reason, .truncatedBeforeAnswer)
        }
    }

    func testCancellationDuringStreamStopsWithCancellationError() async throws {
        SSEStub.enqueue(status: 200, lines: [
            #"data: {"choices":[{"delta":{"content":"Hi"}}]}"#,
            #"data: {"choices":[{"delta":{"content":" there"},"finish_reason":"stop"}]}"#,
            "data: [DONE]",
        ])
        let chatModel = model()
        let seenChunks = SeenChunks()
        let task = Task {
            try await chatModel.respond(messages: [.user("Hey")], tools: [], onText: { chunk in
                await seenChunks.add(chunk)
                // Cancel on the last chunk, after the stream has nothing left to await on —
                // the byte stream then drains cleanly with no further suspension point to
                // observe the cancellation, unless `streamOnce`/`respond` check explicitly.
                if await seenChunks.count == 2 { withUnsafeCurrentTask { $0?.cancel() } }
            }, executeTool: { _ in XCTFail("no tools"); return "" })
        }
        do {
            _ = try await task.value
            XCTFail("expected cancellation")
        } catch is CancellationError {
            // expected
        } catch {
            XCTFail("expected CancellationError, got \(error)")
        }
    }

    func testModelWithoutToolSupportFailsFast() async {
        SSEStub.enqueue(status: 200, lines: [
            #"{"data":[{"id":"test/no-tools","supported_parameters":["temperature"]}]}"#,
        ])
        let config = URLSessionConfiguration.ephemeral
        config.protocolClasses = [SSEStub.self]
        let model = OpenRouterChatModel(configuration: RemoteAIConfiguration(apiKey: "k", modelID: "test/no-tools"),
                                        session: URLSession(configuration: config), checksToolSupport: true)
        let tools = [AgentToolDescriptor(name: "list_accounts", title: "Listing accounts", description: "d",
                                         parameters: ["type": "object", "properties": [:]])]
        do {
            _ = try await model.respond(messages: [.user("x")], tools: tools, onText: { _ in }, executeTool: { _ in "" })
            XCTFail("expected failure")
        } catch let error as AgentModelError {
            XCTAssertEqual(error, .toolsUnsupported(model: "test/no-tools"))
        } catch { XCTFail("\(error)") }
    }
}

extension OpenRouterChatModelTests {
    func testAnOpenRouterContextLengthErrorAsksForANewChat() async {
        SSEStub.enqueue(status: 400, lines: [#"{"error":{"code":400,"message":"This endpoint's maximum context length is 8192 tokens. However, you requested about 9000 tokens."}}"#])
        do {
            _ = try await model().respond(messages: [.user("x")], tools: [], onText: { _ in }, executeTool: { _ in "" })
            XCTFail("expected failure")
        } catch {
            XCTAssertEqual(error as? AgentModelError, .contextTooLong)
        }
    }

    func testAnOrdinaryBadRequestStaysAProviderError() async {
        SSEStub.enqueue(status: 400, lines: [#"{"error":{"code":400,"message":"Invalid model"}}"#])
        do {
            _ = try await model().respond(messages: [.user("x")], tools: [], onText: { _ in }, executeTool: { _ in "" })
            XCTFail("expected failure")
        } catch {
            XCTAssertEqual((error as? RemoteAIError)?.reason, .requestFailed(status: 400, message: "Invalid model"))
        }
    }

    /// A long chat sends the system prompt, the newest messages and the whole current turn;
    /// older tool results are shortened, and no tool result is sent without its call.
    func testALongHistoryIsTrimmedBeforeSending() {
        var history: [AgentMessage] = [.system("S")]
        for turn in 0..<20 {
            history.append(.user("Question \(turn)"))
            let call = AgentToolCall(id: "c\(turn)", name: "search_mail", argumentsJSON: "{}")
            history.append(.assistant(text: "", toolCalls: [call]))
            history.append(.tool(callID: call.id, name: call.name, content: String(repeating: "x", count: 2_000)))
            history.append(.assistant(text: "Answer \(turn)", toolCalls: []))
        }
        history.append(.user("Now"))
        let sent = OpenRouterChatModel.trimmedForRequest(history)
        XCTAssertEqual(sent.first, .system("S"))
        XCTAssertEqual(sent.last, .user("Now"))
        XCTAssertLessThanOrEqual(sent.count, 1 + OpenRouterChatModel.historyMessageLimit + 1)
        if case .tool = sent[1] { XCTFail("starts with a tool result without its call") }
        let tools = sent.compactMap { if case let .tool(_, _, content) = $0 { content } else { nil } }
        XCTAssertFalse(tools.isEmpty)
        XCTAssertTrue(tools.allSatisfy { $0.count < 600 && $0.contains("trimmed") }, "older tool results are shortened")
        let calls = Set(sent.flatMap { message -> [String] in if case let .assistant(_, calls) = message { calls.map(\.id) } else { [] } })
        let results = Set(sent.compactMap { if case let .tool(id, _, _) = $0 { id } else { nil } })
        XCTAssertEqual(calls, results, "every call keeps its result and every result its call")
    }

    func testAHistoryOverTheBudgetDropsTheOldestToolRoundsFirst() {
        var history: [AgentMessage] = [.system("S")]
        for turn in 0..<6 {
            history.append(.user("Question \(turn) " + String(repeating: "q", count: 12_000)))
            let call = AgentToolCall(id: "c\(turn)", name: "read_message", argumentsJSON: "{}")
            history.append(.assistant(text: "", toolCalls: [call]))
            history.append(.tool(callID: call.id, name: call.name, content: "short"))
            history.append(.assistant(text: "Answer \(turn)", toolCalls: []))
        }
        history.append(.user("Now"))
        let sent = OpenRouterChatModel.trimmedForRequest(history)
        let size = sent.reduce(0) { $0 + OpenRouterChatModel.characterCount($1) }
        XCTAssertLessThanOrEqual(size, OpenRouterChatModel.historyCharacterBudget)
        XCTAssertEqual(sent.first, .system("S"))
        XCTAssertEqual(sent.last, .user("Now"))
        let calls = Set(sent.flatMap { message -> [String] in if case let .assistant(_, calls) = message { calls.map(\.id) } else { [] } })
        let results = Set(sent.compactMap { if case let .tool(id, _, _) = $0 { id } else { nil } })
        XCTAssertEqual(calls, results)
        XCTAssertTrue(sent.contains(.assistant(text: "Answer 5", toolCalls: [])), "the newest answer stays")
    }

    func testEachRequestSendsTheTrimmedHistory() async throws {
        SSEStub.enqueue(status: 200, lines: [#"data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}"#, "data: [DONE]"])
        var history: [AgentMessage] = [.system("S")]
        for turn in 0..<40 { history.append(.user("Q\(turn)")); history.append(.assistant(text: "A\(turn)", toolCalls: [])) }
        history.append(.user("Now"))
        _ = try await model().respond(messages: history, tools: [], onText: { _ in }, executeTool: { _ in "" })
        let sent = try XCTUnwrap(SSEStub.requests.last).sseJSONBody()["messages"] as? [[String: Any]]
        XCTAssertEqual(sent?.count, OpenRouterChatModel.trimmedForRequest(history).count)
        XCTAssertLessThan(sent?.count ?? 0, history.count)
    }
}

actor TextCollector {
    private(set) var text = ""
    func add(_ chunk: String) { text += chunk }
}

actor SeenChunks {
    private(set) var count = 0
    func add(_ chunk: String) { count += 1 }
}

final class SSEStub: URLProtocol, @unchecked Sendable {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var queue: [(Int, [String])] = []
    nonisolated(unsafe) private static var recorded: [URLRequest] = []
    static var requests: [URLRequest] { lock.withLock { recorded } }
    static func enqueue(status: Int, lines: [String]) { lock.withLock { queue.append((status, lines)) } }
    static func reset() { lock.withLock { queue = []; recorded = [] } }

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        let (status, lines) = Self.lock.withLock { () -> (Int, [String]) in
            Self.recorded.append(Self.materialized(request))
            return Self.queue.isEmpty ? (500, []) : Self.queue.removeFirst()
        }
        let response = HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: "HTTP/1.1",
                                       headerFields: ["Content-Type": status == 200 ? "text/event-stream" : "application/json"])!
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data((lines.joined(separator: "\n") + "\n").utf8))
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}

    private static func materialized(_ request: URLRequest) -> URLRequest {
        guard request.httpBody == nil, let stream = request.httpBodyStream else { return request }
        stream.open(); defer { stream.close() }
        var data = Data(); var buffer = [UInt8](repeating: 0, count: 4096)
        while stream.hasBytesAvailable { let n = stream.read(&buffer, maxLength: buffer.count); if n <= 0 { break }; data.append(contentsOf: buffer.prefix(n)) }
        var copy = request; copy.httpBody = data; return copy
    }
}

extension URLRequest {
    func sseJSONBody() throws -> [String: Any] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: XCTUnwrap(httpBody)) as? [String: Any])
    }
}
