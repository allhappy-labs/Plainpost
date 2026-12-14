import SwiftUI

/// Where a notice sits, one look each:
/// - `strip`: a full-width band edge to edge above a list or the mail (a list that couldn't
///   load, Sync paused, notifications are off): the kind's faint wash, no corners, no edge.
/// - `banner`: a rounded block inside a page or the reader (remote images, sign in again, a
///   verification code, an automated sender): the kind's faint wash on its tinted edge.
/// - `card`: a floating or stand-alone block (a passing host note, a send's outcome, a
///   recovery note): the kit's panel surface, the kind showing only in its glyph.
public enum PlainpostNoticeStyle: Equatable, Sendable, CaseIterable {
    case strip, banner, card
}

/// Where a notice's actions go: beside the words (a strip's one button), under them (a
/// banner's or card's row of buttons, stacked full width on a compact iPhone), or under them as
/// the caller lays them out across the words' full width (`belowAsGiven`: buttons sharing a row).
public enum PlainpostNoticeActionsPlacement: Equatable, Sendable {
    case trailing, below, belowAsGiven
}

/// One notice's look. Pure, so one test covers both apps.
public struct PlainpostNoticeLook: Equatable {
    public let glyph: Color
    public let fill: Color
    public let stroke: Color?
    public let radius: CGFloat
    public let horizontalPadding: CGFloat
    public let verticalPadding: CGFloat
    public let titleFont: Font
    public let messageFont: Font
    /// The message's colour: primary when it's the notice's only words, secondary under a title.
    public let message: Color
    public let defaultActionsPlacement: PlainpostNoticeActionsPlacement

    /// The least width a notice's words keep beside trailing actions before the actions go under
    /// them: more than a phone's notice has beside a button, less than an iPad's.
    public static let trailingWordsMinWidth: CGFloat = 280

    /// A tinted notice's wash, and its banner's edge.
    public static let washOpacity: Double = 0.10
    public static let edgeOpacity: Double = 0.28

    public static func look(kind: StatusKind, style: PlainpostNoticeStyle, hasTitle: Bool = false) -> PlainpostNoticeLook {
        let palette = PlainpostTokens.Palette.self
        let tinted = kind != .neutral
        let wash = tinted ? kind.color.opacity(washOpacity) : palette.softFill
        let message = hasTitle ? palette.secondaryText : palette.primaryText
        switch style {
        case .strip:
            return .init(
                glyph: kind.color, fill: wash, stroke: nil, radius: 0,
                horizontalPadding: PlainpostTokens.Spacing.l, verticalPadding: PlainpostTokens.Spacing.s,
                titleFont: PlainpostTokens.Typography.headline, messageFont: PlainpostTokens.Typography.callout,
                message: message, defaultActionsPlacement: .trailing)
        case .banner:
            return .init(
                glyph: kind.color, fill: wash,
                stroke: tinted ? kind.color.opacity(edgeOpacity) : palette.hairline,
                radius: PlainpostTokens.Radius.card,
                horizontalPadding: PlainpostTokens.Spacing.m, verticalPadding: PlainpostTokens.Spacing.m,
                titleFont: PlainpostTokens.Typography.headline, messageFont: PlainpostTokens.Typography.callout,
                message: message, defaultActionsPlacement: .below)
        case .card:
            return .init(
                glyph: kind.color, fill: palette.cardFill, stroke: palette.hairline,
                radius: PlainpostTokens.Radius.card,
                horizontalPadding: PlainpostTokens.Spacing.l, verticalPadding: PlainpostTokens.Spacing.m,
                titleFont: PlainpostTokens.Typography.headline, messageFont: PlainpostTokens.Typography.callout,
                message: message, defaultActionsPlacement: .below)
        }
    }
}

/// The one notice, banner and strip for both apps: the kind's glyph, an optional title, the
/// message, its actions (buttons in the kit's styles, `.plainpost(.secondary, size: .small)` or
/// `.plainpost(.link, size: .inline)`) and an optional ✕. The actions keep their own identifiers;
/// the notice is one container, so an identifier set on it lands on it.
struct PlainpostNotice<Actions: View>: View {
    let kind: StatusKind
    var title: String?
    let message: String
    var systemImage: String?
    var style: PlainpostNoticeStyle
    var actionsPlacement: PlainpostNoticeActionsPlacement?
    var dismiss: (() -> Void)?
    var dismissLabel: String
    var dismissIdentifier: String?
    /// Something is under way: the kit's small spinner in the glyph's place.
    var isWorking: Bool
    @ViewBuilder var actions: () -> Actions

