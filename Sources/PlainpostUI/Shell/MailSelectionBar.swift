import SwiftUI

/// The selection bars' accessibility ids, one scheme on both apps (the iPhone's): the bar,
/// its count, each action ("mail.selection.done") and ending the selection (the iPhone's
/// Cancel, the Mac's Clear).
extension MailSelectionAction {
    static let barIdentifier = "mail.selection.bar"
    static let countIdentifier = "mail.selection.count"
    static let cancelIdentifier = "mail.selection.cancel"
    var identifier: String { "mail.selection.\(rawValue)" }
}

/// What the selection bar shows: "N selected" and the actions that apply to the selected
/// conversations, as `MailSelectionPlan` (the iPhone's too) offers them: Not done in place of
/// Done in the Done view, no Trash in Trash, Label and Move for one account's mail.
struct MailSelectionBarModel: Equatable {
    let count: Int
    let actions: [MailSelectionAction]
    /// Every selected conversation is starred, so Star takes the stars off.
    let allStarred: Bool

    init(count: Int, allStarred: Bool, actions: [MailSelectionAction] = MailSelectionPlan(listRole: nil, rows: []).actions) {
        self.count = count
        self.allStarred = allStarred
        self.actions = actions
    }

    /// The bar for `plan`: its actions, and Star or Unstar as the plan reads it.
    init(count: Int, plan: MailSelectionPlan) {
        self.init(count: count, allStarred: plan.allStarred, actions: plan.actions)
    }

    var title: String { "\(count) selected" }

    func title(for action: MailSelectionAction) -> String {
        action == .star && allStarred ? "Unstar" : action.title
    }

    func systemImage(for action: MailSelectionAction) -> String {
        action == .star && allStarred ? "star.slash" : action.systemImage
    }
}

/// The selection bar, one view on both apps over `MailSelectionBarModel`: "12 selected" and
/// the bulk actions. On the Mac it is the strip under the work area, in place of the hint
/// strip, with each action's key and Esc to clear; on the iPhone a glass card over the list's
/// foot, icons only, its Cancel in the navigation bar. Nothing asks first; each batch leaves a
/// toast with Undo.
struct MailSelectionBar: View {
    static let identifier = MailSelectionAction.barIdentifier

    let model: MailSelectionBarModel
    let perform: (MailSelectionAction) -> Void
    /// Ends the selection (the Mac's Clear); nil where the shell has its own (the iPhone's Cancel).
    var clear: (() -> Void)?

    var body: some View {
        bar
            .accessibilityElement(children: .contain)
            #if os(macOS)
            .accessibilityLabel(Text(model.title))
            #endif
            .accessibilityIdentifier(Self.identifier)
    }

    #if os(macOS)
    private var bar: some View {
        // The full bar; where it doesn't fit, the actions keep their icon and key and drop
        // their titles, so nothing truncates ("Clear Esc" least of all).
        ViewThatFits(in: .horizontal) {
            content(showsTitles: true)
            content(showsTitles: false)
        }
        // The hint strip's band: it takes the strip's place.
        .hintStripChrome()
    }

    private func content(showsTitles: Bool) -> some View {
        HStack(spacing: PlainpostTokens.Spacing.m) {
            count
                .fixedSize()
            ForEach(model.actions) { action in
                Button { perform(action) } label: {
                    HStack(spacing: PlainpostTokens.Spacing.xs) {
                        Image(systemName: model.systemImage(for: action))
                        if showsTitles { Text(model.title(for: action)) }
                        Keycap(action.keys)
                    }
                    .fixedSize()
                }
                .buttonStyle(.borderless)
                .help("\(model.title(for: action)) (\(action.keys))")
                .accessibilityLabel(Text(model.title(for: action)))
                .accessibilityIdentifier(action.identifier)
            }
            Spacer(minLength: 0)
            if let clear {
                Button(action: clear) { Self.clearLabel.fixedSize() }
                    .buttonStyle(.borderless)
                    .fixedSize()
                    .layoutPriority(1)
                    .help("Clear the selection (Esc)")
                    .accessibilityLabel(Text("Clear selection"))
                    .accessibilityIdentifier(MailSelectionAction.cancelIdentifier)
            }
        }
    }

    /// "Clear" and its Esc keycap.
    static var clearLabel: some View {
        HStack(spacing: PlainpostTokens.Spacing.xs) {
            Text("Clear")
            Keycap("Esc")
        }
    }
    #else
    private var bar: some View {
        VStack(spacing: 6) {
            count
            HStack(spacing: 0) {
                ForEach(model.actions) { action in
                    Button { perform(action) } label: {
                        Image(systemName: model.systemImage(for: action))
                            .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xl))
                            .frame(maxWidth: .infinity, minHeight: PlainpostTokens.Metrics.hitTarget)
                            .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .disabled(model.count == 0)
                    .accessibilityLabel(model.title(for: action))
                    .accessibilityIdentifier(action.identifier)
                }
            }
        }
        .padding(PlainpostTokens.Spacing.s)
        .glassEffect(.regular, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.sheet, style: .continuous))
        .padding(.horizontal, PlainpostTokens.Spacing.l)
    }
    #endif

    /// "12 selected": the Mac's caption on its strip, the iPhone's footnote over its icons.
    private var count: some View {
        Text(model.title)
            #if os(macOS)
            .font(PlainpostTokens.Typography.caption.weight(.semibold))
            .foregroundStyle(PlainpostTokens.Palette.primaryText)
            #else
            .font(PlainpostTokens.Typography.footnote.weight(.semibold))
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            #endif
            .accessibilityIdentifier(MailSelectionAction.countIdentifier)
    }
}

#if os(iOS)
/// A chosen row's check mark, before the row while selecting.
struct MailSelectionMark: View {
    let isChosen: Bool

    var body: some View {
        Image(systemName: isChosen ? "checkmark.circle.fill" : "circle")
            .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxl))
            .foregroundStyle(isChosen ? PlainpostTokens.Palette.accent : PlainpostTokens.Palette.secondaryText)
            .padding(.leading, 6)
            .accessibilityHidden(true)
    }
}
#endif
