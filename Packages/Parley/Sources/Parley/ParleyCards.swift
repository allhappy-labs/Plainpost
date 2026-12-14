import SwiftUI

public struct ParleyConfirmationCard: View {
    let confirmation: ParleyConfirmation
    let state: ParleyConfirmationState
    /// A review card's ticked count, which the host keeps; nil for a plain card.
    var selection: ParleyConfirmationSelection? = nil
    /// Draws the card's `detailBlock`; without it the block isn't shown.
    var renderBlock: ((ParleyBlock) -> AnyView)? = nil
    let onResolve: (Bool) -> Void

    public init(confirmation: ParleyConfirmation, state: ParleyConfirmationState, selection: ParleyConfirmationSelection? = nil,
                renderBlock: ((ParleyBlock) -> AnyView)? = nil, onResolve: @escaping (Bool) -> Void) {
        self.confirmation = confirmation; self.state = state; self.selection = selection
        self.renderBlock = renderBlock; self.onResolve = onResolve
    }

    /// The title: a review card's counts its ticked messages while it waits, and the ones it was
    /// approved for once answered.
    var title: String {
        guard let counted = confirmation.countedTitle else { return confirmation.title }
        let count = selection?.selected ?? confirmation.reviewMessageIDs?.count
        return count.map(counted.title(for:)) ?? confirmation.title
    }

    /// "15 of 17 selected", or that nothing is left once every message under review has gone.
    var selectionLabel: String? {
        guard let selection else { return nil }
        return selection.total == 0 ? "Nothing left to change." : "\(selection.selected) of \(selection.total) selected"
    }

    /// Approving needs something to change.
    var canApprove: Bool { (selection?.selected ?? 1) > 0 }

    /// How tall the detail grows before it scrolls.
    static let detailHeightLimit: CGFloat = 260

    /// The detail, one row per line, so a wrapped line doesn't read as two.
    private var detail: some View {
        VStack(alignment: .leading, spacing: 6) {
            ForEach(Array(confirmation.detail.components(separatedBy: "\n").enumerated()), id: \.offset) { _, line in
                Text(line).fixedSize(horizontal: false, vertical: true)
            }
        }
        .font(.callout)
        .foregroundStyle(ParleyStyle.quietText)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text(title).font(.headline)
            if state == .pending, let selectionLabel {
                Text(selectionLabel).font(.callout).foregroundStyle(ParleyStyle.quietText)
            }
            if let block = confirmation.detailBlock, let renderBlock {
                // The host's rows, e.g. each message, which open and can be left out. A long
                // list scrolls inside the card, as a long detail does.
                let rows = renderBlock(block).environment(\.parleyBlockPlacement, .confirmation(confirmation, state: state))
                ViewThatFits(in: .vertical) {
                    rows
                    ScrollView { rows }
                        .scrollIndicators(.visible)
                }
                .frame(maxHeight: Self.detailHeightLimit)
            }
            if !confirmation.detail.isEmpty {
                // Everything the action touches stays readable: a long detail scrolls inside
                // the card instead of being cut short.
                ViewThatFits(in: .vertical) {
                    detail
                    ScrollView { detail }
                        .scrollIndicators(.visible)
                }
                .frame(maxHeight: Self.detailHeightLimit)
            }
            switch state {
            case .pending:
                HStack {
                    Button(confirmation.cancelTitle) { onResolve(false) }
                        .buttonStyle(.bordered)
                    Button(confirmation.approveTitle, role: confirmation.isDestructive ? .destructive : nil) { onResolve(true) }
                        .buttonStyle(.borderedProminent)
                        .tint(confirmation.isDestructive ? .red : .accentColor)
                        .disabled(!canApprove)
                }
                .controlSize(.regular)
            case .approved:
                Label(confirmation.approveTitle, systemImage: "checkmark").font(.callout).foregroundStyle(ParleyStyle.quietText)
            case .cancelled:
                Label(confirmation.cancelTitle, systemImage: "xmark").font(.callout).foregroundStyle(ParleyStyle.quietText)
            }
        }
        .padding(12)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(
            (confirmation.isDestructive ? Color.red.opacity(0.08) : ParleyStyle.cardFill),
            in: .rect(cornerRadius: ParleyStyle.cardRadius)
        )
        .overlay(
            RoundedRectangle(cornerRadius: ParleyStyle.cardRadius)
                .stroke(confirmation.isDestructive ? Color.red.opacity(0.35) : .clear)
        )
    }
}

