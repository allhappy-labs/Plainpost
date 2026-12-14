import Combine
import Foundation
import PlainpostCore

/// Dictating into a draft: asks for the model and the microphone, records up to five minutes
/// while the waveform follows, then puts what was said into the body as said. It's transcribed
/// on this device and never sent to AI; Improve and the other writing tools are there after.
/// When the draft the words were meant for is gone, they're kept for the person to copy; they're
/// never lost or put in another draft. Each recording gets a transcriber of its own, so a quick
/// Cancel and record again can't touch the new one.
@MainActor
final class VoiceDraftModel: ObservableObject {
    enum State: Equatable {
        case idle
        /// Getting ready; the fraction while the speech model downloads.
        case preparing(Double?)
        case recording(elapsed: Duration)
        /// Waiting for the transcriber's last words.
        case writing
        case failed(String)
    }

    @Published private(set) var state: State = .idle
    /// The last 60 loudness samples, 0–1.
    @Published private(set) var levels: [Float] = []
    /// What to say after recording ends, in the composer's status.
    @Published private(set) var notice: String?
    /// The failure is the denied microphone: offer System Settings.
    @Published private(set) var offersMicrophoneSettings = false

    /// Puts the words in the draft. The composer connects these when it appears.
    var insertRaw: (String) -> Void
    /// Which draft the composer holds; it changes when the composer moves on.
    var draftToken: () -> UInt64 = { 0 }
    /// Words whose draft is gone.
    var keepOrphan: (String) -> Void = { _ in }

    static let defaultLimit: Duration = .seconds(300)
    /// The transcriber's last words have this long.
    static let defaultFinishTimeout: Duration = .seconds(60)
    static let downloadingMessage = "Downloading speech model…"
    #if os(macOS)
    static let deniedMessage = "Plainpost can't use the microphone. Allow it in System Settings › Privacy & Security › Microphone."
    #else
    static let deniedMessage = "Plainpost can't use the microphone. Allow it in Settings › Plainpost."
    #endif
    static var unavailableMessage: String { "Dictation isn't available on this \(NodeAccountCopy.thisDevice)." }
    static let modelMissingMessage = "The speech model couldn't be downloaded. Check your connection and try again."
    static let couldntTranscribeMessage = "Plainpost couldn't turn that into text. Try again."
    static let limitMessage = "Stopped at 5 minutes."
    #if os(macOS)
    static let deviceChangedMessage = "The microphone changed, so recording stopped. Kept what you said."
    #else
    /// The microphone changed, or a call or another app took the audio.
    static let deviceChangedMessage = "Recording stopped. Kept what you said."
    #endif
    static let microphoneSettingsURL = URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_Microphone")!

    private let makeTranscriber: @MainActor () -> any VoiceTranscribing
    private let limit: Duration
    private let finishTimeout: Duration
    private let tick: Duration
    private var transcriber: (any VoiceTranscribing)?
    private var preparing: Task<Void, Never>?
    private var timer: Task<Void, Never>?
    /// The cancelled recording still letting go of the microphone; the next one waits for it.
    private var cleanup: Task<Void, Never>?
    /// Advances on Start and on anything that takes the words away from a step still waiting.
    private var generation: UInt64 = 0
    /// The draft this recording began on.
    private var startedOnDraft: UInt64 = 0
    private var composerIsGone = false

    init(
        makeTranscriber: @escaping @MainActor () -> any VoiceTranscribing,
        insertRaw: @escaping (String) -> Void = { _ in },
        limit: Duration = VoiceDraftModel.defaultLimit,
        tick: Duration = .milliseconds(250),
        finishTimeout: Duration = VoiceDraftModel.defaultFinishTimeout
    ) {
        self.finishTimeout = finishTimeout
        self.makeTranscriber = makeTranscriber
        self.insertRaw = insertRaw
        self.limit = limit
        self.tick = tick
    }

    /// Recording or on its way there: the voice bar has the footer.
    var isActive: Bool { state != .idle }

    /// `words` after what's typed in a plain text input, with a space between when neither
    /// side has one.
    nonisolated static func appending(_ words: String, to text: String) -> String {
        let words = words.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !words.isEmpty else { return text }
        guard let last = text.last, !last.isWhitespace else { return text + words }
        return text + " " + words
    }

    var isRecording: Bool {
        if case .recording = state { return true }
        return false
    }

    private var isFailed: Bool {
        if case .failed = state { return true }
        return false
    }

    /// The words may still go in the draft they were said for.
    private var isOnItsDraft: Bool { !composerIsGone && draftToken() == startedOnDraft }

