import Foundation
import PlainpostCore

/// A remote vendor the user connected with their own key (Anthropic, OpenAI, OpenRouter).
/// Mail content leaves the device, so this provider exists only after the user picks the
/// vendor and enters a key. Prompts, parsing, reasoning fallbacks and deadlines are shared;
/// only the wire format differs per vendor (`RemoteAIDialect`).
public struct RemoteAIProvider: AIProvider {
    public let vendor: RemoteAIVendor
    public let configuration: RemoteAIConfiguration
    public var id: String { vendor.providerID }
    public var displayName: String { vendor.displayName }
    public var chatModelID: String { "\(vendor.providerID):\(configuration.modelID)" }
    public let capabilities = AICapabilities(
        supportsChat: true,
        supportsEmbeddings: false,
        supportsJSONMode: true,
        supportsStreaming: false,
        maxContextTokens: 32_768,
        runsLocally: false
    )
    private let session: URLSession
    private let deadlines: RemoteAIDeadlines
    /// Routes every request and keeps its usage.
    private let gateway: any ModelGateway

    /// An empty model uses the vendor's preset.
    public init(vendor: RemoteAIVendor, configuration: RemoteAIConfiguration,
                gateway: any ModelGateway = ModelGateways.device) {
        self.init(vendor: vendor, configuration: configuration, session: .shared, gateway: gateway)
    }

    init(vendor: RemoteAIVendor, configuration: RemoteAIConfiguration, session: URLSession,
         deadlines: RemoteAIDeadlines = .standard, gateway: any ModelGateway = ModelGateways.device) {
        self.vendor = vendor
        self.configuration = configuration.filledIn(for: vendor)
        self.session = session
        self.deadlines = deadlines
        self.gateway = gateway
    }

    public func generate(_ request: AIGenerationRequest) async throws -> AIGenerationResponse {
        let text = try await complete(RemoteAICall(prompt: request.prompt, purpose: .generate, context: request.context), effort: .modelDefault)
        return AIGenerationResponse(text: text, modelID: chatModelID, localOnly: false)
    }

    public func embed(_ request: AIEmbeddingRequest) async throws -> AIEmbeddingResponse {
        throw AIProviderError.unavailable
    }

    public func classify(_ request: AIClassificationRequest) async throws -> AIClassificationResponse {
        let text = try await complete(
            RemoteAICall(prompt: smartInboxClassificationPrompt(for: request.message), purpose: .smartInbox(.direct)),
            effort: .low
        )
        guard let category = smartInboxCategory(from: text) else {
            throw AIProviderError.unavailable
        }
        return AIClassificationResponse(category: category, confidence: 0.8, reason: "Classified by \(displayName).")
    }

    public func classifyBatch(_ request: AIClassificationBatchRequest) async throws -> AIClassificationBatchResponse {
        let text = try await complete(
            RemoteAICall(
                prompt: SmartInboxClassificationPrompt.render(request),
                format: .jsonSchema(name: "smart_inbox_batch", schema: SmartInboxClassificationPrompt.jsonSchema),
                purpose: .smartInbox(.bulk)
            ),
            effort: .low
        )
        let json = AIJSONExtraction.firstObject(in: text).map { String(decoding: $0, as: UTF8.self) } ?? text
        return try AIClassificationBatchJSON.parse(json)
    }

    public func translate(_ request: AITranslationRequest) async throws -> AITranslationResponse {
        let text = try await complete(
            RemoteAICall(prompt: translationPrompt(request), format: .jsonObject, purpose: .translate), effort: .low
        )
        let json = AIJSONExtraction.firstObject(in: text).map { String(decoding: $0, as: UTF8.self) } ?? text
        return AITranslationResponse(
            segments: try decodeTranslationSegments(from: json),
            modelID: chatModelID,
            localOnly: false
        )
    }

