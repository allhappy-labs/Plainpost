import Foundation
import PlainpostCore

public struct TranslateMessageInput: Equatable, Sendable {
    public let messageID: MessageID
    public let targetLanguageID: String
    public let targetLanguageName: String

    public init(
        messageID: MessageID,
        targetLanguageID: String,
        targetLanguageName: String
    ) {
        self.messageID = messageID
        self.targetLanguageID = targetLanguageID
        self.targetLanguageName = targetLanguageName
    }
}

public struct MessageTranslationResult: Equatable, Sendable {
    public let messageID: MessageID
    public let renderedBody: RenderedEmailBody
    public let sourceFingerprint: String
    public let providerID: String
    public let modelID: String
    public let targetLanguageID: String
    public let wasCached: Bool
    /// False when some text kept its source wording because the model never returned it.
    /// Such a result is shown but not cached, so the next Translate tries again.
    public let isComplete: Bool

    public init(
        messageID: MessageID,
        renderedBody: RenderedEmailBody,
        sourceFingerprint: String,
        providerID: String,
        modelID: String,
        targetLanguageID: String,
        wasCached: Bool,
        isComplete: Bool = true
    ) {
        self.messageID = messageID
        self.renderedBody = renderedBody
        self.sourceFingerprint = sourceFingerprint
        self.providerID = providerID
        self.modelID = modelID
        self.targetLanguageID = targetLanguageID
        self.wasCached = wasCached
        self.isComplete = isComplete
    }
}

/// A message part-way through translation: the body with what is translated so far in
/// place and the source text everywhere else, and how far along it is.
public struct MailTranslationProgress: Equatable, Sendable {
    public let messageID: MessageID
    public let targetLanguageID: String
    /// The fingerprint of the source body this is a translation of.
    public let sourceFingerprint: String
    public let renderedBody: RenderedEmailBody
    public let translatedSegmentCount: Int
    public let totalSegmentCount: Int

    public init(
        messageID: MessageID,
        targetLanguageID: String,
        sourceFingerprint: String,
        renderedBody: RenderedEmailBody,
        translatedSegmentCount: Int,
        totalSegmentCount: Int
    ) {
        self.messageID = messageID
        self.targetLanguageID = targetLanguageID
        self.sourceFingerprint = sourceFingerprint
        self.renderedBody = renderedBody
        self.translatedSegmentCount = translatedSegmentCount
        self.totalSegmentCount = totalSegmentCount
    }
}

public final class LocalMailTranslationService<Store: LocalAIStore> {
    private let provider: any AIProvider
    private let store: Store

    public init(provider: any AIProvider, store: Store) {
        self.provider = provider
        self.store = store
    }

    public func cachedTranslation(
        _ input: TranslateMessageInput
    ) throws -> MessageTranslationResult? {
        guard let message = activeMessage(id: input.messageID),
              let cached = try store.cachedTranslation(
                  messageID: input.messageID,
                  targetLanguageID: input.targetLanguageID
              )
        else {
            return nil
        }

        let sourceFingerprint = MailTranslationFingerprint.message(message)
        guard cached.sourceFingerprint == sourceFingerprint,
              cached.targetLanguageID == input.targetLanguageID,
              cached.providerID == provider.id,
              cached.modelID == provider.chatModelID,
              cached.contractVersion == MailTranslationContract.version
        else {
            return nil
        }

        let renderedBody = MailTranslationDocument.renderTranslatedBody(
            cached.translatedBody,
            kind: cached.bodyKind
        )
        guard activeSourceFingerprint(for: message.id) == sourceFingerprint else {
            return nil
        }
        return MessageTranslationResult(
            messageID: message.id,
            renderedBody: renderedBody,
            sourceFingerprint: sourceFingerprint,
            providerID: cached.providerID,
            modelID: cached.modelID,
            targetLanguageID: cached.targetLanguageID,
            wasCached: true
        )
    }

