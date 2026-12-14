import AVFAudio
import Foundation
import Speech

/// Whether the speech model for a locale is on this device.
public enum VoicePreparation: Sendable {
    case ready
    /// It's being downloaded: progress from 0 to 1, ending when the download does.
    case needsDownload(progress: AsyncStream<Double>)
}

public enum VoiceError: Error, Equatable {
    case microphoneDenied
    /// Nothing here can record or transcribe (no such recogniser, no microphone).
    case unavailable
    /// The speech model's download didn't finish.
    case speechModelNotInstalled
    case tooLong
}

/// What turns the microphone into text; tests use a fake, so no audio is recorded there.
public protocol VoiceTranscribing: AnyObject, Sendable {
    func prepare(locale: Locale) async throws -> VoicePreparation
    /// Starts recording. Asks for the microphone the first time. `levels` gets 0–1, off the main
    /// actor. `interrupted` says the audio device changed, which ends what can be recorded; `finish`
    /// still returns what was said. Throws `VoiceError.microphoneDenied`, `.unavailable` or
    /// `.speechModelNotInstalled`.
    func start(levels: @escaping @Sendable (Float) -> Void, interrupted: @escaping @Sendable () -> Void) async throws
    /// Stops recording and returns everything said.
    func finish() async throws -> String
    /// Stops recording, releases the microphone and drops what was said.
    func cancel() async
}

/// What composers make their transcriber with. The seeded Debug app replaces it, so its UI can be
/// driven with no microphone.
public enum ComposeVoice {
    @MainActor public static var makeTranscriber: () -> any VoiceTranscribing = { SpeechAnalyzerTranscriber() }
}

