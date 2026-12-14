import Parley
import SwiftUI
#if os(iOS)
import UIKit
#endif

/// Dictation's one set of views, for any place that takes voice input (compose, Ask Mail):
/// `VoiceInputButton` starts it, `VoiceInputBar` stands in for the input while it runs, both
/// driven by a `VoiceDraftModel`. `id` prefixes the accessibility identifiers ("compose.voice",
/// "ask-mail.voice"): the button is `id`, the bar `id-bar`, its parts `id.cancel`, `id.stop`…

/// "Transcribing…" while the words are written, with the chat's "Thinking…" shimmer: the
/// iPhone's bar and the Mac's footer both show it.
struct VoiceTranscribingLabel: View {
    /// The voice input's prefix ("compose.voice", "ask-mail.voice").
    var id = "compose.voice"

    var body: some View {
        Text("Transcribing…")
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .parleyShimmer(true)
            .accessibilityIdentifier("\(id).transcribing")
    }
}

/// The mic: starts dictating. The bar takes the input's place.
struct VoiceInputButton: View {
    @ObservedObject var model: VoiceDraftModel
    var id = "compose.voice"
    /// The tap target's side.
    var size: CGFloat = 44
    #if os(iOS)
    var symbol = "waveform"
    #else
    var symbol = "mic"
    #endif
    /// The glyph's colour: compose's accent; Ask Mail's composer keeps it grey, so only Send
    /// wears the accent there.
    var tint: Color = PlainpostTokens.Palette.accent

    var body: some View {
        Button(action: model.start) {
            Image(systemName: symbol)
                .font(PlainpostTokens.Typography.glyph(size * 0.45))
                .foregroundStyle(tint)
                .frame(width: size, height: size)
                .contentShape(Circle())
        }
        .buttonStyle(.plain)
        .help("Dictate")
        .accessibilityLabel("Dictate")
        .accessibilityIdentifier(id)
    }
}

#if os(iOS)
/// While dictating, in place of the input: ✕ (Cancel), the live waveform and the time; the
/// download's progress before that; "Transcribing…" after; what went wrong if it did. With
/// `stopDiameter` it ends in its own Stop circle (a spinner while getting ready or writing);
/// without, the host's button is Stop (compose's Send circle). As tall as a 44-point row, so
/// what it stands in for keeps its size when it swaps in.
struct VoiceInputBar: View {
    @ObservedObject var model: VoiceDraftModel
    var id = "compose.voice"
    var stopDiameter: CGFloat?
    @Environment(\.openURL) private var openURL

    var body: some View {
        HStack(spacing: 12) {
            switch model.state {
            case .idle:
                EmptyView()
            case let .preparing(fraction):
                preparing(fraction)
            case let .recording(elapsed):
                cancelButton
                waveform(levels: model.levels)
                time(elapsed)
            case .writing:
                VoiceTranscribingLabel(id: id)
                    .font(.subheadline)
                    .padding(.leading, 6)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .transition(.blurReplace)
            case let .failed(message):
                failed(message)
            }
            if let stopDiameter, !isFailed {
                VoiceStopCircle(model: model, id: id, diameter: stopDiameter)
            }
        }
        .frame(maxWidth: .infinity, minHeight: 44, alignment: .leading)
        .sensoryFeedback(trigger: model.isRecording) { _, isRecording in isRecording ? .start : .stop }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("\(id)-bar")
    }

    private var isFailed: Bool {
        if case .failed = model.state { return true }
        return false
    }

