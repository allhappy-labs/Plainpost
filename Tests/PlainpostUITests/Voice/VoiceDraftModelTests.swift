import Combine
import Foundation
import PlainpostAI
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// No microphone and no speech model here: `FakeTranscriber` stands in for both.
final class FakeTranscriber: VoiceTranscribing, @unchecked Sendable {
    private let lock = NSLock()
    private var _started = false, _cancelled = false, _engineRunning = false
    private var _interrupt: (@Sendable () -> Void)?
    var transcript = "Hello there"
    var startError: VoiceError?
    var prepareError: VoiceError?
    var download: [Double]?
    var finishHangs = false
    var finishDelay: Duration?

    var started: Bool { lock.withLock { _started } }
    var cancelled: Bool { lock.withLock { _cancelled } }
    var engineRunning: Bool { lock.withLock { _engineRunning } }

    func prepare(locale _: Locale) async throws -> VoicePreparation {
        if let prepareError { throw prepareError }
        guard let download else { return .ready }
        return .needsDownload(progress: AsyncStream { continuation in
            for value in download { continuation.yield(value) }
            continuation.finish()
        })
    }

    func start(levels: @escaping @Sendable (Float) -> Void, interrupted: @escaping @Sendable () -> Void) async throws {
        if let startError { throw startError }
        lock.withLock { _started = true; _engineRunning = true; _interrupt = interrupted }
        levels(0.5)
    }

    func changeAudioDevice() {
        lock.withLock { _interrupt }?()
    }

    func finish() async throws -> String {
        lock.withLock { _engineRunning = false }
        if finishHangs { try await Task.sleep(for: .seconds(120)) }
        if let finishDelay { try await Task.sleep(for: finishDelay) }
        return transcript
    }

    func cancel() async {
        lock.withLock { _cancelled = true; _engineRunning = false }
    }
}

@MainActor
final class VoiceDraftModelTests: XCTestCase {
    private final class Sink {
        var inserted: [String] = []
    }

    private func make(
        _ fake: FakeTranscriber, limit: Duration = .seconds(300), finishTimeout: Duration = .seconds(60)
    ) -> (VoiceDraftModel, Sink) {
        let sink = Sink()
        let model = VoiceDraftModel(
            makeTranscriber: { fake },
            insertRaw: { sink.inserted.append($0) },
            limit: limit, tick: .milliseconds(5), finishTimeout: finishTimeout
        )
        return (model, sink)
    }

    private func wait(until condition: @escaping @MainActor () -> Bool, file: StaticString = #filePath, line: UInt = #line) async {
        for _ in 0..<400 {
            if condition() { return }
            try? await Task.sleep(for: .milliseconds(5))
        }
        XCTFail("timed out", file: file, line: line)
    }

    private func isRecording(_ model: VoiceDraftModel) -> Bool {
        if case .recording = model.state { return true }
        return false
    }

    func testEscapeCancelsWithoutTouchingBodyAndStopsEngine() async {
        let fake = FakeTranscriber()
        let (model, sink) = make(fake)
        model.start()
        await wait { self.isRecording(model) }
        XCTAssertTrue(fake.engineRunning)
        model.cancel()
        await wait { fake.cancelled }
        XCTAssertFalse(fake.engineRunning, "the microphone is released")
        XCTAssertEqual(model.state, .idle)
        XCTAssertTrue(sink.inserted.isEmpty, "the body is left byte-identical")
    }

    func testCancelWhilePreparingNeverStartsRecording() async {
        let fake = FakeTranscriber()
        fake.download = [0.1]
        let (model, _) = make(fake)
        model.start()
        model.cancel()
        XCTAssertEqual(model.state, .idle)
        try? await Task.sleep(for: .milliseconds(50))
        XCTAssertFalse(fake.engineRunning)
    }

