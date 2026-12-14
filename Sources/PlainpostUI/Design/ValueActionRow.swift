import SwiftUI

/// A value and the text action that goes with it (an address and "Change", a code and "Copy", a
/// status and "Retry"): one line where both fit whole at the reader's text size, else the value on
/// the full width and the action on its own line under it, leading. Neither is squeezed: on one
/// line the value is never truncated and the action never wraps; stacked, the value wraps (an
/// address or a host breaks onto a second line rather than losing its middle).
///
/// An iPhone (compact width) is stricter: the line holds the value and one short action only
/// (`compactActionMaxWidth`); two actions, or a longer one, go under the value. The Mac's and the
/// iPad's columns keep the line wherever it fits. An icon-only control (a chevron, a toggle, a
/// small icon button) can stay beside its text without this. Each view is built once
/// (`LineOrStackLayout`), so a row that changes layout keeps its state, focus and presentations.
public struct ValueActionRow<Value: View, Action: View>: View {
    /// The widest action an iPhone keeps on the value's line ("Copy", "Retry", "Show original").
    public static var compactActionMaxWidth: CGFloat { 120 }

    private let alignment: VerticalAlignment
    private let spacing: CGFloat
    private let stackedSpacing: CGFloat
    private let valueMinWidth: CGFloat?
    private let value: Value
    private let action: Action
    #if os(iOS)
    @Environment(\.horizontalSizeClass) private var sizeClass
    #endif

    /// - Parameters:
    ///   - alignment: the one-line layout's vertical alignment.
    ///   - spacing: the least gap between the value and the action on one line.
    ///   - stackedSpacing: the gap between the value and the action stacked.
    ///   - valueMinWidth: lets the value wrap beside the action while it keeps at least this
    ///     width (prose, not an identifier: a notice's message on an iPad); nil keeps the line
    ///     only for a value that fits whole.
    public init(
        alignment: VerticalAlignment = .center,
        spacing: CGFloat = PlainpostTokens.Spacing.m,
        stackedSpacing: CGFloat = PlainpostTokens.Spacing.xs,
        valueMinWidth: CGFloat? = nil,
        @ViewBuilder value: () -> Value,
        @ViewBuilder action: () -> Action
    ) {
        self.alignment = alignment
        self.spacing = spacing
        self.stackedSpacing = stackedSpacing
        self.valueMinWidth = valueMinWidth
        self.value = value()
        self.action = action()
    }

    private var isCompact: Bool {
        #if os(iOS)
        sizeClass == .compact
        #else
        false
        #endif
    }

    public var body: some View {
        LineOrStackLayout(
            alignment: alignment, spacing: spacing, stackedSpacing: stackedSpacing, spreads: true,
            stackedOrder: .leadingFirst, valueMinWidth: isCompact ? nil : valueMinWidth,
            trailingMaxWidth: isCompact ? Self.compactActionMaxWidth : nil
        ) {
            Group { value }.layoutValue(key: LineOrStackLayout.Trailing.self, value: false)
            Group { action }.layoutValue(key: LineOrStackLayout.Trailing.self, value: true)
        }
    }
}

/// A group of text buttons: a primary (Save, Approve, Continue), its secondary actions (Cancel,
/// Reclassify Existing) and a destructive one (Delete).
///
/// On an iPhone (compact width) a group of two or more always stacks, every button the full width:
/// the primary first, then the secondary actions, then the destructive one set apart, never several
/// buttons side by side on a narrow screen. On the Mac and the iPad they sit side by side where
/// every button fits whole at the reader's text size, else one under another, leading. Each slot
/// may hold several buttons; each is built once, so state, focus and presentations survive a change
/// of layout.
public struct ActionButtonRow<Secondary: View, Primary: View, Destructive: View>: View {
    private let spacing: CGFloat
    private let spreads: Bool
    private let secondary: Secondary
    private let primary: Primary
    private let destructive: Destructive
    #if os(iOS)
    @Environment(\.horizontalSizeClass) private var sizeClass
    #endif