    /// Translates over a streamed reply in the compact line format, with the model's reasoning
    /// turned down as far as the vendor allows, and hands over each line's segment the moment
    /// the line is complete. A reply that skips lines returns the segments it has.
    public func translate(
        _ request: AITranslationRequest,
        onSegment: @escaping @Sendable (AITranslatedSegment) -> Void
    ) async throws -> AITranslationResponse {
        let lineRequest = MailTranslationLineRequest(pieces: request.segments.map(\.text))
        let prompt = lineRequest.prompt(
            targetLanguageID: request.targetLanguageID,
            targetLanguageName: request.targetLanguageName
        )
        let segments = try await withEffortLadder(.off) { effort in
            var reader = lineRequest.makeReader()
            var segments: [AITranslatedSegment] = []
            func deliver(_ lines: [MailTranslationLine]) {
                for line in lines {
                    let segment = AITranslatedSegment(
                        id: request.segments[line.number - 1].id,
                        translation: line.translation
                    )
                    segments.append(segment)
                    onSegment(segment)
                }
            }
            try await streamText(RemoteAICall(prompt: prompt, effort: effort, purpose: .translate)) {
                deliver(reader.consume($0))
            }
            deliver(reader.finish())
            return segments
        }
        return AITranslationResponse(segments: segments, modelID: chatModelID, localOnly: false)
    }

    public func generateStructured(_ request: AIStructuredGenerationRequest) async throws -> AIStructuredGenerationResponse {
        let prompt = """
        \(request.prompt)

        Respond with only a JSON object that matches this JSON Schema. No prose, no code fences.
        \(request.schema.jsonSchemaText)
        """
        let text = try await complete(
            RemoteAICall(prompt: prompt, format: .jsonSchema(name: "response", schema: request.schema.jsonSchema),
                         purpose: .structured, context: request.context),
            effort: .modelDefault
        )
        guard let json = AIJSONExtraction.firstObject(in: text) else {
            throw AIProviderError.unavailable
        }
        return AIStructuredGenerationResponse(json: json, modelID: chatModelID, localOnly: false)
    }

    /// Sends a one-word request so Settings can report a bad key, unknown model, or empty
    /// balance with the vendor's own message. The token cap stays generous because reasoning
    /// models count their thinking against it and would otherwise stop before saying "OK".
    /// A connection problem is thrown as the system's `URLError`, for its own wording.
    public func checkConnection() async throws {
        _ = try await complete(
            RemoteAICall(prompt: "Reply with the single word OK.", maxTokens: 2_048, purpose: .connectionCheck),
            effort: .low, mapsErrors: false
        )
    }

    // MARK: - Requests

    private func complete(_ call: RemoteAICall, effort: RemoteAIEffort, mapsErrors: Bool = true) async throws -> String {
        try await withEffortLadder(effort) { value in
            var call = call
            call.effort = value
            return try await completeOnce(call, mapsErrors: mapsErrors)
        }
    }

    private func completeOnce(_ call: RemoteAICall, mapsErrors: Bool) async throws -> String {
        let meter = try ModelCallMeter(gateway, call: call.purpose.modelCall(call.context), provider: .remote(vendor),
                                       model: configuration.modelID)
        let dialect = RemoteAIDialect(vendor: vendor)
        let request = try vendor.urlRequest(
            route: meter.route,
            apiKey: configuration.apiKey,
            body: dialect.body(for: call, modelID: configuration.modelID, streaming: false),
            streaming: false
        )
        var tokens: ModelTokenUsage?
        do {
            let session = self.session
            let (data, response) = try await Self.within(deadlines.reply, vendor: vendor) {
                try await session.data(for: request)
            }
            tokens = ModelTokenUsage.parse(vendor: vendor, data: data)
            let status = (response as? HTTPURLResponse)?.statusCode ?? 0
            let text = try dialect.replyText(status: status, data: data)
            await meter.finish(tokens: tokens, error: nil)
            return text
        } catch let error as RemoteAIError {
            await meter.finish(tokens: tokens, error: error)
            throw error
        } catch {
            await meter.finish(tokens: tokens, error: error)
            if error is CancellationError || (error as? URLError)?.code == .cancelled { throw CancellationError() }
            if !mapsErrors, error is URLError { throw error }
            throw vendor.transportError(error)
        }
    }

    /// Runs `request` with each effort value `vendor` offers for `effort`, in turn, while the
    /// model refuses the setting (HTTP 400, or an error that talks about reasoning or
    /// effort). The value that worked is remembered for the model until the app quits, so
    /// later requests start there.
    private func withEffortLadder<Value>(
        _ effort: RemoteAIEffort,
        _ request: (String?) async throws -> Value
    ) async throws -> Value {
        let ladder = vendor.effortLadder(effort)
        let key = "\(vendor.providerID)|\(effort)|\(configuration.modelID)"
        let remembered = RemoteAIEffortMemory.remembered(for: key)
        var index = remembered.flatMap { $0 < ladder.count ? $0 : nil } ?? 0
        while true {
            do {
                let value = try await request(ladder[index])
                if index != remembered { RemoteAIEffortMemory.remember(index, for: key) }
                return value
            } catch let error as RemoteAIError {
                guard error.rejectsReasoningSetting, index + 1 < ladder.count else { throw error }
                index += 1
            }
        }
    }