/// On-device transcription with `SpeechAnalyzer` + `SpeechTranscriber`, fed by an `AVAudioEngine`
/// input tap. Checked against the macOS 26/27 SDK: this runs with `SFSpeechRecognizer`
/// authorization still undetermined, so only the microphone asks permission. The asset request
/// is the truth about the model: nil means it's installed, while `AssetInventory.status` can read
/// `.supported` for a model that's already there.
///
/// One recording per instance: `VoiceDraftModel` makes a new one each time.
public actor SpeechAnalyzerTranscriber: VoiceTranscribing {
    private var transcriber: SpeechTranscriber?
    private var analyzer: SpeechAnalyzer?
    private var results: Task<String, Error>?
    private var input: AsyncStream<AnalyzerInput>.Continuation?
    private var engine: AVAudioEngine?
    private var configurationObserver: (any NSObjectProtocol)?
    #if os(iOS)
    /// A call, another app taking the audio, or headphones coming or going.
    private var sessionObservers: [any NSObjectProtocol] = []
    #endif

    public init() {}

    public func prepare(locale: Locale) async throws -> VoicePreparation {
        guard SpeechTranscriber.isAvailable else { throw VoiceError.unavailable }
        let supported = await SpeechTranscriber.supportedLocale(equivalentTo: locale)
        let fallback = await SpeechTranscriber.supportedLocale(equivalentTo: Locale(identifier: "en-US"))
        guard let chosen = supported ?? fallback else { throw VoiceError.unavailable }
        let transcriber = SpeechTranscriber(locale: chosen, preset: .transcription)
        self.transcriber = transcriber
        guard let request = try await AssetInventory.assetInstallationRequest(supporting: [transcriber]) else {
            return .ready
        }
        return .needsDownload(progress: AsyncStream { continuation in
            nonisolated(unsafe) let observation = request.progress.observe(\.fractionCompleted, options: [.initial, .new]) { progress, _ in
                continuation.yield(progress.fractionCompleted)
            }
            let download = Task {
                // A failed download shows when `start` finds the model still missing.
                try? await request.downloadAndInstall()
                observation.invalidate()
                continuation.finish()
            }
            continuation.onTermination = { _ in download.cancel() }
        })
    }

    public func start(levels: @escaping @Sendable (Float) -> Void, interrupted: @escaping @Sendable () -> Void) async throws {
        guard let transcriber else { throw VoiceError.unavailable }
        guard try await AssetInventory.assetInstallationRequest(supporting: [transcriber]) == nil else {
            throw VoiceError.speechModelNotInstalled
        }
        guard await Self.microphoneAllowed() else { throw VoiceError.microphoneDenied }
        guard let analyzerFormat = await SpeechAnalyzer.bestAvailableAudioFormat(compatibleWith: [transcriber]) else {
            throw VoiceError.unavailable
        }
        #if os(iOS)
        // The iPhone records only once its audio session says so.
        do {
            let session = AVAudioSession.sharedInstance()
            try session.setCategory(.record, mode: .measurement, options: [.duckOthers])
            try session.setActive(true, options: .notifyOthersOnDeactivation)
        } catch {
            try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
            throw VoiceError.unavailable
        }
        // A start that fails from here on gives the audio back, so other apps' sound isn't left ducked.
        var started = false
        defer {
            if !started { try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation) }
        }
        #endif
        let engine = AVAudioEngine()
        let inputFormat = engine.inputNode.outputFormat(forBus: 0)
        guard inputFormat.sampleRate > 0, inputFormat.channelCount > 0,
              let converter = AVAudioConverter(from: inputFormat, to: analyzerFormat) else {
            throw VoiceError.unavailable
        }

        let results = Task.detached { () -> String in
            var text = ""
            for try await result in transcriber.results where result.isFinal {
                text += String(result.text.characters)
            }
            return text
        }
        self.results = results
        let (stream, input) = AsyncStream.makeStream(of: AnalyzerInput.self)
        let analyzer = SpeechAnalyzer(modules: [transcriber])
        do {
            try await analyzer.start(inputSequence: stream)
        } catch {
            results.cancel()
            self.results = nil
            throw VoiceError.unavailable
        }
        self.analyzer = analyzer
        self.input = input

        Self.installTap(on: engine, format: inputFormat, converter: converter, analyzerFormat: analyzerFormat,
                        input: input, levels: levels)
        configurationObserver = NotificationCenter.default.addObserver(
            forName: .AVAudioEngineConfigurationChange, object: engine, queue: nil
        ) { _ in interrupted() }
        #if os(iOS)
        let center = NotificationCenter.default
        sessionObservers = [
            center.addObserver(forName: AVAudioSession.interruptionNotification, object: nil, queue: nil) { note in
                let began = (note.userInfo?[AVAudioSessionInterruptionTypeKey] as? UInt)
                    .flatMap(AVAudioSession.InterruptionType.init(rawValue:)) == .began
                if began { interrupted() }
            },
            center.addObserver(forName: AVAudioSession.routeChangeNotification, object: nil, queue: nil) { note in
                let reason = (note.userInfo?[AVAudioSessionRouteChangeReasonKey] as? UInt)
                    .flatMap(AVAudioSession.RouteChangeReason.init(rawValue:))
                if reason == .oldDeviceUnavailable || reason == .newDeviceAvailable { interrupted() }
            },
        ]
        #endif
        engine.prepare()
        do {
            try engine.start()
        } catch {
            self.engine = engine
            await cancel()
            throw VoiceError.unavailable
        }
        self.engine = engine
        #if os(iOS)
        started = true
        #endif
    }

    public func finish() async throws -> String {
        stopEngine()
        input?.finish()
        input = nil
        try await analyzer?.finalizeAndFinishThroughEndOfInput()
        analyzer = nil
        defer { results = nil }
        return try await results?.value ?? ""
    }

    public func cancel() async {
        stopEngine()
        input?.finish()
        input = nil
        await analyzer?.cancelAndFinishNow()
        analyzer = nil
        results?.cancel()
        results = nil
    }

    private func stopEngine() {
        if let configurationObserver { NotificationCenter.default.removeObserver(configurationObserver) }
        configurationObserver = nil
        #if os(iOS)
        sessionObservers.forEach(NotificationCenter.default.removeObserver)
        sessionObservers = []
        #endif
        guard let engine else { return }
        engine.stop()
        engine.inputNode.removeTap(onBus: 0)
        self.engine = nil
        #if os(iOS)
        // Other apps' audio comes back.
        try? AVAudioSession.sharedInstance().setActive(false, options: .notifyOthersOnDeactivation)
        #endif
    }

    /// Off the actor: the tap runs on the audio thread.
    private nonisolated static func installTap(
        on engine: AVAudioEngine, format: AVAudioFormat, converter: AVAudioConverter, analyzerFormat: AVAudioFormat,
        input: AsyncStream<AnalyzerInput>.Continuation, levels: @escaping @Sendable (Float) -> Void
    ) {
        nonisolated(unsafe) let converter = converter
        engine.inputNode.installTap(onBus: 0, bufferSize: 4_096, format: format) { @Sendable buffer, _ in
            levels(level(of: buffer))
            if let converted = convert(buffer, with: converter, to: analyzerFormat) {
                input.yield(AnalyzerInput(buffer: converted))
            }
        }
    }

    /// Only the first use asks.
    private static func microphoneAllowed() async -> Bool {
        switch AVAudioApplication.shared.recordPermission {
        case .granted: true
        case .denied: false
        case .undetermined: await AVAudioApplication.requestRecordPermission()
        @unknown default: false
        }
    }

    /// The buffer's loudness, as 0–1 for the waveform.
    private nonisolated static func level(of buffer: AVAudioPCMBuffer) -> Float {
        guard let samples = buffer.floatChannelData?[0], buffer.frameLength > 0 else { return 0 }
        var sum: Float = 0
        for index in 0..<Int(buffer.frameLength) { sum += samples[index] * samples[index] }
        return min(1, (sum / Float(buffer.frameLength)).squareRoot() * 8)
    }

    private nonisolated static func convert(
        _ buffer: AVAudioPCMBuffer, with converter: AVAudioConverter, to format: AVAudioFormat
    ) -> AVAudioPCMBuffer? {
        let ratio = format.sampleRate / buffer.format.sampleRate
        let capacity = AVAudioFrameCount((Double(buffer.frameLength) * ratio).rounded(.up)) + 1
        guard let output = AVAudioPCMBuffer(pcmFormat: format, frameCapacity: capacity) else { return nil }
        nonisolated(unsafe) var supplied = false
        var failure: NSError?
        let status = converter.convert(to: output, error: &failure) { _, inputStatus in
            if supplied {
                inputStatus.pointee = .noDataNow
                return nil
            }
            supplied = true
            inputStatus.pointee = .haveData
            return buffer
        }
        return status == .error || output.frameLength == 0 ? nil : output
    }
}