    /// - Parameters:
    ///   - spreads: side by side, the secondary at the leading edge and the primary at the trailing
    ///     one (Cancel … Approve); otherwise all sit together at the leading edge, the primary
    ///     first (Save, Reclassify Existing, Delete).
    public init(
        spacing: CGFloat = PlainpostTokens.Spacing.s,
        spreads: Bool = true,
        @ViewBuilder secondary: () -> Secondary,
        @ViewBuilder primary: () -> Primary,
        @ViewBuilder destructive: () -> Destructive
    ) {
        self.spacing = spacing
        self.spreads = spreads
        self.secondary = secondary()
        self.primary = primary()
        self.destructive = destructive()
    }

    private var isCompact: Bool {
        #if os(iOS)
        sizeClass == .compact
        #else
        false
        #endif
    }

    public var body: some View {
        if isCompact {
            CompactButtonStack(spacing: spacing, separation: PlainpostTokens.Spacing.l) {
                Group { primary }.layoutValue(key: CompactButtonStack.Rank.self, value: 0)
                Group { secondary }.layoutValue(key: CompactButtonStack.Rank.self, value: 1)
                Group { destructive }.layoutValue(key: CompactButtonStack.Rank.self, value: 2)
            }
            .environment(\.plainpostButtonsFillProposedWidth, true)
        } else if spreads {
            LineOrStackLayout(
                alignment: .center, spacing: spacing, stackedSpacing: spacing, spreads: true,
                stackedOrder: .trailingFirst
            ) {
                Group { secondary; destructive }.layoutValue(key: LineOrStackLayout.Trailing.self, value: false)
                Group { primary }.layoutValue(key: LineOrStackLayout.Trailing.self, value: true)
            }
        } else {
            LineOrStackLayout(
                alignment: .center, spacing: spacing, stackedSpacing: spacing, spreads: false,
                stackedOrder: .leadingFirst
            ) {
                Group { primary }.layoutValue(key: LineOrStackLayout.Trailing.self, value: false)
                Group { secondary; destructive }.layoutValue(key: LineOrStackLayout.Trailing.self, value: true)
            }
        }
    }
}

extension ActionButtonRow where Destructive == EmptyView {
    public init(
        spacing: CGFloat = PlainpostTokens.Spacing.s,
        spreads: Bool = true,
        @ViewBuilder secondary: () -> Secondary,
        @ViewBuilder primary: () -> Primary
    ) {
        self.init(spacing: spacing, spreads: spreads, secondary: secondary, primary: primary, destructive: { EmptyView() })
    }
}

/// An iPhone's button group: one button keeps its own width; two or more go one under another,
/// each offered the full width (buttons in the kit's style take it, `plainpostButtonsFillProposedWidth`),
/// in `Rank` order, the destructive rank set apart by `separation`.
struct CompactButtonStack: Layout {
    /// 0 the primary, 1 the secondary actions, 2 the destructive one.
    struct Rank: LayoutValueKey {
        static let defaultValue = 1
    }

    var spacing: CGFloat
    var separation: CGFloat

    private func ordered(_ subviews: Subviews) -> [Int] {
        subviews.indices
            .filter { subviews[$0].sizeThatFits(.unspecified) != .zero }
            .sorted { (subviews[$0][Rank.self], $0) < (subviews[$1][Rank.self], $1) }
    }

    private func gap(before index: Int, after previous: Int?, _ subviews: Subviews) -> CGFloat {
        guard let previous else { return 0 }
        let setApart = subviews[index][Rank.self] == 2 && subviews[previous][Rank.self] != 2
        return setApart ? separation : spacing
    }

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let order = ordered(subviews)
        guard !order.isEmpty else { return .zero }
        if order.count == 1 { return subviews[order[0]].sizeThatFits(.unspecified) }
        let width = proposal.width.flatMap { $0.isFinite ? $0 : nil }
            ?? order.map { subviews[$0].sizeThatFits(.unspecified).width }.max() ?? 0
        var height: CGFloat = 0
        var previous: Int?
        for index in order {
            height += gap(before: index, after: previous, subviews)
                + subviews[index].sizeThatFits(ProposedViewSize(width: width, height: nil)).height
            previous = index
        }
        return CGSize(width: width, height: height)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        let order = ordered(subviews)
        for index in subviews.indices where !order.contains(index) {
            subviews[index].place(at: bounds.origin, proposal: .zero)
        }
        if order.count == 1 {
            subviews[order[0]].place(at: bounds.origin, proposal: .unspecified)
            return
        }
        var y = bounds.minY
        var previous: Int?
        for index in order {
            y += gap(before: index, after: previous, subviews)
            let size = subviews[index].sizeThatFits(ProposedViewSize(width: bounds.width, height: nil))
            subviews[index].place(
                at: CGPoint(x: bounds.minX, y: y), proposal: ProposedViewSize(width: bounds.width, height: size.height))
            y += size.height
            previous = index
        }
    }
}