    /// Sends `call` and reads the reply as server-sent events, passing on each piece of text
    /// as it arrives. Failures map as in `completeOnce`, including errors sent inside the
    /// stream.
    private func streamText(_ call: RemoteAICall, onText: (String) -> Void) async throws {
        let meter = try ModelCallMeter(gateway, call: call.purpose.modelCall(call.context), provider: .remote(vendor),
                                       model: configuration.modelID)
        let dialect = RemoteAIDialect(vendor: vendor)
        var usage = ModelUsageStreamReader(vendor: vendor)
        let request = try vendor.urlRequest(
            route: meter.route,
            apiKey: configuration.apiKey,
            body: dialect.body(for: call, modelID: configuration.modelID, streaming: true),
            streaming: true
        )
        do {
            let session = self.session
            let opened = try await Self.within(deadlines.silence, vendor: vendor) {
                let (bytes, response) = try await session.bytes(for: request)
                return UncheckedSendableBox((bytes, response))
            }
            let (bytes, response) = opened.value
            // A stream that sends no event for the silence deadline is given up: it would hold
            // the device's one AI slot. Any event counts, text or not (thinking and reasoning
            // deltas, Anthropic's pings), so a model that is thinking isn't cut off; SSE
            // comment lines don't, as OpenRouter keeps sending them while an upstream stalls.
            let watchdog = RemoteAISilenceWatchdog(limit: deadlines.silence, task: bytes.task)
            defer { watchdog.stop() }
            let status = (response as? HTTPURLResponse)?.statusCode ?? 0
            guard (200..<300).contains(status) else {
                var data = Data()
                do {
                    for try await byte in bytes {
                        data.append(byte)
                        if data.count > 65_536 { break }
                    }
                } catch where watchdog.fired {
                    throw RemoteAIError(vendor, .timedOut)
                }
                throw vendor.requestError(status: status, body: data)
            }

            var events = dialect.makeTextEvents()
            do {
                for try await line in bytes.lines {
                    if RemoteAITextEvents.isEvent(line) { watchdog.heard() }
                    usage.consume(line: line)
                    if let text = try events.consume(line: line) { onText(text) }
                }
            } catch where watchdog.fired {
                throw RemoteAIError(vendor, .timedOut)
            }
            if watchdog.fired { throw RemoteAIError(vendor, .timedOut) }
            try Task.checkCancellation()
            try events.finish()
            await meter.finish(tokens: usage.usage, error: nil)
        } catch let error as RemoteAIError {
            await meter.finish(tokens: usage.usage, error: error)
            throw error
        } catch {
            await meter.finish(tokens: usage.usage, error: error)
            throw vendor.transportError(error)
        }
    }
}

/// One request's prompt and output shape.
struct RemoteAICall: Sendable {
    enum Format: Sendable {
        case text
        /// Any JSON object (OpenAI-style JSON mode; Anthropic relies on the prompt).
        case jsonObject
        case jsonSchema(name: String, schema: UncheckedSendableBox<[String: Any]>)

        static func jsonSchema(name: String, schema: [String: Any]) -> Format {
            .jsonSchema(name: name, schema: UncheckedSendableBox(schema))
        }
    }

    /// What the call is for, as the model gateway sees it.
    enum Purpose: Sendable {
        case generate
        case smartInbox(ModelPriority)
        case translate
        case structured
        case connectionCheck

        /// Every call but the connection check may carry mail: the provider can't tell which
        /// prompts hold it, so the gateway treats them all as mail.
        func modelCall(_ context: ModelCallContext) -> ModelCall {
            let call: ModelCall = switch self {
            case .generate: .mailContent(.generate)
            case let .smartInbox(priority): .mailContent(.smartInbox, priority: priority)
            case .translate: .mailContent(.translate)
            case .structured: .mailContent(.structured)
            case .connectionCheck: ModelCall(feature: .connectionCheck, dataClass: .none, actor: .person, priority: .interactive)
            }
            return call.applying(context)
        }
    }

    var prompt: String
    var format: Format = .text
    var maxTokens: Int?
    /// The vendor's own effort value, or nil to leave the setting out.
    var effort: String?
    var purpose: Purpose = .generate
    /// The caller's feature, account and run, which win over the purpose's defaults.
    var context: ModelCallContext = .none
}