public struct ParleyUndoBar: View {
    let undo: ParleyUndo
    let state: ParleyUndoState
    let onUndo: () -> Void

    public init(undo: ParleyUndo, state: ParleyUndoState, onUndo: @escaping () -> Void) {
        self.undo = undo; self.state = state; self.onUndo = onUndo
    }

    public var body: some View {
        HStack {
            Text(undo.label).font(.callout)
            Spacer()
            switch state {
            case .available:
                Button("Undo", action: onUndo).fontWeight(.semibold).buttonStyle(.borderless)
            case .used:
                Text("Undone").font(.callout).foregroundStyle(ParleyStyle.quietText)
            case .expired:
                // An expired offer keeps its label but can no longer be undone.
                EmptyView()
            }
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 8)
        .background(ParleyStyle.cardFill, in: .rect(cornerRadius: 12))
    }
}

public struct ParleyErrorCard: View {
    let error: ParleyError
    let onAction: (ParleyAction) -> Void

    public init(error: ParleyError, onAction: @escaping (ParleyAction) -> Void) {
        self.error = error; self.onAction = onAction
    }

    public var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            Label(error.title, systemImage: "exclamationmark.triangle").font(.headline)
            if !error.detail.isEmpty {
                Text(error.detail).font(.callout).foregroundStyle(ParleyStyle.quietText)
            }
            if !error.actions.isEmpty {
                HStack(spacing: 14) {
                    ForEach(error.actions, id: \.id) { action in
                        Button(action.title) { onAction(action) }.buttonStyle(.borderless).fontWeight(.semibold)
                    }
                }
            }
        }
        .padding(12)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(Color.orange.opacity(0.10), in: .rect(cornerRadius: ParleyStyle.cardRadius))
        .overlay(RoundedRectangle(cornerRadius: ParleyStyle.cardRadius).stroke(Color.orange.opacity(0.35)))
    }
}

public struct ParleySuggestion: Sendable, Equatable, Hashable, Identifiable {
    public var id: String
    public var title: String
    public var systemImage: String?
    /// The one main action, e.g. "Summarize this conversation", shown full width and filled.
    public var isPrimary: Bool
    public init(id: String, title: String, systemImage: String? = nil, isPrimary: Bool = false) {
        self.id = id; self.title = title; self.systemImage = systemImage; self.isPrimary = isPrimary
    }
}

/// Suggestions, under an empty chat's message or after the last reply: one per line, each a
/// neutral rounded button sized to its title. `alignment` is `.leading`, or `.center` under an
/// empty state. The primary one comes first, its title a little bolder. A suggestion's symbol
/// is not drawn: the titles read as plain questions.
public struct ParleySuggestionChips: View {
    let suggestions: [ParleySuggestion]
    let alignment: HorizontalAlignment
    let onSelect: (ParleySuggestion) -> Void

    public init(suggestions: [ParleySuggestion], alignment: HorizontalAlignment = .leading,
                onSelect: @escaping (ParleySuggestion) -> Void) {
        self.suggestions = suggestions; self.alignment = alignment; self.onSelect = onSelect
    }

    private var ordered: [ParleySuggestion] {
        suggestions.filter(\.isPrimary) + suggestions.filter { !$0.isPrimary }
    }

    /// Centred, under the empty state, the chips share a line while they fit, each line in the
    /// middle. Leading, after an answer, each follow-up has a line of its own.
    public var body: some View {
        Group {
            if alignment == .center {
                ParleyFlowLayout(spacing: ParleyChipStyle.gap, alignment: .center) { chips }
            } else {
                VStack(alignment: alignment, spacing: ParleyChipStyle.gap) { chips }
            }
        }
        .frame(maxWidth: .infinity, alignment: Alignment(horizontal: alignment, vertical: .center))
    }

    private var chips: some View {
        ForEach(ordered) { suggestion in
            Button { onSelect(suggestion) } label: {
                Text(suggestion.title)
                    .fontWeight(suggestion.isPrimary ? .semibold : nil)
                    .multilineTextAlignment(alignment == .center ? .center : .leading)
            }
            .buttonStyle(ParleyChipStyle())
        }
    }
}

