import Foundation
import XCTest
@testable import PlainpostAI
@testable import PlainpostCore
@testable import PlainpostDB

/// How a message's pieces reach the provider: what is sent, in how many requests at once,
/// and what happens when a reply is short or a request fails.
final class LocalMailTranslationChunkingTests: XCTestCase {
    func testRepeatedAndLetterlessPiecesAreNotSentAndLayoutWhitespaceSurvives() async throws {
        let message = Self.message(html: """
        <p>Besuche <a href="https://example.com">https://example.com</a></p>\
        <p>Mehr erfahren</p><p> Mehr erfahren </p><p>19,99</p><p>2024-05-01 | 12:30</p>
        """)
        let store = InMemoryMailStore(messages: [message])
        let provider = ScriptedTranslationProvider()

        let result = try await LocalMailTranslationService(provider: provider, store: store)
            .translateMessage(Self.input, actor: Self.actor)

        XCTAssertEqual(provider.requestedTexts, ["Besuche", "Mehr erfahren"])
        let html = try XCTUnwrap(result.renderedBody.safeHTML)
        XCTAssertTrue(html.contains(#"<p>[en] Besuche <a href="https://example.com">https://example.com</a></p>"#), html)
        XCTAssertTrue(html.contains("<p>[en] Mehr erfahren</p><p> [en] Mehr erfahren </p>"), html)
        XCTAssertTrue(html.contains("<p>19,99</p><p>2024-05-01 | 12:30</p>"), html)
        XCTAssertNotNil(try store.cachedTranslation(messageID: message.id, targetLanguageID: "en"))
    }

    func testRemoteProviderGetsSmallChunksFiveAtATime() async throws {
        let message = Self.message(html: Self.paragraphs(300))
        let store = InMemoryMailStore(messages: [message])
        let provider = ScriptedTranslationProvider(runsLocally: false) { request, _ in
            try await Task.sleep(for: .milliseconds(100))
            return Self.echo(request)
        }

        let result = try await LocalMailTranslationService(provider: provider, store: store)
            .translateMessage(Self.input, actor: Self.actor)

        XCTAssertEqual(provider.requests.map(\.segments.count).sorted(), [20] + Array(repeating: 40, count: 7))
        XCTAssertEqual(provider.maxRequestsInFlight, 5)
        let html = try XCTUnwrap(result.renderedBody.safeHTML)
        XCTAssertEqual(html.components(separatedBy: "[en] ").count - 1, 300)
        XCTAssertNotNil(try store.cachedTranslation(messageID: message.id, targetLanguageID: "en"))
    }

    func testChunksAlsoCloseAtTheByteLimit() async throws {
        let message = Self.message(html: (0..<6).map {
            "<p>\(String(repeating: Self.word($0), count: 600))</p>"
        }.joined())
        let provider = ScriptedTranslationProvider(runsLocally: false)

        _ = try await LocalMailTranslationService(provider: provider, store: InMemoryMailStore(messages: [message]))
            .translateMessage(Self.input, actor: Self.actor)

        XCTAssertEqual(provider.requests.count, 3)
        XCTAssertTrue(provider.requests.allSatisfy { request in
            request.segments.reduce(0) { $0 + $1.text.utf8.count } <= 2_500
        })
    }

    func testProviderThatRunsLocallyGetsOneRequestAtATime() async throws {
        let message = Self.message(html: Self.paragraphs(130))
        let provider = ScriptedTranslationProvider(runsLocally: true) { request, _ in
            try await Task.sleep(for: .milliseconds(20))
            return Self.echo(request)
        }

        _ = try await LocalMailTranslationService(provider: provider, store: InMemoryMailStore(messages: [message]))
            .translateMessage(Self.input, actor: Self.actor)

        XCTAssertEqual(provider.requests.count, 4)
        XCTAssertEqual(provider.maxRequestsInFlight, 1)
    }

    func testPiecesAReplyLeftOutAreAskedForOnceInASmallFollowUp() async throws {
        let message = Self.message(html: "<p>Eins</p><p>Zwei</p><p>Drei</p>")
        let store = InMemoryMailStore(messages: [message])
        let provider = ScriptedTranslationProvider { request, call in
            call == 0 ? Array(Self.echo(request).dropLast(2)) : Self.echo(request)
        }

        let result = try await LocalMailTranslationService(provider: provider, store: store)
            .translateMessage(Self.input, actor: Self.actor)

        XCTAssertEqual(provider.requests.map { $0.segments.map(\.text) }, [["Eins", "Zwei", "Drei"], ["Zwei", "Drei"]])
        XCTAssertEqual(result.renderedBody.safeHTML, "<p>[en] Eins</p><p>[en] Zwei</p><p>[en] Drei</p>")
        XCTAssertNotNil(try store.cachedTranslation(messageID: message.id, targetLanguageID: "en"))
    }

    func testPiecesStillMissingKeepTheirSourceTextAndTheMessageIsNotCached() async throws {
        let message = Self.message(html: "<p>Eins</p><p>Zwei &amp; mehr</p><p>Drei</p>")
        let store = InMemoryMailStore(messages: [message])
        let provider = ScriptedTranslationProvider { request, _ in
            Self.echo(request).filter { !$0.translation.contains("Zwei") }
                + [AITranslatedSegment(id: "unknown", translation: "x")]
        }
        let service = LocalMailTranslationService(provider: provider, store: store)

        let result = try await service.translateMessage(Self.input, actor: Self.actor)

        XCTAssertEqual(provider.requests.count, 2)
        XCTAssertEqual(result.renderedBody.safeHTML, "<p>[en] Eins</p><p>Zwei &amp; mehr</p><p>[en] Drei</p>")
        XCTAssertFalse(result.wasCached)
        XCTAssertFalse(result.isComplete)
        XCTAssertNil(try store.cachedTranslation(messageID: message.id, targetLanguageID: "en"))

        // Nothing was cached, so the next Translate asks again.
        _ = try await service.translateMessage(Self.input, actor: Self.actor)
        XCTAssertEqual(provider.requests.count, 4)
    }

    func testAChunkThatFailsIsRetriedOnce() async throws {
        let message = Self.message(html: "<p>Eins</p><p>Zwei</p>")
        let store = InMemoryMailStore(messages: [message])
        let provider = ScriptedTranslationProvider { request, call in
            if call == 0 { throw RemoteAIError(.openRouter, .requestFailed(status: 503, message: "busy")) }
            return Self.echo(request)
        }

        let result = try await LocalMailTranslationService(provider: provider, store: store)
            .translateMessage(Self.input, actor: Self.actor)

        XCTAssertEqual(provider.requests.count, 2)
        XCTAssertEqual(result.renderedBody.safeHTML, "<p>[en] Eins</p><p>[en] Zwei</p>")
        XCTAssertNotNil(try store.cachedTranslation(messageID: message.id, targetLanguageID: "en"))
    }

    func testWhenEveryChunkFailsTheErrorReachesTheCaller() async throws {
        let message = Self.message(html: Self.paragraphs(90))
        let store = InMemoryMailStore(messages: [message])
        let provider = ScriptedTranslationProvider(runsLocally: false) { _, _ in
            throw RemoteAIError(.openRouter, .unreachable)
        }

        do {
            _ = try await LocalMailTranslationService(provider: provider, store: store)
                .translateMessage(Self.input, actor: Self.actor)
            XCTFail("Expected the provider's error")
        } catch {
            XCTAssertEqual((error as? RemoteAIError)?.reason, .unreachable)
        }

        XCTAssertEqual(provider.requests.count, 6, "three chunks, each tried twice")
        XCTAssertNil(try store.cachedTranslation(messageID: message.id, targetLanguageID: "en"))
    }

    func testAFailureThatRetryingCannotFixIsNotRetried() async throws {
        let message = Self.message(html: "<p>Eins</p>")
        let provider = ScriptedTranslationProvider { _, _ in
            throw RemoteAIError(.openRouter, .requestFailed(status: 401, message: "No auth"))
        }

        do {
            _ = try await LocalMailTranslationService(provider: provider, store: InMemoryMailStore(messages: [message]))
                .translateMessage(Self.input, actor: Self.actor)
            XCTFail("Expected the provider's error")
        } catch {
            XCTAssertEqual((error as? RemoteAIError)?.failure, .unauthorized)
        }

        XCTAssertEqual(provider.requests.count, 1)
    }

    func testOneFailedChunkLeavesTheRestTranslatedAndNothingCached() async throws {
        let message = Self.message(html: Self.paragraphs(50))
        let store = InMemoryMailStore(messages: [message])
        let provider = ScriptedTranslationProvider { request, _ in
            if request.segments.count < 40 { throw RemoteAIError(.openRouter, .unreachable) }
            return Self.echo(request)
        }

        let result = try await LocalMailTranslationService(provider: provider, store: store)
            .translateMessage(Self.input, actor: Self.actor)

        let html = try XCTUnwrap(result.renderedBody.safeHTML)
        XCTAssertEqual(html.components(separatedBy: "[en] ").count - 1, 40)
        XCTAssertTrue(html.hasSuffix("<p>\(Self.sentence(49))</p>"), "the failed chunk keeps its source text")
        XCTAssertEqual(provider.requests.count, 3)
        XCTAssertFalse(result.isComplete)
        XCTAssertNil(try store.cachedTranslation(messageID: message.id, targetLanguageID: "en"))
    }

    func testPiecesStreamedBeforeAFailureAreKeptAndOnlyTheRestIsAskedAgain() async throws {
        let message = Self.message(html: "<p>Eins</p><p>Zwei</p><p>Drei</p>")
        let store = InMemoryMailStore(messages: [message])
        let provider = ScriptedTranslationProvider(stream: { request, call, onSegment in
            guard call == 0 else { return Self.echo(request) }
            Self.echo(request).prefix(2).forEach(onSegment)
            throw RemoteAIError(.openRouter, .unreachable)
        })

        let result = try await LocalMailTranslationService(provider: provider, store: store)
            .translateMessage(Self.input, actor: Self.actor)

        XCTAssertEqual(provider.requests.map { $0.segments.map(\.text) }, [["Eins", "Zwei", "Drei"], ["Drei"]])
        XCTAssertEqual(result.renderedBody.safeHTML, "<p>[en] Eins</p><p>[en] Zwei</p><p>[en] Drei</p>")
        XCTAssertTrue(result.isComplete)
        XCTAssertNotNil(try store.cachedTranslation(messageID: message.id, targetLanguageID: "en"))
    }

    func testProgressDeliversThePartlyTranslatedBodyWhileTheRestIsStillOnItsWay() async throws {
        // The last paragraph repeats the first, so one piece covers two segments.
        let message = Self.message(html: Self.paragraphs(50) + "<p>\(Self.sentence(0))</p>")
        let store = InMemoryMailStore(messages: [message])
        // The second chunk takes longer than the pause between two reports.
        let provider = ScriptedTranslationProvider { request, call in
            if call == 1 { try await Task.sleep(for: .milliseconds(600)) }
            return Self.echo(request)
        }
        let reports = ProgressLog()

        let result = try await LocalMailTranslationService(provider: provider, store: store)
            .translateMessage(Self.input, actor: Self.actor, onProgress: { reports.append($0) })

        let progress = reports.values
        let counts = progress.map(\.translatedSegmentCount)
        XCTAssertEqual(counts.first, 2, "the first piece shows at once, everywhere it appears")
        XCTAssertTrue(counts.contains(41), "the first chunk shows while the second is still out: \(counts)")
        XCTAssertEqual(counts.last, 51)
        XCTAssertEqual(counts, Array(Set(counts)).sorted(), "every report brings something new")
        XCTAssertTrue(progress.allSatisfy { $0.totalSegmentCount == 51 })
        XCTAssertTrue(progress.allSatisfy { $0.messageID == message.id && $0.targetLanguageID == "en" })
        XCTAssertTrue(progress.allSatisfy { $0.sourceFingerprint == result.sourceFingerprint })

        let afterFirstChunk = try XCTUnwrap(progress.first { $0.translatedSegmentCount == 41 })
        let partial = try XCTUnwrap(afterFirstChunk.renderedBody.safeHTML)
        XCTAssertTrue(partial.hasPrefix("<p>[en] \(Self.sentence(0))</p><p>[en] \(Self.sentence(1))</p>"), partial)
        XCTAssertTrue(partial.contains("<p>\(Self.sentence(49))</p>"), "untranslated text shows its source")
        XCTAssertTrue(partial.hasSuffix("<p>[en] \(Self.sentence(0))</p>"), "a repeated piece is filled in everywhere at once")
        XCTAssertEqual(progress.last?.renderedBody, result.renderedBody)
    }

    func testProgressIsThrottledWhilePiecesStreamIn() async throws {
        let message = Self.message(html: Self.paragraphs(30))
        let reports = ProgressLog()
        let provider = ScriptedTranslationProvider(stream: { request, _, onSegment in
            // Thirty pieces, one every few milliseconds: far more often than a report is due.
            for segment in Self.echo(request) {
                try await Task.sleep(for: .milliseconds(5))
                onSegment(segment)
            }
            return []
        })

        let result = try await LocalMailTranslationService(provider: provider, store: InMemoryMailStore(messages: [message]))
            .translateMessage(Self.input, actor: Self.actor, onProgress: { reports.append($0) })

        XCTAssertTrue(result.isComplete, "pieces reported while streaming count without being returned again")
        XCTAssertEqual(reports.values.first?.translatedSegmentCount, 1, "the first piece shows at once")
        XCTAssertLessThan(reports.values.count, 10)
        XCTAssertEqual(reports.values.last?.translatedSegmentCount, 30)
    }

    func testAReplyWithNoUsablePieceIsAnError() async throws {
        let message = Self.message(html: "<p>Eins</p>")
        let store = InMemoryMailStore(messages: [message])
        let provider = ScriptedTranslationProvider { _, _ in
            [AITranslatedSegment(id: "wrong", translation: "One"), AITranslatedSegment(id: "1", translation: "  ")]
        }

        do {
            _ = try await LocalMailTranslationService(provider: provider, store: store)
                .translateMessage(Self.input, actor: Self.actor)
            XCTFail("Expected invalid segment identity")
        } catch {
            XCTAssertEqual(error as? MailTranslationDocumentError, .invalidSegmentIdentity)
        }
        XCTAssertNil(try store.cachedTranslation(messageID: message.id, targetLanguageID: "en"))
    }

    func testCancellingStopsEveryRequestInFlight() async throws {
        let message = Self.message(html: Self.paragraphs(300))
        let store = InMemoryMailStore(messages: [message])
        let provider = ScriptedTranslationProvider(runsLocally: false) { request, _ in
            try await Task.sleep(for: .seconds(30))
            return Self.echo(request)
        }
        let service = TranslationServiceBox(LocalMailTranslationService(provider: provider, store: store))

        let task = Task { try await service.translate(Self.input, actor: Self.actor) }
        for _ in 0..<2_000 where provider.requests.count < 5 { try await Task.sleep(for: .milliseconds(5)) }
        task.cancel()

        do {
            _ = try await task.value
            XCTFail("Expected cancellation")
        } catch {
            XCTAssertTrue(error is CancellationError, "got \(error)")
        }
        XCTAssertEqual(provider.requests.count, 5, "no request starts after the cancel")
        XCTAssertNil(try store.cachedTranslation(messageID: message.id, targetLanguageID: "en"))
    }

    func testTheHubDeliversProgressOnlyToListenersOfThatMessageAndLanguageWhileTheyListen() async {
        let hub = MailTranslationProgressHub()
        let heard = ProgressLog()
        let progress = { (id: String, language: String) in
            MailTranslationProgress(
                messageID: MessageID(id), targetLanguageID: language, sourceFingerprint: "source",
                renderedBody: RenderedEmailBody(kind: .plainText, safeText: id, blockedRemoteImageURLs: []),
                translatedSegmentCount: 1, totalSegmentCount: 2
            )
        }

        hub.publish(progress("m1", "en"))
        await hub.listening(messageID: MessageID("m1"), targetLanguageID: "en", onProgress: { heard.append($0) }) {
            hub.publish(progress("m1", "en"))
            hub.publish(progress("m1", "fr"))
            hub.publish(progress("m2", "en"))
        }
        hub.publish(progress("m1", "en"))

        XCTAssertEqual(heard.values, [progress("m1", "en")])
    }

    // MARK: Fixtures

    fileprivate static let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)

    fileprivate static let input = TranslateMessageInput(
        messageID: MessageID("msg-chunks"), targetLanguageID: "en", targetLanguageName: "English"
    )

    fileprivate static func message(html: String) -> MessageSummary {
        MessageSummary(
            id: MessageID("msg-chunks"),
            threadID: nil,
            from: EmailAddress("sender@example.com"),
            subject: "Translate",
            preview: "",
            body: "plain",
            bodyHTML: html,
            smartCategory: .personal
        )
    }

    /// `count` paragraphs, no two alike.
    fileprivate static func paragraphs(_ count: Int) -> String {
        (0..<count).map { "<p>\(sentence($0))</p>" }.joined()
    }

    fileprivate static func sentence(_ index: Int) -> String { "Satz \(word(index))" }

    /// A letters-only word unique to `index`.
    fileprivate static func word(_ index: Int) -> String {
        String(index, radix: 26).unicodeScalars.map { scalar in
            let offset = scalar.value < 58 ? scalar.value - 48 : scalar.value - 87
            return String(UnicodeScalar(97 + offset)!)
        }.joined() + "x"
    }

    fileprivate static func echo(_ request: AITranslationRequest) -> [AITranslatedSegment] {
        request.segments.map {
            AITranslatedSegment(id: $0.id, translation: "[\(request.targetLanguageID)] \($0.text)")
        }
    }
}

/// A provider whose every translation call is answered by a closure given the request and
/// the call's index; it records the requests and how many ran at once.
private final class ScriptedTranslationProvider: AIProvider, @unchecked Sendable {
    typealias Reply = @Sendable (AITranslationRequest, Int) async throws -> [AITranslatedSegment]