/// How much a request wants the model to think. The vendor turns each into the values it
/// tries in order (`RemoteAIVendor.effortLadder`).
enum RemoteAIEffort: Sendable, CustomStringConvertible {
    /// Free-form writing (summaries, drafts): the model's usual depth.
    case modelDefault
    /// Classification, extraction, a connection check.
    case low
    /// Streamed translation: as little as the model allows, since thinking delays the first
    /// line.
    case off

    var description: String {
        switch self {
        case .modelDefault: "default"
        case .low: "low"
        case .off: "off"
        }
    }
}

extension RemoteAIVendor {
    /// The effort values to try for `effort`, in order; nil leaves the setting out.
    ///
    /// - OpenRouter: `reasoning.effort` "none", then "minimal", then nothing; only streamed
    ///   translation sets it.
    /// - OpenAI (`reasoning.effort`): GPT-6 Astra and GPT-6.1 Sol reject "none" ("use `low`
    ///   instead"), Terra and Luna take it (latest-model guide).
    /// - Anthropic (`output_config.effort`): thinking can't be turned off on Claude Opus 5.5
    ///   and later, so "low" is the floor; its default is "medium", sent explicitly. A model
    ///   without effort support (Haiku 4.5 and older) gets the request without it.
    func effortLadder(_ effort: RemoteAIEffort) -> [String?] {
        switch (self, effort) {
        case (.openRouter, .off): ["none", "minimal", nil]
        case (.openRouter, _): [nil]
        case (.openAI, .off): ["none", "low", nil]
        case (.openAI, .low): ["low", nil]
        case (.openAI, .modelDefault): [nil]
        case (.anthropic, .off), (.anthropic, .low): ["low", nil]
        case (.anthropic, .modelDefault): ["medium", nil]
        }
    }
}

enum RemoteAIEffortMemory {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var working: [String: Int] = [:]

    static func remembered(for key: String) -> Int? { lock.withLock { working[key] } }
    static func remember(_ index: Int, for key: String) { lock.withLock { working[key] = index } }
    /// Forgets every model's working setting (tests start from a clean slate).
    static func reset() { lock.withLock { working = [:] } }
}

/// Hard limits on one remote call. They run on the continuous clock, so time the app spent
/// suspended counts: a request a suspension broke is given up on the next resume. Without
/// them a stalled answer held the device's one AI slot, and every summary or translation
/// asked for after it waited, until the app was relaunched.
struct RemoteAIDeadlines: Sendable {
    /// The whole of a non-streamed answer.
    var reply: Duration
    /// A streamed answer: the headers, then each wait for more text.
    var silence: Duration

    static let standard = RemoteAIDeadlines(reply: .seconds(90), silence: .seconds(45))
}

extension RemoteAIProvider {
    /// `work`'s value, or `.timedOut` once `limit` passes first (`work` is then cancelled).
    static func within<Value: Sendable>(
        _ limit: Duration,
        vendor: RemoteAIVendor,
        _ work: @escaping @Sendable () async throws -> Value
    ) async throws -> Value {
        try await withThrowingTaskGroup(of: Value?.self) { group in
            group.addTask { try await work() }
            group.addTask {
                try await Task.sleep(for: limit)
                return nil
            }
            defer { group.cancelAll() }
            guard let first = try await group.next(), let value = first else {
                throw RemoteAIError(vendor, .timedOut)
            }
            return value
        }
    }
}

struct UncheckedSendableBox<Value>: @unchecked Sendable {
    let value: Value
    init(_ value: Value) { self.value = value }
}

/// Cancels a streamed answer's URL task once no text has arrived for `limit`.
private final class RemoteAISilenceWatchdog: @unchecked Sendable {
    private let lock = NSLock()
    private var lastHeard = ContinuousClock.now
    private var didFire = false
    private var ticker: Task<Void, Never>?

    init(limit: Duration, task: URLSessionTask) {
        let tick = min(limit, .seconds(1))
        ticker = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(for: tick)
                guard let self, !Task.isCancelled else { return }
                let silent = self.lock.withLock { self.lastHeard.duration(to: .now) >= limit }
                if silent {
                    self.lock.withLock { self.didFire = true }
                    task.cancel()
                    return
                }
            }
        }
    }

    var fired: Bool { lock.withLock { didFire } }

    func heard() { lock.withLock { lastHeard = .now } }

    func stop() { ticker?.cancel() }
}