    /// The person's own words: they go in as said, never through AI.
    func testStopInsertsTranscriptAsIs() async {
        let fake = FakeTranscriber()
        fake.transcript = "um hello there"
        let (model, sink) = make(fake)
        model.start()
        await wait { self.isRecording(model) }
        model.stop()
        await wait { model.state == .idle }
        XCTAssertEqual(sink.inserted, ["um hello there"])
        XCTAssertNil(model.notice)
    }

    #if os(macOS)
    /// The keys compose and Ask Mail share: ↩ stops and the words go in; Esc drops a recording;
    /// typing goes nowhere; ⌘-keys and anything while idle are left to the window.
    func testDictationKeysStopCancelAndSwallowTyping() async {
        let fake = FakeTranscriber()
        let (model, sink) = make(fake)
        model.start()
        await wait { self.isRecording(model) }
        XCTAssertTrue(model.handle(.ignore))
        XCTAssertTrue(self.isRecording(model), "typing goes nowhere")
        XCTAssertFalse(model.handle(.pass))
        XCTAssertTrue(model.handle(.stop))
        await wait { model.state == .idle }
        XCTAssertEqual(sink.inserted, ["Hello there"])

        model.start()
        await wait { self.isRecording(model) }
        XCTAssertTrue(model.handle(.cancel))
        XCTAssertEqual(model.state, .idle)
        XCTAssertEqual(sink.inserted, ["Hello there"], "Esc drops the recording")
    }
    #endif

    /// Once recording has stopped, Esc doesn't throw away what was said.
    func testEscapeWhileTranscribingStillInsertsTheWords() async {
        let fake = FakeTranscriber()
        fake.finishDelay = .milliseconds(50)
        let (model, sink) = make(fake)
        model.start()
        await wait { self.isRecording(model) }
        model.stop()
        XCTAssertEqual(model.state, .writing)
        model.cancel()
        await wait { model.state == .idle }
        XCTAssertEqual(sink.inserted, ["Hello there"])
    }

    func testNothingSaidInsertsNothing() async {
        let fake = FakeTranscriber()
        fake.transcript = "  \n"
        let (model, sink) = make(fake)
        model.start()
        await wait { self.isRecording(model) }
        model.stop()
        await wait { model.state == .idle }
        XCTAssertTrue(sink.inserted.isEmpty)
        XCTAssertNil(model.notice, "nothing said, nothing to say about it")
    }

    func testDeniedMicrophoneShowsSettingsMessage() async {
        let fake = FakeTranscriber()
        fake.startError = .microphoneDenied
        let (model, _) = make(fake)
        model.start()
        await wait { model.state != .idle && !self.isPreparing(model) }
        #if os(macOS)
        XCTAssertEqual(
            model.state,
            .failed("Plainpost can't use the microphone. Allow it in System Settings › Privacy & Security › Microphone.")
        )
        #else
        XCTAssertEqual(model.state, .failed("Plainpost can't use the microphone. Allow it in Settings › Plainpost."))
        #endif
        XCTAssertTrue(model.offersMicrophoneSettings)
        XCTAssertEqual(VoiceDraftModel.microphoneSettingsURL.scheme, "x-apple.systempreferences")
        model.dismissFailure()
        XCTAssertEqual(model.state, .idle)
        XCTAssertFalse(model.offersMicrophoneSettings)
    }

    func testSpeechModelThatWontInstallSaysSo() async {
        let fake = FakeTranscriber()
        fake.startError = .speechModelNotInstalled
        let (model, _) = make(fake)
        model.start()
        await wait { model.state != .idle && !self.isPreparing(model) }
        XCTAssertEqual(model.state, .failed(VoiceDraftModel.modelMissingMessage))
        XCTAssertFalse(model.offersMicrophoneSettings)
    }

    func testUnavailableSaysSo() async {
        let fake = FakeTranscriber()
        fake.prepareError = .unavailable
        let (model, _) = make(fake)
        model.start()
        await wait { model.state != .idle && !self.isPreparing(model) }
        XCTAssertEqual(model.state, .failed(VoiceDraftModel.unavailableMessage))
    }

