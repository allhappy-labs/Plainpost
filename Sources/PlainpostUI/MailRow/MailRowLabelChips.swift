import SwiftUI

/// The label chips a mail row shows, the same on the iPhone and the Mac: the thread's labels in
/// their order (`MessageRowModel.labelTitles`), the first two as chips and "+N" for the rest: one
/// neutral grey tag each, its label's `MailLabelTint` hue (the drawer dot's) as a 6 pt dot, the
/// same in every row (`MailRowLabelChip`).
struct MailRowLabelChips: Equatable, Sendable {
    /// How many chips show before "+N".
    static let shownLimit = 2
    /// A chip title past this many characters ends in "…", so one long label can't take a Mac row.
    static let titleLimit = 24

    /// Every label, in order: what a row shows in full at accessibility sizes.
    let all: [String]
    /// How many of them show as chips before "+N" (`shownLimit`, fewer in a tight slot).
    let limit: Int

    init(_ titles: [String], limit: Int = Self.shownLimit) {
        all = titles
        self.limit = max(0, min(limit, Self.shownLimit))
    }

    var isEmpty: Bool { all.isEmpty }

    /// The chips before "+N".
    var shown: [String] { Array(all.prefix(limit)) }

    /// "+3" for the labels past the shown ones; nil when every label shows.
    var overflowText: String? {
        all.count > limit ? "+\(all.count - limit)" : nil
    }

    /// The same labels from the fullest to the sparsest: two chips and "+N", one chip and
    /// "+N", then "+N" alone. The Mac's wide row shows the first that fits its chip lane's cap
    /// (`MailboxListMetrics.chipSlotWidth`), so the chips never grow past it.
    var fallbacks: [MailRowLabelChips] {
        guard !all.isEmpty else { return [self] }
        return stride(from: min(limit, all.count), through: 0, by: -1).map { MailRowLabelChips(all, limit: $0) }
    }

    /// A chip's title, cut to `titleLimit` characters with an ellipsis.
    static func chipTitle(_ title: String) -> String {
        title.count > titleLimit ? String(title.prefix(titleLimit - 1)) + "…" : title
    }

    /// The hues a label takes, by `tintIndex`: `MailLabelTint`'s, so a chip matches the
    /// drawer's dot for the same label.
    static var tints: [Color] { MailLabelTint.tints }

    /// Which of `tints` a label takes (`MailLabelTint.index(for:)`), ignoring case.
    static func tintIndex(_ title: String) -> Int { MailLabelTint.index(for: title) }

    static func tint(_ title: String) -> Color { tints[tintIndex(title)] }
}

/// The row's label chips: two and "+N" in a line, or every chip one under the other (`stacked`,
/// the iPhone at accessibility sizes).
struct MailRowLabelChipsView: View {
    let chips: MailRowLabelChips
    var stacked = false
    /// Long titles end in "…" (the Mac's one-line row); the iPhone's row shows them whole.
    var truncatesTitles = false

    var body: some View {
        if stacked {
            VStack(alignment: .leading, spacing: 2) {
                ForEach(chips.all, id: \.self) { chip($0) }
            }
        } else {
            HStack(spacing: 4) {
                ForEach(chips.shown, id: \.self) { chip($0) }
                if let overflow = chips.overflowText {
                    MailRowLabelChip(text: overflow, dot: nil)
                }
            }
        }
    }

    private func chip(_ title: String) -> some View {
        MailRowLabelChip(text: truncatesTitles ? MailRowLabelChips.chipTitle(title) : title, dot: MailRowLabelChips.tint(title))
    }
}

/// One label chip, as the iPhone's and the Mac's rows (and the Mac painter's cached pictures)
/// draw it: the neutral `PlainpostChip` with the label's hue as its dot; "+N" has no dot.
struct MailRowLabelChip: View {
    let text: String
    let dot: Color?

    var body: some View {
        PlainpostChip(text: text, tint: nil, dot: dot)
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(text)
    }
}

#if os(macOS)
/// The Mac wide row's chip lane: the label chips and a returned reminder's chip, right-aligned
/// 8 pt before the star's lane, never wider than `MailboxListMetrics.chipSlotWidth`. It is only
/// as wide as what the row shows, so a row without chips lets its preview run on to 8 pt
/// before the star's lane, and a row with chips ends its preview 8 pt before the first chip
/// (r11 panel: the fixed slot left ~215 pt of empty row on chip-less rows). The star's and the
/// time's lanes stay fixed, so stars and times still line up. When two chips and "+N" don't
/// fit beside the reminder, one chip and "+N" do, then "+N" alone
/// (`MailRowLabelChips.fallbacks`). `MacMailRowNativePainter` makes the same choice for the
/// rows it draws.
struct MailRowChipSlot: View {
    let chips: MailRowLabelChips
    var reminderLabel: String? = nil

    /// Whether the row has anything for the lane: without it the lane (and its gap) is gone.
    var isEmpty: Bool { chips.isEmpty && reminderLabel == nil }

    var body: some View {
        if !isEmpty {
            MailRowChipLaneLayout(maxWidth: MailboxListMetrics.chipSlotWidth) {
                ViewThatFits(in: .horizontal) {
                    ForEach(Array(chips.fallbacks.enumerated()), id: \.offset) { _, variant in
                        HStack(spacing: MailRowChipSlot.spacing) {
                            if !variant.isEmpty {
                                MailRowLabelChipsView(chips: variant, truncatesTitles: true)
                            }
                            if let reminderLabel {
                                ReminderRowMark(label: reminderLabel)
                            }
                        }
                        .fixedSize()
                    }
                }
            }
        }
    }

    /// Between the chips, and between the last chip and the reminder's.
    static let spacing: CGFloat = 4
}

/// Offers its one subview at most `maxWidth` and takes the subview's own size, so the chips'
/// `ViewThatFits` picks the fullest variant that fits the cap and the lane is exactly as wide
/// as that variant (a `.frame(maxWidth:)` would grow to the cap).
private struct MailRowChipLaneLayout: Layout {
    let maxWidth: CGFloat

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        guard let child = subviews.first else { return .zero }
        let width = min(proposal.width ?? maxWidth, maxWidth)
        return child.sizeThatFits(ProposedViewSize(width: width, height: proposal.height))
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        guard let child = subviews.first else { return }
        let width = min(proposal.width ?? maxWidth, maxWidth)
        child.place(at: CGPoint(x: bounds.maxX, y: bounds.midY), anchor: .trailing,
                    proposal: ProposedViewSize(width: width, height: proposal.height))
    }
}
#endif