    /// Getting the microphone ready reads as the recording about to start (the flat waveform, the
    /// time at zero) so nothing flashes before it does; a model download shows its progress.
    @ViewBuilder
    private func preparing(_ fraction: Double?) -> some View {
        cancelButton
        if let fraction {
            VStack(alignment: .leading, spacing: 5) {
                Text(VoiceDraftModel.downloadingMessage)
                    .font(.footnote)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .lineLimit(2)
                    .fixedSize(horizontal: false, vertical: true)
                ProgressView(value: fraction)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .transition(.blurReplace)
        } else {
            waveform(levels: [])
            time(.zero).opacity(0.5)
        }
    }

    private func waveform(levels: [Float]) -> some View {
        ComposeVoiceWaveform(levels: levels)
            .frame(maxWidth: .infinity)
            .frame(height: 26)
    }

    private func time(_ elapsed: Duration) -> some View {
        let text = elapsed.formatted(.time(pattern: .minuteSecond))
        return Text(text)
            .font(.subheadline.monospacedDigit())
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .contentTransition(.numericText())
            .animation(.snappy(duration: 0.25), value: text)
            .accessibilityIdentifier("\(id).time")
    }

    /// What went wrong. With OK alone, OK beside it where both fit on one line, else under it;
    /// with Settings too, the message on the bar's width and the two buttons under it, one under
    /// another, full width (never two buttons beside a message on a phone).
    @ViewBuilder
    private func failed(_ message: String) -> some View {
        let text = Text(message)
            .font(.footnote)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .accessibilityIdentifier("\(id).failure")
        Group {
            if model.offersMicrophoneSettings, let settings = URL(string: UIApplication.openSettingsURLString) {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                    text.fixedSize(horizontal: false, vertical: true)
                    ActionButtonRow {
                        Button("OK", action: model.dismissFailure)
                            .buttonStyle(.plainpost(.secondary, size: .small))
                            .accessibilityIdentifier("\(id).dismiss")
                    } primary: {
                        Button("Settings") { openURL(settings) }
                            .buttonStyle(.plainpost(.primary, size: .small))
                            .accessibilityIdentifier("\(id).settings")
                    }
                }
                .padding(.vertical, PlainpostTokens.Spacing.xs)
            } else {
                ValueActionRow(spacing: 12, stackedSpacing: 0) {
                    text
                } action: {
                    Button("OK", action: model.dismissFailure)
                        .font(.subheadline.weight(.semibold))
                        .frame(minWidth: 44, minHeight: 44)
                        .accessibilityIdentifier("\(id).dismiss")
                }
            }
        }
        .padding(.leading, 6)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    /// ✕, as the AI bar's: drops the recording, the input as it was.
    private var cancelButton: some View {
        Button(action: model.cancel) {
            Image(systemName: "xmark")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s, weight: .semibold))
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .frame(width: 36, height: 36)
                .background(PlainpostTokens.Palette.softFill, in: Circle())
                .frame(width: 44, height: 44)
                .contentShape(Circle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel("Cancel")
        .accessibilityIdentifier("\(id).cancel")
    }
}

/// The bar's own Stop: the accent circle with a square while recording, a spinner while the
/// microphone gets ready or the words are written.
struct VoiceStopCircle: View {
    @ObservedObject var model: VoiceDraftModel
    var id = "compose.voice"
    var diameter: CGFloat = 44

    private var isBusy: Bool { model.isActive && !model.isRecording }

    var body: some View {
        Button(action: model.stop) {
            ZStack {
                Image(systemName: "stop.fill")
                    .opacity(isBusy ? 0 : 1)
                    .blur(radius: isBusy ? 3 : 0)
                    .scaleEffect(isBusy ? 0.5 : 1)
                if isBusy {
                    ProgressView()
                        .tint(.white)
                        .transition(.blurReplace)
                }
            }
        }
        .buttonStyle(.plainpostIcon(.accent, diameter: diameter, isBusy: isBusy))
        .disabled(!model.isRecording)
        .animation(.snappy(duration: 0.25), value: isBusy)
        .accessibilityLabel(model.isRecording ? "Stop" : "Dictating")
        .accessibilityIdentifier(model.isRecording ? "\(id).stop" : "\(id).busy")
    }
}
#else
/// While dictating, in place of the input: the Mac's voice bar, with its own Cancel and Stop.
struct VoiceInputBar: View {
    @ObservedObject var model: VoiceDraftModel
    var id = "compose.voice"
    /// The iPhone's; the Mac bar always has its own Stop.
    var stopDiameter: CGFloat?

    var body: some View {
        ComposeVoiceBar(model: model, id: id)
    }
}
#endif
