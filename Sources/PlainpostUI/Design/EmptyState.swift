import SwiftUI

/// An empty state's size: `hero` fills a list or a page (an empty mailbox, no results, a
/// permission page), `compact` sits in a panel or a column (an empty chat, an empty section).
public enum EmptyStateSize: Equatable, Sendable, CaseIterable {
    case hero, compact
}

/// One empty state's look: the glyph's disc and halo, the title's and message's type. Pure, so
/// one test covers both apps.
public struct EmptyStateLook: Equatable {
    /// The disc's diameter at the default text size (scaled with Dynamic Type on the iPhone).
    public let discSize: CGFloat
    /// The halo around the disc, as a multiple of it.
    public let haloScale: CGFloat
    public let glyphScale: CGFloat
    public let haloOpacity: Double
    public let discOpacities: [Double]
    public let edgeOpacity: Double
    public let titleFont: Font
    public let messageFont: Font
    public let glyphSpacing: CGFloat
    public let textSpacing: CGFloat
    public let actionsSpacing: CGFloat
    public let maxTextWidth: CGFloat

    public static func look(_ size: EmptyStateSize) -> EmptyStateLook {
        switch size {
        case .hero:
            .init(
                discSize: 76, haloScale: 1.36, glyphScale: 0.4, haloOpacity: 0.07, discOpacities: [0.22, 0.12],
                edgeOpacity: 0.25, titleFont: PlainpostTokens.Typography.sheetTitle,
                messageFont: PlainpostTokens.Typography.callout, glyphSpacing: PlainpostTokens.Spacing.xl,
                textSpacing: PlainpostTokens.Spacing.s - PlainpostTokens.Spacing.xxs, actionsSpacing: PlainpostTokens.Spacing.xl,
                maxTextWidth: 300)
        case .compact:
            .init(
                discSize: 44, haloScale: 1.36, glyphScale: 0.42, haloOpacity: 0.07, discOpacities: [0.22, 0.12],
                edgeOpacity: 0.25, titleFont: PlainpostTokens.Typography.headline,
                messageFont: PlainpostTokens.Typography.callout, glyphSpacing: PlainpostTokens.Spacing.m,
                textSpacing: PlainpostTokens.Spacing.xs, actionsSpacing: PlainpostTokens.Spacing.l,
                maxTextWidth: 300)
        }
    }
}

/// What an empty list, a page with nothing yet or a failed load shows, on every screen of both
/// apps: a glyph on a tinted disc inside a fainter halo, a title, one line on what will show
/// here, and optionally the way out (Retry, Compose, Open Settings). Centred in the space it's
/// given; at accessibility sizes it scrolls instead of clipping.
struct EmptyState<Actions: View>: View {
    let title: String
    let systemImage: String
    let message: String?
    let tint: Color
    let size: EmptyStateSize
    let actions: Actions
    @ScaledMetric(relativeTo: .title) private var textScale: CGFloat = 1
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    @State private var appeared = false

    init(
        _ title: String,
        systemImage: String,
        message: String? = nil,
        tint: Color = PlainpostTokens.Palette.accent,
        size: EmptyStateSize = .hero,
        @ViewBuilder actions: () -> Actions
    ) {
        self.title = title
        self.systemImage = systemImage
        self.message = message
        self.tint = tint
        self.size = size
        self.actions = actions()
    }

    private var look: EmptyStateLook { .look(size) }

    var body: some View {
        ViewThatFits(in: .vertical) {
            content
            ScrollView { content.padding(.vertical, PlainpostTokens.Spacing.xxl) }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        // One container, so an identifier set on the empty state lands on it.
        .accessibilityElement(children: .contain)
        .onAppear { appeared = true }
    }

    private var content: some View {
        VStack(spacing: 0) {
            glyph
                .padding(.bottom, look.glyphSpacing)
            VStack(spacing: look.textSpacing) {
                Text(title)
                    .font(look.titleFont)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .accessibilityAddTraits(.isHeader)
                if let message, !message.isEmpty {
                    Text(message)
                        .font(look.messageFont)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                }
            }
            .multilineTextAlignment(.center)
            .fixedSize(horizontal: false, vertical: true)
            if Actions.self != EmptyView.self {
                actions
                    .padding(.top, look.actionsSpacing)
            }
        }
        .frame(maxWidth: look.maxTextWidth)
        .padding(.horizontal, PlainpostTokens.Spacing.xxl + PlainpostTokens.Spacing.s)
        .frame(maxWidth: .infinity)
    }

    /// The symbol on a tinted disc, inside a fainter ring: reads as an icon, not a stray glyph.
    private var glyph: some View {
        let disc = look.discSize * textScale
        return ZStack {
            Circle()
                .fill(tint.opacity(look.haloOpacity))
                .frame(width: disc * look.haloScale, height: disc * look.haloScale)
            Circle()
                .fill(LinearGradient(
                    colors: look.discOpacities.map { tint.opacity($0) },
                    startPoint: .topLeading, endPoint: .bottomTrailing
                ))
                .overlay(Circle().strokeBorder(tint.opacity(look.edgeOpacity), lineWidth: 0.75))
                .frame(width: disc, height: disc)
            Image(systemName: systemImage)
                .font(PlainpostTokens.Typography.glyph(disc * look.glyphScale, weight: .medium))
                .symbolRenderingMode(.hierarchical)
                .foregroundStyle(tint)
                .symbolEffect(.bounce.down, options: .nonRepeating, value: reduceMotion ? false : appeared)
        }
        .accessibilityHidden(true)
    }
}

extension EmptyState where Actions == EmptyView {
    init(
        _ title: String, systemImage: String, message: String? = nil, tint: Color = PlainpostTokens.Palette.accent,
        size: EmptyStateSize = .hero
    ) {
        self.init(title, systemImage: systemImage, message: message, tint: tint, size: size) { EmptyView() }
    }
}

extension EmptyState {
    /// A list that couldn't load: the same layout in a warning tint, with its Retry.
    static func failure(
        _ title: String, message: String?, size: EmptyStateSize = .hero, @ViewBuilder actions: () -> Actions
    ) -> EmptyState {
        EmptyState(
            title, systemImage: "exclamationmark.triangle", message: message, tint: PlainpostTokens.Palette.statusWarning,
            size: size, actions: actions)
    }
}

// MARK: Action prompt

/// An action prompt's button: its words, identifier and what it does. The first is primary.
struct PlainpostPromptAction {
    let title: String
    let identifier: String?
    let action: () -> Void