    private func isPreparing(_ model: VoiceDraftModel) -> Bool {
        if case .preparing = model.state { return true }
        return false
    }

    func testFiveMinuteLimitStopsAndProcesses() async {
        XCTAssertEqual(VoiceDraftModel.defaultLimit, .seconds(300))
        let fake = FakeTranscriber()
        let (model, sink) = make(fake, limit: .milliseconds(20))
        model.start()
        await wait { !sink.inserted.isEmpty }
        await wait { model.state == .idle }
        XCTAssertEqual(sink.inserted, ["Hello there"])
        XCTAssertEqual(model.notice, "Stopped at 5 minutes.")
    }

    func testDownloadProgressState() async {
        let fake = FakeTranscriber()
        fake.download = [0.25, 0.5]
        let (model, _) = make(fake)
        var seen: [VoiceDraftModel.State] = []
        let watching = model.$state.sink { seen.append($0) }
        model.start()
        await wait { self.isRecording(model) }
        watching.cancel()
        XCTAssertTrue(seen.contains(.preparing(0.25)), "\(seen)")
        XCTAssertTrue(seen.contains(.preparing(0.5)), "\(seen)")
        XCTAssertEqual(VoiceDraftModel.downloadingMessage, "Downloading speech model…")
        model.cancel()
    }

    func testLevelsKeepTheLastSixty() async {
        let fake = FakeTranscriber()
        let (model, _) = make(fake)
        for value in 0..<70 { model.append(level: Float(value)) }
        XCTAssertEqual(model.levels.count, 60)
        XCTAssertEqual(model.levels.last, 69)
    }

    // MARK: A composer that moved on

    func testWordsForADraftThatMovedOnAreKeptNotInsertedElsewhere() async {
        let fake = FakeTranscriber()
        let (model, sink) = make(fake)
        var token: UInt64 = 1
        var kept: [String] = []
        model.draftToken = { token }
        model.keepOrphan = { kept.append($0) }
        model.start()
        await wait { self.isRecording(model) }
        token = 2
        model.stop()
        await wait { model.state == .idle }
        XCTAssertEqual(kept, ["Hello there"])
        XCTAssertTrue(sink.inserted.isEmpty, "never into the next draft")
    }

    func testLeavingWhileRecordingFinishesAndKeepsTheWords() async {
        let fake = FakeTranscriber()
        let (model, sink) = make(fake)
        var kept: [String] = []
        model.keepOrphan = { kept.append($0) }
        model.start()
        await wait { self.isRecording(model) }
        model.composerWentAway()
        await wait { !kept.isEmpty }
        XCTAssertEqual(kept, ["Hello there"])
        XCTAssertFalse(fake.engineRunning)
        XCTAssertTrue(sink.inserted.isEmpty)
    }

    // MARK: One recording at a time

    func testCancelAndRecordAgainUsesANewTranscriberAndLeavesItRunning() async {
        var made: [FakeTranscriber] = []
        let model = VoiceDraftModel(makeTranscriber: {
            let fake = FakeTranscriber()
            made.append(fake)
            return fake
        }, tick: .milliseconds(5))
        model.start()
        await wait { self.isRecording(model) }
        model.cancel()
        model.start()
        await wait { self.isRecording(model) }
        try? await Task.sleep(for: .milliseconds(30))
        XCTAssertEqual(made.count, 2)
        XCTAssertTrue(made[0].cancelled)
        XCTAssertTrue(made[1].engineRunning, "the old one's clean-up can't stop the new recording")
        XCTAssertFalse(made[1].cancelled)
        model.cancel()
    }

    // MARK: The audio device