/// A suggestion button: a rounded rectangle in the neutral slate fill, its title in the
/// primary colour. Drawn here rather than by a system style, so it reads the same on iPhone
/// and Mac and is never tinted like a link.
struct ParleyChipStyle: ButtonStyle {
    /// The least height.
    static let height: CGFloat = 36
    static let horizontalPadding: CGFloat = 14
    static let gap: CGFloat = 10
    static let shape = RoundedRectangle(cornerRadius: ParleyStyle.chipRadius, style: .continuous)

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .font(.body)
            .foregroundStyle(.primary)
            // Two lines at most: a long title, or large accessibility text, wraps and then truncates.
            .lineLimit(2)
            .padding(.horizontal, Self.horizontalPadding)
            .padding(.vertical, 7)
            .frame(minHeight: Self.height)
            .background(configuration.isPressed ? ParleyStyle.slatePressedFill : ParleyStyle.slateFill, in: Self.shape)
            .contentShape(Self.shape)
            // A long title wraps inside the row instead of running past its edges.
            .fixedSize(horizontal: false, vertical: true)
    }
}

/// Suggestions over an empty chat: one full-width row each, left-aligned, stacked straight
/// above the composer. A row is 32 pt tall with a 14 pt leading symbol in a hairline
/// outline (`ParleySuggestionRowStyle`), no fill at rest, so a stack of them reads as one even list rather than ragged pills.
public struct ParleySuggestionRows: View {
    let suggestions: [ParleySuggestion]
    let onSelect: (ParleySuggestion) -> Void

    public init(suggestions: [ParleySuggestion], onSelect: @escaping (ParleySuggestion) -> Void) {
        self.suggestions = suggestions; self.onSelect = onSelect
    }

    static let gap: CGFloat = 6

    public var body: some View {
        VStack(alignment: .leading, spacing: Self.gap) {
            ForEach(suggestions.filter(\.isPrimary) + suggestions.filter { !$0.isPrimary }) { suggestion in
                Button { onSelect(suggestion) } label: {
                    HStack(spacing: 10) {
                        Image(systemName: suggestion.systemImage ?? "sparkle")
                            .font(.system(size: 14, weight: .regular))
                            .foregroundStyle(.secondary)
                            .frame(width: 18)
                            .accessibilityHidden(true)
                        Text(suggestion.title)
                            .multilineTextAlignment(.leading)
                        Spacer(minLength: 0)
                    }
                }
                .buttonStyle(ParleySuggestionRowStyle())
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

/// A suggestion row: glyph and text in a 1 pt hairline-outlined rounded row, no fill at rest,
/// a faint tonal fill under the pointer or while pressed. Solid grey slabs read as disabled
/// buttons (r6) and the r10 panel (all three) still called the faint-filled rows "grey slabs";
/// plain rows with nothing at rest didn't look tappable (r8), so the outline carries the
/// affordance.
struct ParleySuggestionRowStyle: ButtonStyle {
    static let height: CGFloat = 32
    static let shape = RoundedRectangle(cornerRadius: 8, style: .continuous)
    static let restFill = Color.clear
    static let outline = ParleyStyle.adaptive(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.12, darkAlpha: 0.14)
    static let hoverFill = ParleyStyle.adaptive(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.05, darkAlpha: 0.07)

    func makeBody(configuration: Configuration) -> some View {
        Row(configuration: configuration)
    }

    private struct Row: View {
        let configuration: Configuration
        @State private var isHovered = false

        var body: some View {
            configuration.label
                .font(ParleyStyle.suggestionRowFont)
                .foregroundStyle(.primary)
                .lineLimit(2)
                .padding(.horizontal, 10)
                .padding(.vertical, 6)
                .frame(maxWidth: .infinity, minHeight: ParleySuggestionRowStyle.height, alignment: .leading)
                .background(isHovered || configuration.isPressed ? ParleySuggestionRowStyle.hoverFill : ParleySuggestionRowStyle.restFill,
                            in: ParleySuggestionRowStyle.shape)
                .overlay(ParleySuggestionRowStyle.shape.strokeBorder(ParleySuggestionRowStyle.outline, lineWidth: 1))
                .contentShape(ParleySuggestionRowStyle.shape)
                .onHover { isHovered = $0 }
                .fixedSize(horizontal: false, vertical: true)
        }
    }
}