    /// Translates one message's body in place. The text goes to the provider in small
    /// groups, several at once for a remote provider and one at a time for one that runs on
    /// this device. A piece the model leaves out is asked for once more; a request that fails
    /// is tried once more. Whatever is still untranslated keeps its source text, and such an
    /// incomplete result is returned without being cached. When every request fails, the
    /// first failure is thrown.
    ///
    /// - Parameter onProgress: called with the partly translated body while pieces arrive,
    ///   at most about three times a second, and once more when the last piece is in. It
    ///   may be called from any task.
    public func translateMessage(
        _ input: TranslateMessageInput,
        actor: Actor,
        expectedDirectSourceGeneration: Int64? = nil,
        onProgress: (@Sendable (MailTranslationProgress) -> Void)? = nil
    ) async throws -> MessageTranslationResult {
        try AIUsagePolicy.validateSummary(actor: actor)
        if let cached = try cachedTranslation(input) {
            return cached
        }
        guard let message = activeMessage(id: input.messageID) else {
            throw AIProviderError.notFound("Message not found.")
        }

        let sourceFingerprint = MailTranslationFingerprint.message(message)
        let sourceBody = if let html = message.bodyHTML {
            EmailBodyRenderer.render(.html(html))
        } else {
            RenderedEmailBody(
                kind: .plainText,
                safeText: message.body,
                blockedRemoteImageURLs: []
            )
        }
        let prepared = try MailTranslationDocument.prepare(sourceBody)
        let plan = MailTranslationPlan(segments: prepared.segments, bodyKind: prepared.bodyKind)
        let collector = MailTranslationCollector(
            input: input,
            sourceFingerprint: sourceFingerprint,
            prepared: prepared,
            plan: plan,
            onProgress: onProgress
        )
        let chunks = plan.chunks(
            maxPieces: Self.chunkPieceLimit,
            maxUTF8Bytes: min(Self.chunkUTF8Limit, translationBatchUTF8Limit)
        )
        defer { collector.stop() }
        let failures = try await Self.translate(
            chunks,
            with: provider,
            input: input,
            collector: collector
        )
        collector.reportProgress()
        if let failure = failures.first, failures.count == chunks.count {
            throw failure
        }
        let pieceTranslations = collector.pieceTranslations
        guard plan.pieces.isEmpty || !pieceTranslations.isEmpty else {
            throw MailTranslationDocumentError.invalidSegmentIdentity
        }
        let isComplete = pieceTranslations.count == plan.pieces.count
        let renderedBody = prepared.reconstruct(
            partial: plan.segmentTranslations(pieceTranslations)
        )
        try Task.checkCancellation()
        guard activeSourceFingerprint(for: message.id) == sourceFingerprint else {
            throw sourceChangedError
        }
        guard isComplete else {
            return MessageTranslationResult(
                messageID: message.id,
                renderedBody: renderedBody,
                sourceFingerprint: sourceFingerprint,
                providerID: provider.id,
                modelID: provider.chatModelID,
                targetLanguageID: input.targetLanguageID,
                wasCached: false,
                isComplete: false
            )
        }

        let now = Date()
        let translation = CachedMessageTranslation(
                messageID: message.id,
                targetLanguageID: input.targetLanguageID,
                sourceFingerprint: sourceFingerprint,
                providerID: provider.id,
                modelID: provider.chatModelID,
                contractVersion: MailTranslationContract.version,
                bodyKind: renderedBody.kind,
                translatedBody: renderedBody.safeHTML ?? renderedBody.safeText,
                createdAt: now,
                updatedAt: now
            )
        let saveResult: MailTranslationCacheSaveResult
        if let expectedDirectSourceGeneration {
            saveResult = try store.compareAndSaveCachedTranslation(
                translation,
                expectedSourceFingerprint: sourceFingerprint,
                expectedDirectSourceGeneration: expectedDirectSourceGeneration
            )
        } else {
            saveResult = try store.compareAndSaveCachedTranslation(
                translation,
                expectedSourceFingerprint: sourceFingerprint
            )
        }
        guard saveResult == .saved else {
            throw sourceChangedError
        }
        guard activeSourceFingerprint(for: message.id) == sourceFingerprint else {
            throw sourceChangedError
        }

        return MessageTranslationResult(
            messageID: message.id,
            renderedBody: renderedBody,
            sourceFingerprint: sourceFingerprint,
            providerID: provider.id,
            modelID: provider.chatModelID,
            targetLanguageID: input.targetLanguageID,
            wasCached: false
        )
    }

    /// A request carries at most this many pieces, so its first lines come back quickly.
    static var chunkPieceLimit: Int { 40 }
    /// A request carries at most about this much text.
    static var chunkUTF8Limit: Int { 2_500 }
    /// How many requests a remote provider gets at once.
    static var remoteRequestLimit: Int { 5 }

    /// Runs every chunk, as many at once as the provider takes, and returns the failure of
    /// each chunk that ended in one. Cancellation and a reply from the wrong model throw,
    /// which stops the requests still running.
    private static func translate(
        _ chunks: [[AITranslationSegment]],
        with provider: any AIProvider,
        input: TranslateMessageInput,
        collector: MailTranslationCollector
    ) async throws -> [any Error] {
        let requestLimit = provider.capabilities.runsLocally ? 1 : remoteRequestLimit
        return try await withThrowingTaskGroup(of: (any Error)?.self) { group in
            var waiting = chunks.makeIterator()
            func startNext() {
                guard let chunk = waiting.next() else { return }
                group.addTask {
                    try await translate(chunk, with: provider, input: input, collector: collector)
                }
            }

            for _ in 0..<requestLimit {
                startNext()
            }
            var failures: [any Error] = []
            while let failure = try await group.next() {
                if let failure {
                    failures.append(failure)
                }
                try Task.checkCancellation()
                startNext()
            }
            return failures
        }
    }

