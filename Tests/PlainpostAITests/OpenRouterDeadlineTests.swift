import XCTest
@testable import PlainpostAI
@testable import PlainpostCore

/// A stalled OpenRouter answer must end the call: until it does, the device's one AI slot is
/// held and every later summary or translation waits behind it.
final class OpenRouterDeadlineTests: XCTestCase {
    private let deadlines = RemoteAIDeadlines(reply: .milliseconds(300), silence: .milliseconds(300))

    func testAReplyThatNeverArrivesEndsAtTheReplyDeadline() async throws {
        StallingOpenRouterStub.mode = .neverAnswer
        let started = ContinuousClock.now

        do {
            _ = try await makeProvider().generate(AIGenerationRequest(prompt: "Summarize"))
            XCTFail("A stalled reply must not complete.")
        } catch let error as RemoteAIError {
            XCTAssertEqual(error.reason, .timedOut)
            XCTAssertEqual(error.failure, .upstreamFailed)
        }
        XCTAssertLessThan(started.duration(to: .now), .seconds(5))
    }

    func testAStreamThatGoesSilentAfterItsKeepAliveEndsAtTheSilenceDeadline() async throws {
        StallingOpenRouterStub.mode = .keepAliveThenSilence
        let started = ContinuousClock.now
        let request = AITranslationRequest(
            targetLanguageID: "de", targetLanguageName: "German",
            segments: [AITranslationSegment(id: "segment-0", text: "Hello")]
        )

        do {
            _ = try await makeProvider().translate(request, onSegment: { _ in })
            XCTFail("A silent stream must not complete.")
        } catch let error as RemoteAIError {
            XCTAssertEqual(error.reason, .timedOut)
        }
        XCTAssertLessThan(started.duration(to: .now), .seconds(5))
    }

    private func makeProvider() -> RemoteAIProvider {
        let sessionConfiguration = URLSessionConfiguration.ephemeral
        sessionConfiguration.protocolClasses = [StallingOpenRouterStub.self]
        return RemoteAIProvider(
            vendor: .openRouter,
            configuration: RemoteAIConfiguration(apiKey: "sk-or-test", modelID: "test/stall-\(UUID().uuidString)"),
            session: URLSession(configuration: sessionConfiguration),
            deadlines: deadlines
        )
    }
}

private final class StallingOpenRouterStub: URLProtocol, @unchecked Sendable {
    enum Mode { case neverAnswer, keepAliveThenSilence }
    nonisolated(unsafe) static var mode = Mode.neverAnswer

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }

    override func startLoading() {
        guard Self.mode == .keepAliveThenSilence else { return }
        let response = HTTPURLResponse(url: request.url!, statusCode: 200, httpVersion: "HTTP/1.1",
                                       headerFields: ["Content-Type": "text/event-stream"])!
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(": OPENROUTER PROCESSING\n\n".utf8))
    }

    override func stopLoading() {}
}