    func start() {
        guard state == .idle || isFailed else { return }
        generation &+= 1
        let started = generation
        let session = makeTranscriber()
        transcriber = session
        startedOnDraft = draftToken()
        composerIsGone = false
        notice = nil
        offersMicrophoneSettings = false
        levels = []
        state = .preparing(nil)
        let previous = cleanup
        preparing = Task { [weak self] in
            await previous?.value
            do {
                if case let .needsDownload(progress) = try await session.prepare(locale: .current) {
                    for await fraction in progress {
                        guard let self, self.generation == started else { return }
                        self.state = .preparing(fraction)
                    }
                }
                guard let self, self.generation == started else { return }
                try await session.start(
                    levels: { [weak self] level in
                        Task { @MainActor in self?.append(level: level) }
                    },
                    interrupted: { [weak self] in
                        Task { @MainActor in self?.microphoneChanged(started) }
                    }
                )
                guard self.generation == started else {
                    // Cancelled while the microphone was starting.
                    await session.cancel()
                    return
                }
                self.beginRecording(started)
            } catch {
                guard let self, self.generation == started else { return }
                self.fail(error)
            }
        }
    }

    /// Stop (✓): the words go where they go.
    func stop() {
        guard isRecording else { return }
        finishRecording(notice: nil)
    }

    /// ↩: Stop while recording; OK on a failure.
    func confirm() {
        if isFailed { dismissFailure() } else { stop() }
    }

    /// Esc or Cancel. Before there are words the body stays as it was and the microphone is
    /// released; once recording has stopped, the words still go in.
    func cancel() {
        switch state {
        case .idle, .writing: break
        case .failed: dismissFailure()
        case .preparing, .recording:
            dropRecording()
        }
    }

    /// The composer left the screen. What was said is finished and kept, since nothing here
    /// can hold it; a recording that hasn't begun just stops.
    func composerWentAway() {
        composerIsGone = true
        switch state {
        case .idle, .writing: break
        case .failed: dismissFailure()
        case .preparing: dropRecording()
        case .recording: finishRecording(notice: nil)
        }
    }

    func dismissFailure() {
        guard isFailed else { return }
        state = .idle
        offersMicrophoneSettings = false
    }

    func append(level: Float) {
        levels.append(level)
        if levels.count > 60 { levels.removeFirst(levels.count - 60) }
    }

    private func dropRecording() {
        generation &+= 1
        preparing?.cancel()
        preparing = nil
        timer?.cancel()
        timer = nil
        state = .idle
        levels = []
        if let session = transcriber {
            let earlier = cleanup
            cleanup = Task {
                await earlier?.value
                await session.cancel()
            }
        }
        transcriber = nil
    }

    private func microphoneChanged(_ started: UInt64) {
        guard generation == started, isRecording else { return }
        finishRecording(notice: Self.deviceChangedMessage)
    }

    private func beginRecording(_ started: UInt64) {
        state = .recording(elapsed: .zero)
        let began = ContinuousClock.now
        timer = Task { [weak self, tick, limit] in
            while !Task.isCancelled {
                try? await Task.sleep(for: tick)
                guard let self, self.generation == started, self.isRecording else { return }
                let elapsed = ContinuousClock.now - began
                if elapsed >= limit {
                    self.finishRecording(notice: Self.limitMessage)
                    return
                }
                self.state = .recording(elapsed: elapsed)
            }
        }
    }

    private func finishRecording(notice stopNotice: String?) {
        timer?.cancel()
        timer = nil
        state = .writing
        guard let session = transcriber else { return }
        transcriber = nil
        let started = generation
        // While the last words are awaited Esc, ✕ and Send wait too: they get this long. Words that
        // come later have nowhere to go.
        let deadline = Task { [weak self, finishTimeout] in
            try? await Task.sleep(for: finishTimeout)
            guard !Task.isCancelled, let self, self.generation == started else { return }
            self.generation &+= 1
            self.state = self.composerIsGone ? .idle : .failed(Self.couldntTranscribeMessage)
            Task { await session.cancel() }
        }
        // Holds the model: a composer that left still gets its words kept.
        Task {
            defer { deadline.cancel() }
            let transcript: String
            do {
                transcript = try await session.finish()
                deadline.cancel()
            } catch {
                guard generation == started else { return }
                if composerIsGone {
                    state = .idle
                } else {
                    state = .failed(Self.couldntTranscribeMessage)
                }
                return
            }
            guard generation == started else { return }
            deliver(transcript, notice: stopNotice)
        }
    }

    /// As said, into its draft while it's still there; otherwise kept.
    private func deliver(_ transcript: String, notice stopNotice: String?) {
        state = .idle
        // Nothing said: nothing goes in and nothing is said about it.
        guard !transcript.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            notice = nil
            return
        }
        notice = stopNotice
        if isOnItsDraft { insertRaw(transcript) } else { keepOrphan(transcript) }
    }

    private func fail(_ error: Error) {
        let voiceError = error as? VoiceError
        offersMicrophoneSettings = voiceError == .microphoneDenied
        let message = switch voiceError {
        case .microphoneDenied: Self.deniedMessage
        case .speechModelNotInstalled: Self.modelMissingMessage
        default: Self.unavailableMessage
        }
        state = .failed(message)
    }
}