    init(_ title: String, identifier: String?, action: @escaping () -> Void) {
        self.title = title
        self.identifier = identifier
        self.action = action
    }
}

/// Where an action prompt sits: a `page` in place of a list or a week (the empty state's
/// layout, centred under its glyph), or a `sheet` over the window (leading, under the sheet title).
public enum ActionPromptLayout: Equatable, Sendable {
    case page, sheet
}

/// A question with its ways out: calendar, contacts or notifications access, "Remind Me needs
/// Plainpost Sync", an account that's unavailable. The words come from the feature's copy model;
/// the first action is primary (Return, in a sheet), the rest secondary, stacked full width.
struct ActionPrompt: View {
    var systemImage: String?
    let title: String
    var message: String?
    var tint: Color = PlainpostTokens.Palette.accent
    var layout: ActionPromptLayout = .page
    let actions: [PlainpostPromptAction]
    /// Whether Return presses the primary: always in a sheet; on a page only when nothing else
    /// on the window wants Return (an app shell's launch screen).
    var primaryTakesReturn: Bool?
    /// A status line under the buttons (a start-over that failed).
    var status: (kind: StatusKind, text: String)?

    init(
        systemImage: String? = nil, title: String, message: String? = nil, tint: Color = PlainpostTokens.Palette.accent,
        layout: ActionPromptLayout = .page, actions: [PlainpostPromptAction], primaryTakesReturn: Bool? = nil,
        status: (kind: StatusKind, text: String)? = nil
    ) {
        self.systemImage = systemImage
        self.title = title
        self.message = message
        self.tint = tint
        self.layout = layout
        self.actions = actions
        self.primaryTakesReturn = primaryTakesReturn
        self.status = status
    }

    private var takesReturn: Bool { primaryTakesReturn ?? (layout == .sheet) }

    /// The width a prompt's text and buttons keep on the Mac.
    static let macWidth: CGFloat = 360

    var body: some View {
        switch layout {
        case .page:
            if actions.isEmpty, status == nil {
                EmptyState(title, systemImage: systemImage ?? "questionmark.circle", message: message, tint: tint)
            } else {
                EmptyState(title, systemImage: systemImage ?? "questionmark.circle", message: message, tint: tint) {
                    VStack(spacing: PlainpostTokens.Spacing.s) {
                        buttons
                        if let status {
                            StatusMessage(status.kind, status.text)
                                .multilineTextAlignment(.center)
                                .padding(.top, PlainpostTokens.Spacing.xs)
                        }
                    }
                    .frame(maxWidth: Self.macWidth)
                }
            }
        case .sheet:
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xl) {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                    Text(title)
                        .font(PlainpostTokens.Typography.sheetTitle)
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                        .fixedSize(horizontal: false, vertical: true)
                        .accessibilityAddTraits(.isHeader)
                    if let message {
                        Text(message)
                            .font(PlainpostTokens.Typography.body)
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                }
                buttons
            }
        }
    }

    private var buttons: some View {
        VStack(spacing: PlainpostTokens.Spacing.s) {
            ForEach(Array(actions.enumerated()), id: \.offset) { index, action in
                let button = Button(action: action.action) {
                    Text(action.title).frame(maxWidth: .infinity)
                }
                .accessibilityIdentifier(action.identifier ?? "")
                if index == 0, takesReturn {
                    // Return, in a sheet: on a page it would take Return from the window.
                    button.buttonStyle(.plainpost(.primary, size: .large))
                        .keyboardShortcut(.defaultAction)
                } else if index == 0 {
                    button.buttonStyle(.plainpost(.primary, size: .large))
                } else {
                    button.buttonStyle(.plainpost(.secondary, size: .large))
                }
            }
        }
    }
}
