import Parley
import SwiftUI

/// Where an AI status line is: not shown, working (a shimmering label), or done (its result).
enum AIStatusPhase: Equatable {
    case hidden
    case working(String)
    case done

    var isWorking: Bool {
        if case .working = self { return true }
        return false
    }
}

/// What the model is doing, in the type of what it will show: the chat's "Thinking…" shimmer
/// over quiet text ("Summarizing…", "Translating 1 of 3…", "Transcribing…").
struct AIShimmerText: View {
    let text: String

    init(_ text: String) { self.text = text }

    var body: some View {
        Text(text)
            .parleyShimmer(true)
            // Outside the shimmer, so its band keeps the brighter style.
            .foregroundStyle(LoadingRowLook.look(.shimmer).text)
    }
}

/// One AI line over a conversation (the summary, the translation): an icon on the left, a
/// shimmering label while the model works, and its result once it's done. The lines share one
/// type and one motion, so several of them read as one stack. Both apps show them: the iPhone
/// over the newest message, the Mac under the subject.
///
/// A line that was working opens its room smoothly: what's under it eases down as the result
/// fades in where the label was. A line that's already done when the screen opens shows at once.
struct AIStatusLine<Done: View>: View {
    let systemImage: String
    let phase: AIStatusPhase
    let workingIdentifier: String
    @ViewBuilder let done: () -> Done
    /// What's on screen: the phase, changed in an animation when the line was working.
    @State private var shown: AIStatusPhase
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    /// Each line's height: the stack stays tight, yet a tap on a line still lands.
    static var minHeight: CGFloat { LoadingRowLook.look(.shimmer).minHeight }

    init(
        systemImage: String,
        phase: AIStatusPhase,
        workingIdentifier: String,
        @ViewBuilder done: @escaping () -> Done
    ) {
        self.systemImage = systemImage
        self.phase = phase
        self.workingIdentifier = workingIdentifier
        self.done = done
        _shown = State(initialValue: phase)
    }

    var body: some View {
        // A VStack, so a line leaving is drawn where it was but takes no room: the new one
        // takes its place, and what's under it moves in the same animation.
        VStack(alignment: .leading, spacing: 0) {
            switch shown {
            case let .working(label):
                HStack(alignment: .firstTextBaseline, spacing: look.spacing) {
                    icon
                    AIShimmerText(label)
                }
                .font(look.font)
                .frame(maxWidth: .infinity, minHeight: Self.minHeight, alignment: .leading)
                .transition(.opacity.animation(.easeOut(duration: 0.15)))
                .accessibilityElement(children: .combine)
                .accessibilityIdentifier(workingIdentifier)
            case .done:
                HStack(alignment: .firstTextBaseline, spacing: look.spacing) {
                    icon
                    done()
                        .frame(maxWidth: .infinity, alignment: .leading)
                }
                .font(look.font)
                .frame(maxWidth: .infinity, minHeight: Self.minHeight, alignment: .leading)
                .transition(Self.resultArrives(reduceMotion: reduceMotion))
            case .hidden:
                EmptyView()
            }
        }
        .onChange(of: phase) { old, new in
            // A new label while working ("1 of 3" → "2 of 3") changes in place.
            guard old.isWorking, !new.isWorking else {
                shown = new
                return
            }
            withAnimation(reduceMotion ? .easeInOut(duration: 0.2) : .smooth(duration: 0.45)) { shown = new }
        }
    }

    private var look: LoadingRowLook { .look(.shimmer) }

    private var icon: some View {
        Image(systemName: systemImage)
            .foregroundStyle(look.icon)
            .imageScale(.small)
            .frame(width: look.iconWidth)
            .accessibilityHidden(true)
    }

    /// The result: it settles into place from a soft blur once its room has begun to open.
    private static func resultArrives(reduceMotion: Bool) -> AnyTransition {
        let insertion: AnyTransition = reduceMotion ? .opacity : AnyTransition(AIStatusArrival())
        return .asymmetric(
            insertion: insertion.animation(.smooth(duration: 0.4).delay(0.08)),
            removal: .opacity.animation(.easeOut(duration: 0.15))
        )
    }
}

/// Fades in from a soft blur, settling down from just above.
private struct AIStatusArrival: Transition {
    func body(content: Content, phase: TransitionPhase) -> some View {
        content
            .blur(radius: phase.isIdentity ? 0 : 6)
            .opacity(phase.isIdentity ? 1 : 0)
            .offset(y: phase.isIdentity ? 0 : -4)
    }
}


// MARK: Loading rows

/// How a loading line shows it's working: the system spinner (a setup step, a list's next page,
/// a save), or the AI's shimmer over its words (Thinking…, Drafting…, Summarizing…).
public enum LoadingRowStyle: Equatable, Sendable {
    case progress, shimmer
}

/// One loading line's look, the AI status lines' too. Pure, so one test covers both apps.
public struct LoadingRowLook: Equatable {
    /// The line's type: an AI line's subheadline (11 pt on the Mac, 15 on the iPhone), the size
    /// it was tuned at, a step under the text it sits over; a progress line's callout.
    public let font: Font
    public let text: Color
    public let icon: Color
    public let spacing: CGFloat
    public let iconWidth: CGFloat
    public let minHeight: CGFloat

    public static func look(_ style: LoadingRowStyle) -> LoadingRowLook {
        .init(
            font: style == .shimmer ? .subheadline : PlainpostTokens.Typography.callout,
            text: style == .shimmer ? PlainpostTokens.Palette.tertiaryText : PlainpostTokens.Palette.secondaryText,
            icon: PlainpostTokens.Palette.secondaryText,
            spacing: PlainpostTokens.Spacing.s,
            iconWidth: 18,
            minHeight: PlainpostTokens.Metrics.statusLineMinHeight)
    }
}

/// The one "working on it" line for both apps: a small spinner and its words ("Setting up…",
/// "Loading more…"), or, for the AI, an optional glyph and the shimmering words ("Thinking…",
/// "Drafting a reply…"). VoiceOver reads the words, once, as one element.
struct LoadingRow: View {
    let text: String
    var style: LoadingRowStyle = .progress
    /// The AI line's glyph ("sparkles"); a progress line shows its spinner instead.
    var systemImage: String?

    init(_ text: String, style: LoadingRowStyle = .progress, systemImage: String? = nil) {
        self.text = text
        self.style = style
        self.systemImage = systemImage
    }

    var body: some View {
        let look = LoadingRowLook.look(style)
        HStack(alignment: .center, spacing: look.spacing) {
            switch style {
            case .progress:
                ProgressView()
                    .controlSize(.small)
                    .accessibilityHidden(true)
                Text(text)
                    .foregroundStyle(look.text)
            case .shimmer:
                if let systemImage {
                    Image(systemName: systemImage)
                        .foregroundStyle(look.icon)
                        .imageScale(.small)
                        .frame(width: look.iconWidth)
                        .accessibilityHidden(true)
                }
                AIShimmerText(text)
            }
        }
        .font(look.font)
        .frame(minHeight: look.minHeight, alignment: .leading)
        .accessibilityElement(children: .combine)
    }
}