    /// Translates one chunk: the request, then one more for whatever is still missing,
    /// whether the reply left pieces out or the request failed. Returns the failure the
    /// chunk ended in, if any.
    private static func translate(
        _ chunk: [AITranslationSegment],
        with provider: any AIProvider,
        input: TranslateMessageInput,
        collector: MailTranslationCollector
    ) async throws -> (any Error)? {
        var remaining = chunk
        var failure: (any Error)?
        for _ in 0..<2 {
            try Task.checkCancellation()
            let requested = Set(remaining.map(\.id))
            let record: @Sendable (AITranslatedSegment) -> Void = { segment in
                guard requested.contains(segment.id) else { return }
                collector.record(segment)
            }
            let response: AITranslationResponse?
            do {
                response = try await provider.translate(
                    AITranslationRequest(
                        targetLanguageID: input.targetLanguageID,
                        targetLanguageName: input.targetLanguageName,
                        segments: remaining
                    ),
                    onSegment: record
                )
                failure = nil
            } catch {
                if error is CancellationError || Task.isCancelled {
                    throw CancellationError()
                }
                response = nil
                failure = error
            }
            if let response {
                guard response.modelID == provider.chatModelID else {
                    throw PlainpostError.validationFailed(
                        "Translation response model does not match the configured provider model."
                    )
                }
                response.segments.forEach(record)
            }

            remaining = remaining.filter { !collector.hasTranslation(forPiece: $0.id) }
            if remaining.isEmpty {
                failure = nil
                break
            }
            if let failure, (failure as? RemoteAIError)?.failure.isPermanent == true {
                break
            }
        }
        return failure
    }

    private var translationBatchUTF8Limit: Int {
        max(1_024, provider.capabilities.maxContextTokens / 2)
    }

    private func activeMessage(id: MessageID) -> MessageSummary? {
        store.message(id: id).flatMap { $0.isDeleted ? nil : $0 }
    }

    private func activeSourceFingerprint(for id: MessageID) -> String? {
        activeMessage(id: id).map(MailTranslationFingerprint.message)
    }

    private var sourceChangedError: PlainpostError {
        .validationFailed("Message changed during translation.")
    }
}

/// Gathers a message's translated pieces as they arrive from several requests at once, and
/// reports the partly translated body: the first piece at once, then no more often than
/// `progressInterval`, with nothing that arrived in between left unreported.
private final class MailTranslationCollector: @unchecked Sendable {
    /// The least time between two progress reports.
    static let progressInterval: Duration = .milliseconds(300)

    private let input: TranslateMessageInput
    private let sourceFingerprint: String
    private let prepared: PreparedMailTranslation
    private let plan: MailTranslationPlan
    private let onProgress: (@Sendable (MailTranslationProgress) -> Void)?
    private let lock = NSLock()
    private var translations: [String: String] = [:]
    private var reportedPieceCount = 0
    private var lastReport: ContinuousClock.Instant?
    private var delayedReport: Task<Void, Never>?
    private var isStopped = false

    init(
        input: TranslateMessageInput,
        sourceFingerprint: String,
        prepared: PreparedMailTranslation,
        plan: MailTranslationPlan,
        onProgress: (@Sendable (MailTranslationProgress) -> Void)?
    ) {
        self.input = input
        self.sourceFingerprint = sourceFingerprint
        self.prepared = prepared
        self.plan = plan
        self.onProgress = onProgress
    }

    var pieceTranslations: [String: String] {
        lock.withLock { translations }
    }

    func hasTranslation(forPiece id: String) -> Bool {
        lock.withLock { translations[id] != nil }
    }

    /// Keeps a piece's first translation. An empty one counts as missing: putting it in
    /// place would delete the text.
    func record(_ segment: AITranslatedSegment) {
        guard !segment.translation.unicodeScalars.allSatisfy(\.properties.isWhitespace) else {
            return
        }
        lock.withLock {
            guard translations[segment.id] == nil else { return }
            translations[segment.id] = segment.translation
            guard onProgress != nil, !isStopped else { return }
            let now = ContinuousClock.now
            let sinceLastReport = lastReport.map { now - $0 } ?? Self.progressInterval
            if sinceLastReport >= Self.progressInterval {
                reportLocked(at: now)
            } else if delayedReport == nil {
                let delay = Self.progressInterval - sinceLastReport
                delayedReport = Task { [weak self] in
                    try? await Task.sleep(for: delay)
                    self?.reportDelayed()
                }
            }
        }
    }

    /// Reports now whatever has arrived since the last report.
    func reportProgress() {
        lock.withLock { reportLocked(at: .now) }
    }

    /// Ends reporting: nothing is reported after the translation has returned or thrown.
    func stop() {
        lock.withLock {
            isStopped = true
            delayedReport?.cancel()
            delayedReport = nil
        }
    }

    private func reportDelayed() {
        lock.withLock {
            delayedReport = nil
            reportLocked(at: .now)
        }
    }

    /// Reports are made under the lock so they reach the listener in order.
    private func reportLocked(at now: ContinuousClock.Instant) {
        guard let onProgress, !isStopped, translations.count > reportedPieceCount else { return }
        reportedPieceCount = translations.count
        lastReport = now
        onProgress(
            MailTranslationProgress(
                messageID: input.messageID,
                targetLanguageID: input.targetLanguageID,
                sourceFingerprint: sourceFingerprint,
                renderedBody: prepared.reconstruct(partial: plan.segmentTranslations(translations)),
                translatedSegmentCount: plan.translatedSegmentCount(for: translations.keys),
                totalSegmentCount: plan.translatableSegmentCount
            )
        )
    }
}