extension EnvironmentValues {
    /// Buttons in the kit's style take the width they're offered (an iPhone's stacked button
    /// group) rather than their label's.
    @Entry public var plainpostButtonsFillProposedWidth: Bool = false
}

extension View {
    /// An identifier (an email address, a server name): whole, wrapping onto more lines where its
    /// row has no room, never cut in the middle while a second line is there to take it. Pair it
    /// with `Text(identifier:)`, which lets it break at its parts rather than mid-word.
    public func identifierWrapping() -> some View {
        lineLimit(nil)
            .fixedSize(horizontal: false, vertical: true)
    }
}

extension Text {
    /// An address or a host that wraps at its parts ("reader@example" / ".test"), never hyphenated
    /// mid-word ("exam-ple"): on the iPhone, whose text hyphenates, the text gets break points
    /// after "@" and before each ".", and its accessibility label stays the identifier as written.
    /// The Mac doesn't hyphenate, so it shows the identifier as it is.
    public init(identifier: String) {
        #if os(iOS)
        self = Text(verbatim: IdentifierLineBreaks.breakable(identifier)).accessibilityLabel(identifier)
        #else
        self = Text(verbatim: identifier)
        #endif
    }
}

/// Where an identifier may wrap: a zero-width space after "@" and before each "." past the first
/// character, so the line breaker has whole parts to break between and never hyphenates.
public enum IdentifierLineBreaks {
    static let breakPoint: Character = "\u{200B}"

    public static func breakable(_ identifier: String) -> String {
        var result = ""
        result.reserveCapacity(identifier.count + 4)
        for (index, character) in identifier.enumerated() {
            if character == ".", index > 0 { result.append(breakPoint) }
            result.append(character)
            if character == "@" { result.append(breakPoint) }
        }
        return result
    }
}

/// One line where every subview fits at its ideal (unwrapped) width, else one under another, each
/// offered the full width so text wraps. On the line the leading group packs from the leading edge,
/// and the trailing group (`Trailing`) from the trailing edge when `spreads`, else right after it.
/// With `valueMinWidth`, a single leading view may also wrap on the line, beside the trailing
/// group, while it keeps at least that width (a notice's message beside its button on an iPad).
/// Empty subviews (an `EmptyView` slot, a false `if`) take no room and no gap.
struct LineOrStackLayout: Layout {
    /// Which group a subview belongs to: the value or secondary (false), the action or primary (true).
    struct Trailing: LayoutValueKey {
        static let defaultValue = false
    }

    enum StackedOrder { case leadingFirst, trailingFirst }

    var alignment: VerticalAlignment
    var spacing: CGFloat
    var stackedSpacing: CGFloat
    var spreads: Bool
    var stackedOrder: StackedOrder
    var valueMinWidth: CGFloat? = nil
    /// Keeps the line only for a single trailing view no wider than this (an iPhone's one short
    /// action beside its value); nil allows any trailing group that fits.
    var trailingMaxWidth: CGFloat? = nil

    /// Whether widths fit on one line in `width` (nil, an ideal-size query: the line).
    static func fitsOnOneLine(idealWidths: [CGFloat], spacing: CGFloat, width: CGFloat?) -> Bool {
        guard let width, width.isFinite else { return true }
        let gaps = spacing * CGFloat(max(idealWidths.count - 1, 0))
        return idealWidths.reduce(0, +) + gaps <= width + 0.5
    }

    private func shown(_ subviews: Subviews) -> [Int] {
        subviews.indices.filter { subviews[$0].sizeThatFits(.unspecified) != .zero }
    }

    private func stackOrder(_ indices: [Int], _ subviews: Subviews) -> [Int] {
        let leading = indices.filter { !subviews[$0][Trailing.self] }
        let trailing = indices.filter { subviews[$0][Trailing.self] }
        return stackedOrder == .leadingFirst ? leading + trailing : trailing + leading
    }

