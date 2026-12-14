import SwiftUI

/// Lays subviews out left to right, wrapping when a row is full. With `stretchesLast`, the last
/// subview (a recipient field's text field) takes the rest of its row, so the space after the
/// chips is the field's to tap, or long-press for Paste.
struct FlowLayout: Layout {
    var spacing: CGFloat = 6
    var lineSpacing: CGFloat = 6
    var stretchesLast = true

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let width = proposal.width ?? .infinity
        var x: CGFloat = 0, y: CGFloat = 0, rowHeight: CGFloat = 0, widest: CGFloat = 0
        for subview in subviews {
            let size = Self.size(of: subview, within: width)
            if x > 0, x + size.width > width {
                x = 0
                y += rowHeight + lineSpacing
                rowHeight = 0
            }
            x += size.width + spacing
            rowHeight = max(rowHeight, size.height)
            widest = max(widest, x - spacing)
        }
        return CGSize(width: proposal.width ?? widest, height: y + rowHeight)
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        // Each row is laid out first, so its subviews can share one centre line.
        var rows: [[(index: Int, size: CGSize)]] = [[]]
        var x = bounds.minX
        for (index, subview) in subviews.enumerated() {
            var size = Self.size(of: subview, within: bounds.width)
            if x > bounds.minX, x + size.width > bounds.maxX {
                rows.append([])
                x = bounds.minX
            }
            if stretchesLast, index == subviews.count - 1 { size.width = max(size.width, bounds.maxX - x) }
            rows[rows.count - 1].append((index, size))
            x += size.width + spacing
        }
        var y = bounds.minY
        for row in rows {
            let height = row.map(\.size.height).max() ?? 0
            var x = bounds.minX
            for item in row {
                subviews[item.index].place(
                    at: CGPoint(x: x, y: y + (height - item.size.height) / 2),
                    proposal: ProposedViewSize(item.size)
                )
                x += item.size.width + spacing
            }
            y += height + lineSpacing
        }
    }

    /// A subview's ideal size, never wider than a row, so a long address wraps in place
    /// instead of running off the edge.
    private static func size(of subview: LayoutSubview, within width: CGFloat) -> CGSize {
        let ideal = subview.sizeThatFits(.unspecified)
        guard ideal.width > width, width.isFinite else { return ideal }
        return subview.sizeThatFits(ProposedViewSize(width: width, height: nil))
    }
}