    func testADeviceChangeStopsAndKeepsWhatWasSaid() async {
        let fake = FakeTranscriber()
        let (model, sink) = make(fake)
        model.start()
        await wait { self.isRecording(model) }
        fake.changeAudioDevice()
        await wait { model.state == .idle }
        XCTAssertEqual(sink.inserted, ["Hello there"])
        XCTAssertEqual(model.notice, VoiceDraftModel.deviceChangedMessage)
    }

    // MARK: Keys and copy

    func testReturnDismissesAFailure() async {
        let fake = FakeTranscriber()
        fake.startError = .unavailable
        let (model, _) = make(fake)
        model.start()
        await wait { model.state != .idle && !self.isPreparing(model) }
        model.confirm()
        XCTAssertEqual(model.state, .idle)
    }

    // MARK: Where the words go

    func testSpacingAroundInsertedWords() {
        let composer = ComposerViewModel(composer: FanOutDraftSession())
        composer.prepareNewMessage()
        composer.bodyMarkdown = "see you"
        composer.body.selection = NSRange(location: 0, length: 0)
        composer.insertDictation("hello")
        XCTAssertEqual(composer.bodyMarkdown, "hello see you", "a space before text after the caret")

        composer.bodyMarkdown = "On Mon, Ann wrote:\n> hi"
        composer.body.selection = NSRange(location: 0, length: 0)
        composer.insertDictation("hello there")
        XCTAssertTrue(composer.bodyMarkdown.hasPrefix("hello there\n\nOn Mon, Ann wrote:"), composer.bodyMarkdown)
    }

    func testDictationGoesAboveQuotedMail() async throws {
        let composer = ComposerViewModel(composer: FanOutDraftSession())
        composer.prepareNewMessage()
        composer.bodyMarkdown = "\n\n" + TemplateResolver.forwardedMessageHeader + "\nOld"
        composer.body.selection = NSRange(location: composer.bodyMarkdown.utf16.count, length: 0)
        composer.insertDictation("said words")
        XCTAssertTrue(composer.bodyMarkdown.hasPrefix("said words"), composer.bodyMarkdown)
        XCTAssertTrue(composer.bodyMarkdown.contains(TemplateResolver.forwardedMessageHeader))
    }

    func testInsertedTranscriptIsSeparatedFromTheWordBeforeIt() {
        let composer = ComposerViewModel(composer: FanOutDraftSession())
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hi Anna,"
        composer.body.selection = NSRange(location: 8, length: 0)
        composer.insertDictation("see you then")
        XCTAssertEqual(composer.bodyMarkdown, "Hi Anna, see you then")
    }

    /// A transcriber that never answers doesn't hold the composer: Esc, ✕ and Send wait on this state.
    func testAFinishThatHangsFailsAfterTheTimeout() async {
        let fake = FakeTranscriber()
        fake.finishHangs = true
        let (model, sink) = make(fake, finishTimeout: .milliseconds(50))
        model.start()
        await wait { model.isRecording }
        model.stop()
        await wait { model.state == .failed(VoiceDraftModel.couldntTranscribeMessage) }
        XCTAssertEqual(model.state, .failed(VoiceDraftModel.couldntTranscribeMessage))
        await wait { fake.cancelled }
        XCTAssertTrue(fake.cancelled, "the microphone is let go")
        model.cancel()
        XCTAssertEqual(model.state, .idle)
        XCTAssertEqual(sink.inserted, [])
    }
}

final class VoiceAppendingTests: XCTestCase {
    func testAppendsAfterTypedTextWithOneSpace() {
        XCTAssertEqual(VoiceDraftModel.appending("find the invoice", to: ""), "find the invoice")
        XCTAssertEqual(VoiceDraftModel.appending("from Maria", to: "Find mail"), "Find mail from Maria")
        XCTAssertEqual(VoiceDraftModel.appending(" from Maria ", to: "Find mail "), "Find mail from Maria")
        XCTAssertEqual(VoiceDraftModel.appending("  ", to: "Find mail"), "Find mail")
    }
}
