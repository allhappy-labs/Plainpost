import SwiftUI

// MARK: Raised face

/// The raised face of a floating control: white with a soft shadow in light, a raised grey in
/// dark, under a 0.5 pt edge. A glass icon button's circle (`plainpostIcon(.glass)`), the input
/// bar's capsule and the iPhone compose page's tool capsule (`plainpostSurface(.raised)`). Drawn,
/// not real glass: glass over the page stops the iPhone's edit menu (Paste) in the fields under
/// it. Pure, so one test covers both apps.
public struct RaisedFaceLook: Equatable {
    public let fill: Color
    public let edge: Color
    public let edgeWidth: CGFloat
    public let shadow: Color
    public let shadowRadius: CGFloat
    public let shadowY: CGFloat

    public static func look(_ colorScheme: ColorScheme) -> RaisedFaceLook {
        let dark = colorScheme == .dark
        let palette = PlainpostTokens.Palette.self
        return .init(
            fill: dark ? palette.glassFaceDark : palette.glassFaceLight,
            edge: dark ? Color.white.opacity(0.09) : Color.black.opacity(0.06),
            edgeWidth: 0.5,
            shadow: Color.black.opacity(dark ? 0.32 : 0.10),
            shadowRadius: 10,
            shadowY: 3)
    }
}

/// `RaisedFaceLook` in a shape, for the view's appearance.
struct RaisedFace<S: InsettableShape>: View {
    let shape: S
    @Environment(\.colorScheme) private var colorScheme

    var body: some View {
        let look = RaisedFaceLook.look(colorScheme)
        shape
            .fill(look.fill)
            .overlay(shape.strokeBorder(look.edge, lineWidth: look.edgeWidth))
            .shadow(color: look.shadow, radius: look.shadowRadius, y: look.shadowY)
    }
}

// MARK: Input bar

/// The input bar's measures, forked per platform here and nowhere else. They are the agent
/// chat's (Parley's composer: 40 pt on the Mac, a 50 pt touch row on the iPhone, a 28/34 pt Send
/// circle), so every "ask AI" input is the same height with the same circle.
public enum InputBarMetrics {
    public static let minHeight: CGFloat = {
        #if os(macOS)
        40
        #else
        50
        #endif
    }()

    /// A circle in the bar: Send, Stop, ✓, ✕.
    public static let actionDiameter: CGFloat = {
        #if os(macOS)
        28
        #else
        34
        #endif
    }()

    /// Between the capsule's edge and a circle at its end, so the circle sits in its middle.
    public static var actionInset: CGFloat { (minHeight - actionDiameter) / 2 }
    /// Where the text starts when nothing comes before it.
    public static let textInset = PlainpostTokens.Spacing.m
    public static let spacing = PlainpostTokens.Spacing.s
    /// Rounded at half its one-line height: a capsule on one line, rounded corners as it grows.
    public static var radius: CGFloat { minHeight / 2 }
}

/// What the circle at the bar's end does: the accent circle for the action (Send, Ask, ✓),
/// Stop on the accent while something runs, a spinner while it can't be stopped, and the
/// quiet circle for ✕.
public enum InputBarActionKind: Equatable, Sendable {
    case submit(systemImage: String)
    case stop
    case busy
    case dismiss(systemImage: String)
}

/// The circle at an input bar's end. `submit` is the kit's accent circle (grey while it can't
/// act); `dismiss` the quiet circle with its hover tile.
struct InputBarAction: View {
    let kind: InputBarActionKind
    var label: String
    var identifier: String? = nil
    var isEnabled = true
    var action: () -> Void = {}

    var body: some View {
        let diameter = InputBarMetrics.actionDiameter
        switch kind {
        case .busy:
            ProgressView()
                .controlSize(.small)
                .frame(width: diameter, height: diameter)
                .accessibilityLabel(label)
        case let .submit(systemImage):
            button(systemImage).buttonStyle(.plainpostIcon(.accent, diameter: diameter))
        case .stop:
            button("stop.fill").buttonStyle(.plainpostIcon(.accent, diameter: diameter))
        case let .dismiss(systemImage):
            button(systemImage).buttonStyle(.plainpostIcon(.circle, diameter: diameter))
        }
    }

    private func button(_ systemImage: String) -> some View {
        Button(action: action) { Image(systemName: systemImage) }
            .disabled(!isEnabled)
            .accessibilityLabel(label)
            .accessibilityIdentifier(identifier ?? "")
    }
}

/// The one "ask AI" input on both apps: a raised capsule holding what comes first (✕), the
/// field or a line of text, and the circle at the end (Send, ✓, Stop). The compose AI bar's
/// prompt and its Keep/Undo pill; the agent chat's composer (Parley's) takes the same face and
/// measures (`parleyComposerSurface(InputBarLook…)`).
struct InputBar<Leading: View, Content: View, Trailing: View>: View {
    @ViewBuilder var leading: () -> Leading
    @ViewBuilder var content: () -> Content
    @ViewBuilder var trailing: () -> Trailing

    var body: some View {
        HStack(spacing: InputBarMetrics.spacing) {
            leading()
            content()
                .frame(maxWidth: .infinity, alignment: .leading)
            trailing()
        }
        .padding(.horizontal, InputBarMetrics.actionInset)
        .frame(minHeight: InputBarMetrics.minHeight)
        .plainpostSurface(.raised, radius: InputBarMetrics.radius)
    }
}

extension InputBar where Leading == EmptyView {
    /// A bar with nothing before the text: the text starts at `textInset`.
    init(@ViewBuilder content: @escaping () -> Content, @ViewBuilder trailing: @escaping () -> Trailing) {
        self.init(
            leading: { EmptyView() },
            content: content,
            trailing: trailing)
    }
}

/// The bar's text field: one line, the callout size, no chrome of its own.
struct InputBarField: View {
    let prompt: String
    @Binding var text: String
    var focus: FocusState<Bool>.Binding
    /// Padding before the text when nothing comes before it in the bar.
    var leadingInset: CGFloat = 0
    var onSubmit: () -> Void

    var body: some View {
        TextField(prompt, text: $text)
            .textFieldStyle(.plain)
            .font(PlainpostTokens.Typography.callout)
            .focused(focus)
            .submitLabel(.go)
            .onSubmit(onSubmit)
            .padding(.leading, leadingInset)
    }
}
