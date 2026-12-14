#if os(macOS)
import AppKit
import SwiftUI

/// The footer while dictating: the live waveform and the time, with Cancel (Esc) and Stop (↩);
/// the download's progress before that; a shimmering "Transcribing…" after, as on the iPhone;
/// what went wrong if it did.
struct ComposeVoiceBar: View {
    @ObservedObject var model: VoiceDraftModel
    var id = "compose.voice"

    var body: some View {
        HStack(spacing: 10) {
            switch model.state {
            case .idle:
                EmptyView()
            case let .preparing(fraction):
                preparing(fraction)
            case let .recording(elapsed):
                recording(elapsed)
            case .writing:
                VoiceTranscribingLabel(id: id)
                    .font(PlainpostTokens.Typography.callout)
                    .transition(.blurReplace)
                Spacer(minLength: 8)
            case let .failed(message):
                failed(message)
            }
        }
        .padding(.horizontal, 12)
        .frame(height: 48)
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("\(id)-bar")
    }

    @ViewBuilder
    private func preparing(_ fraction: Double?) -> some View {
        if let fraction {
            ProgressView(value: fraction).frame(width: 120)
            Text(VoiceDraftModel.downloadingMessage)
                .font(PlainpostTokens.Typography.callout)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
        } else {
            ProgressView().controlSize(.small)
        }
        Spacer(minLength: 8)
        cancelButton
    }

    @ViewBuilder
    private func recording(_ elapsed: Duration) -> some View {
        Image(systemName: "mic.fill")
            .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s))
            .foregroundStyle(PlainpostTokens.Palette.accent)
            .accessibilityHidden(true)
        ComposeVoiceWaveform(levels: model.levels)
            .frame(maxWidth: .infinity)
            .frame(height: 28)
        Text(Self.time(elapsed))
            .font(PlainpostTokens.Typography.callout.monospacedDigit())
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .accessibilityIdentifier("\(id).time")
        cancelButton
        Button(action: model.stop) {
            Image(systemName: "checkmark")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.s, weight: .bold))
                .foregroundStyle(.white)
                .frame(width: 28, height: 28)
                .background(PlainpostTokens.Palette.accent, in: Circle())
                .contentShape(Circle())
        }
        .buttonStyle(.plain)
        .help("Stop (↩)")
        .accessibilityLabel("Stop")
        .accessibilityIdentifier("\(id).stop")
    }

    @ViewBuilder
    private func failed(_ message: String) -> some View {
        Text(message)
            .font(.footnote)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .lineLimit(2)
            .accessibilityIdentifier("\(id).failure")
        Spacer(minLength: 8)
        if model.offersMicrophoneSettings {
            Button("Open System Settings") { NSWorkspace.shared.open(VoiceDraftModel.microphoneSettingsURL) }
                .accessibilityIdentifier("\(id).settings")
        }
        Button("OK", action: model.dismissFailure)
            .accessibilityIdentifier("\(id).dismiss")
    }

    private var cancelButton: some View {
        Button("Cancel", action: model.cancel)
            .buttonStyle(.plain)
            .font(PlainpostTokens.Typography.callout)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            .help("Cancel (Esc)")
            .accessibilityIdentifier("\(id).cancel")
    }

    /// "0:07", "4:59".
    static func time(_ elapsed: Duration) -> String {
        let seconds = Int(elapsed.components.seconds)
        return "\(seconds / 60):" + String(format: "%02d", seconds % 60)
    }
}

#endif

import SwiftUI

/// The last moments of sound as bars, newest on the right.
struct ComposeVoiceWaveform: View {
    let levels: [Float]

    /// Newest at the right, scrolling left; the slots not yet heard are a quiet dotted line, so
    /// the bar has its shape from the start. The oldest fade out at the left edge.
    var body: some View {
        Canvas { context, size in
            let step: CGFloat = 4
            let width: CGFloat = 2.5
            let count = Int(size.width / step)
            let heard = Array(levels.suffix(count).reversed())
            for index in 0..<count {
                let isHeard = index < heard.count
                let level = isHeard ? CGFloat(heard[index]) : 0
                let height = max(width, level * size.height)
                let bar = CGRect(x: size.width - CGFloat(index + 1) * step, y: (size.height - height) / 2,
                                 width: width, height: height)
                context.fill(Path(roundedRect: bar, cornerRadius: width / 2),
                             with: .color(PlainpostTokens.Palette.accent.opacity(isHeard ? 1 : 0.3)))
            }
        }
        .mask {
            LinearGradient(stops: [.init(color: .clear, location: 0), .init(color: .black, location: 0.2)],
                           startPoint: .leading, endPoint: .trailing)
        }
        .accessibilityHidden(true)
    }
}
/// Copy on the "Dictation saved" toast (`MailToasts.dictation`): dictated words whose draft is gone stay there
/// until copied or discarded, on both apps. The clipboard is left alone unless Copy is chosen.
enum DictationClipboard {
    static func copy(_ text: String) {
        #if os(macOS)
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(text, forType: .string)
        #else
        UIPasteboard.general.string = text
        #endif
    }
}