    private func lineWidth(_ indices: [Int], _ subviews: Subviews) -> CGFloat {
        indices.map { subviews[$0].sizeThatFits(.unspecified).width }.reduce(0, +)
            + spacing * CGFloat(max(indices.count - 1, 0))
    }

    /// Each shown subview's proposal on one line, or nil where they go one under another.
    private func lineProposals(_ indices: [Int], _ subviews: Subviews, width: CGFloat?) -> [Int: ProposedViewSize]? {
        let ideal = indices.map { subviews[$0].sizeThatFits(.unspecified).width }
        if let trailingMaxWidth {
            let trailing = indices.filter { subviews[$0][Trailing.self] }
            if trailing.count > 1 || lineWidth(trailing, subviews) > trailingMaxWidth { return nil }
        }
        if Self.fitsOnOneLine(idealWidths: ideal, spacing: spacing, width: width) {
            return Dictionary(uniqueKeysWithValues: indices.map { ($0, ProposedViewSize.unspecified) })
        }
        let leading = indices.filter { !subviews[$0][Trailing.self] }
        let trailing = indices.filter { subviews[$0][Trailing.self] }
        guard let valueMinWidth, let width, leading.count == 1, !trailing.isEmpty else { return nil }
        let remaining = width - lineWidth(trailing, subviews) - spacing
        guard remaining >= valueMinWidth else { return nil }
        var proposals = Dictionary(uniqueKeysWithValues: trailing.map { ($0, ProposedViewSize.unspecified) })
        proposals[leading[0]] = ProposedViewSize(width: remaining, height: nil)
        return proposals
    }

    private func lineMetrics(_ proposals: [Int: ProposedViewSize], _ subviews: Subviews) -> (above: CGFloat, below: CGFloat) {
        proposals.reduce((above: CGFloat(0), below: CGFloat(0))) { result, entry in
            let dimensions = subviews[entry.key].dimensions(in: entry.value)
            let guide = dimensions[alignment]
            return (max(result.above, guide), max(result.below, dimensions.height - guide))
        }
    }

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let indices = shown(subviews)
        guard !indices.isEmpty else { return .zero }
        let line = lineWidth(indices, subviews)
        let proposed = proposal.width.flatMap { $0.isFinite ? $0 : nil }
        if let proposals = lineProposals(indices, subviews, width: proposed) {
            let metrics = lineMetrics(proposals, subviews)
            return CGSize(width: proposed ?? line, height: metrics.above + metrics.below)
        }
        let width = proposed ?? line
        let heights = stackOrder(indices, subviews).map {
            subviews[$0].sizeThatFits(ProposedViewSize(width: width, height: nil)).height
        }
        return CGSize(width: width, height: heights.reduce(0, +) + stackedSpacing * CGFloat(heights.count - 1))
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        let indices = shown(subviews)
        for index in subviews.indices where !indices.contains(index) {
            subviews[index].place(at: bounds.origin, proposal: .zero)
        }
        guard !indices.isEmpty else { return }
        if let proposals = lineProposals(indices, subviews, width: bounds.width) {
            let metrics = lineMetrics(proposals, subviews)
            let leading = indices.filter { !subviews[$0][Trailing.self] }
            let trailing = indices.filter { subviews[$0][Trailing.self] }
            var x = bounds.minX
            func place(_ index: Int) {
                let subview = subviews[index]
                let offer = proposals[index] ?? .unspecified
                let size = subview.sizeThatFits(offer)
                let guide = subview.dimensions(in: offer)[alignment]
                subview.place(at: CGPoint(x: x, y: bounds.minY + metrics.above - guide), proposal: ProposedViewSize(size))
                x += size.width + spacing
            }
            leading.forEach(place)
            if spreads, !trailing.isEmpty {
                x = max(x, bounds.maxX - lineWidth(trailing, subviews))
            }
            trailing.forEach(place)
            return
        }
        var y = bounds.minY
        for index in stackOrder(indices, subviews) {
            let subview = subviews[index]
            let size = subview.sizeThatFits(ProposedViewSize(width: bounds.width, height: nil))
            subview.place(
                at: CGPoint(x: bounds.minX, y: y),
                proposal: ProposedViewSize(width: bounds.width, height: size.height))
            y += size.height + stackedSpacing
        }
    }
}