    let id = "scripted"
    let displayName = "Scripted Translation"
    let chatModelID = "scripted-model"
    let capabilities: AICapabilities
    private let reply: Reply
    private let lock = NSLock()
    private var recorded: [AITranslationRequest] = []
    private var inFlight = 0
    private var maxInFlight = 0

    private let stream: Stream?

    init(
        runsLocally: Bool = true,
        reply: @escaping Reply = { request, _ in LocalMailTranslationChunkingTests.echo(request) }
    ) {
        capabilities = AICapabilities(
            supportsChat: true, supportsEmbeddings: false, supportsJSONMode: true,
            supportsStreaming: false, maxContextTokens: 32_768, runsLocally: runsLocally
        )
        self.reply = reply
        stream = nil
    }

    /// A provider that streams: `stream` reports segments through its last argument and
    /// returns the ones its response lists.
    init(stream: @escaping Stream) {
        capabilities = AICapabilities(
            supportsChat: true, supportsEmbeddings: false, supportsJSONMode: true,
            supportsStreaming: true, maxContextTokens: 32_768, runsLocally: true
        )
        reply = { _, _ in [] }
        self.stream = stream
    }

    typealias Stream = @Sendable (
        AITranslationRequest, Int, @escaping @Sendable (AITranslatedSegment) -> Void
    ) async throws -> [AITranslatedSegment]

