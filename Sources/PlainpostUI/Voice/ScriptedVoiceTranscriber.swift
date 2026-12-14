#if DEBUG
import Foundation

/// Dictation's stand-in in the seeded Mac app and the iPhone UI fixtures: a made-up waveform and
/// a fixed sentence, with no microphone, no permission prompt and no speech model. `mode`:
/// "download" shows the model downloading, "denied" the microphone refused, "device-change" the
/// microphone changing two seconds in, "slow" three seconds of "Transcribing…" after Stop.
public final class ScriptedVoiceTranscriber: VoiceTranscribing, @unchecked Sendable {
    private let mode: String?
    private var levels: Task<Void, Never>?

    public init(mode: String?) {
        self.mode = mode
    }

    public func prepare(locale _: Locale) async throws -> VoicePreparation {
        guard mode == "download" else { return .ready }
        return .needsDownload(progress: AsyncStream { continuation in
            Task {
                for step in 1...20 {
                    continuation.yield(Double(step) / 20)
                    try? await Task.sleep(for: .milliseconds(300))
                }
                continuation.finish()
            }
        })
    }

    public func start(levels sink: @escaping @Sendable (Float) -> Void, interrupted: @escaping @Sendable () -> Void) async throws {
        if mode == "device-change" {
            Task {
                try? await Task.sleep(for: .seconds(2))
                interrupted()
            }
        }
        if mode == "denied" { throw VoiceError.microphoneDenied }
        levels = Task {
            while !Task.isCancelled {
                sink(Float.random(in: 0.05...0.9))
                try? await Task.sleep(for: .milliseconds(90))
            }
        }
    }

    public func finish() async throws -> String {
        levels?.cancel()
        if mode == "slow" { try? await Task.sleep(for: .seconds(3)) }
        return "Hi Maria, Thursday at ten works, see you then."
    }

    public func cancel() async {
        levels?.cancel()
    }
}
#endif