    init(
        _ kind: StatusKind, title: String? = nil, message: String, systemImage: String? = nil,
        style: PlainpostNoticeStyle = .banner, actionsPlacement: PlainpostNoticeActionsPlacement? = nil,
        dismiss: (() -> Void)? = nil, dismissLabel: String = "Dismiss", dismissIdentifier: String? = nil,
        isWorking: Bool = false, @ViewBuilder actions: @escaping () -> Actions
    ) {
        self.isWorking = isWorking
        self.kind = kind
        self.title = title
        self.message = message
        self.systemImage = systemImage
        self.style = style
        self.actionsPlacement = actionsPlacement
        self.dismiss = dismiss
        self.dismissLabel = dismissLabel
        self.dismissIdentifier = dismissIdentifier
        self.actions = actions
    }

    private var hasActions: Bool { Actions.self != EmptyView.self }

    var body: some View {
        let look = PlainpostNoticeLook.look(kind: kind, style: style, hasTitle: title != nil)
        let placement = actionsPlacement ?? look.defaultActionsPlacement
        let shape = RoundedRectangle(cornerRadius: look.radius, style: .continuous)
        HStack(alignment: title == nil ? .firstTextBaseline : .top, spacing: PlainpostTokens.Spacing.s) {
            Group {
                if isWorking {
                    ProgressView().controlSize(.small)
                } else {
                    Image(systemName: systemImage ?? kind.systemImage)
                        .font(look.messageFont)
                        .foregroundStyle(look.glyph)
                }
            }
            .frame(minWidth: PlainpostTokens.Spacing.l)
            .accessibilityHidden(true)
            wordsAndActions(look: look, placement: placement)
                .frame(maxWidth: .infinity, alignment: .leading)
            if let dismiss {
                Button(action: dismiss) { PlainpostIconGlyph(systemImage: "xmark") }
                    .buttonStyle(.plainpostIcon(.tile))
                    .help(dismissLabel)
                    .accessibilityLabel(dismissLabel)
                    .accessibilityIdentifier(dismissIdentifier ?? "")
            }
        }
        .padding(.horizontal, look.horizontalPadding)
        .padding(.vertical, look.verticalPadding)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(look.fill, in: shape)
        .overlay {
            if let stroke = look.stroke {
                shape.strokeBorder(stroke, lineWidth: 1)
                    .allowsHitTesting(false)
                    .accessibilityHidden(true)
            }
        }
        .accessibilityElement(children: .contain)
    }

    @ViewBuilder
    private func wordsAndActions(look: PlainpostNoticeLook, placement: PlainpostNoticeActionsPlacement) -> some View {
        if hasActions, placement == .trailing {
            #if os(iOS)
            // The actions stay beside the words while the words fit on one line beside them, or
            // keep a readable measure to wrap in (an iPad); on a phone a longer message takes the
            // width and the actions go under it.
            ValueActionRow(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.s,
                           stackedSpacing: PlainpostTokens.Spacing.s,
                           valueMinWidth: PlainpostNoticeLook.trailingWordsMinWidth) {
                words(look: look)
            } action: {
                HStack(spacing: PlainpostTokens.Spacing.s) { actions() }
            }
            #else
            HStack(alignment: title == nil ? .firstTextBaseline : .top, spacing: PlainpostTokens.Spacing.s) {
                words(look: look)
                    .frame(maxWidth: .infinity, alignment: .leading)
                HStack(spacing: PlainpostTokens.Spacing.s) { actions() }
                    .fixedSize()
            }
            #endif
        } else if hasActions, placement == .belowAsGiven {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                words(look: look)
                actions()
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.top, PlainpostTokens.Spacing.xs)
            }
        } else {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                words(look: look)
                if hasActions {
                    // Side by side while they fit whole; else one under another.
                    ActionButtonRow(spreads: false) {
                        EmptyView()
                    } primary: {
                        actions()
                    }
                    .padding(.top, PlainpostTokens.Spacing.xs)
                }
            }
        }
    }

    private func words(look: PlainpostNoticeLook) -> some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
            if let title {
                Text(title)
                    .font(look.titleFont)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .fixedSize(horizontal: false, vertical: true)
            }
            Text(message)
                .font(look.messageFont)
                .foregroundStyle(look.message)
                .fixedSize(horizontal: false, vertical: true)
        }
    }
}

extension PlainpostNotice where Actions == EmptyView {
    init(
        _ kind: StatusKind, title: String? = nil, message: String, systemImage: String? = nil,
        style: PlainpostNoticeStyle = .banner, dismiss: (() -> Void)? = nil, dismissLabel: String = "Dismiss",
        dismissIdentifier: String? = nil, isWorking: Bool = false
    ) {
        self.init(
            kind, title: title, message: message, systemImage: systemImage, style: style, dismiss: dismiss,
            dismissLabel: dismissLabel, dismissIdentifier: dismissIdentifier, isWorking: isWorking) { EmptyView() }
    }
}