    func translate(
        _ request: AITranslationRequest,
        onSegment: @escaping @Sendable (AITranslatedSegment) -> Void
    ) async throws -> AITranslationResponse {
        guard let stream else {
            let response = try await translate(request)
            response.segments.forEach(onSegment)
            return response
        }
        let call = lock.withLock {
            recorded.append(request)
            return recorded.count - 1
        }
        return AITranslationResponse(
            segments: try await stream(request, call, onSegment),
            modelID: chatModelID,
            localOnly: true
        )
    }

    var requests: [AITranslationRequest] { lock.withLock { recorded } }
    var requestedTexts: [String] { requests.flatMap(\.segments).map(\.text) }
    var maxRequestsInFlight: Int { lock.withLock { maxInFlight } }

    func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse { throw AIProviderError.unavailable }
    func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse { throw AIProviderError.unavailable }
    func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse { throw AIProviderError.unavailable }

    func translate(_ request: AITranslationRequest) async throws -> AITranslationResponse {
        let call = lock.withLock {
            recorded.append(request)
            inFlight += 1
            maxInFlight = max(maxInFlight, inFlight)
            return recorded.count - 1
        }
        defer { lock.withLock { inFlight -= 1 } }
        return AITranslationResponse(
            segments: try await reply(request, call),
            modelID: chatModelID,
            localOnly: capabilities.runsLocally
        )
    }
}

private final class TranslationServiceBox: @unchecked Sendable {
    private let service: LocalMailTranslationService<InMemoryMailStore>

    init(_ service: LocalMailTranslationService<InMemoryMailStore>) {
        self.service = service
    }

    func translate(_ input: TranslateMessageInput, actor: Actor) async throws -> MessageTranslationResult {
        try await service.translateMessage(input, actor: actor)
    }
}

private final class ProgressLog: @unchecked Sendable {
    private let lock = NSLock()
    private var reports: [MailTranslationProgress] = []

    var values: [MailTranslationProgress] { lock.withLock { reports } }

    func append(_ progress: MailTranslationProgress) {
        lock.withLock { reports.append(progress) }
    }
}
