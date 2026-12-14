#if os(macOS)
import AppKit
import SwiftUI

/// The Mac list header's split tabs as the iPhone's split pill draws them (`SplitPillStyle`): a
/// glass capsule holding the names, dim, and a clear glass lens over the chosen one, lit. The names
/// stay put and a click moves the lens: it slides to the clicked name, resizing to it on the way,
/// each name lighting as the lens passes over it, as the iPhone's does under a drag
/// (`InboxSplitSwipe.lensWidth`, `.lit`). Each name keeps its tab's identifier
/// (`mail.listHeader.tab.<index>`) for VoiceOver tooling and the tests.
struct MacSplitPill: View {
    struct Segment: Equatable {
        let id: String
        let title: String
        let count: Int?
        let identifier: String
    }

    /// The capsule's height: a little taller than the header's 28 pt controls, as the iPhone's
    /// pill is beside its buttons.
    static let height: CGFloat = 32
    /// The lens's height inside the capsule.
    static let lensHeight: CGFloat = 26
    /// The space around the lens, the same at either end as above and below.
    static let inset: CGFloat = (height - lensHeight) / 2

    let segments: [Segment]
    let selected: String?
    let choose: (String) -> Void
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    /// Each name's span along the row.
    @State private var spans: [String: ClosedRange<CGFloat>] = [:]

    var body: some View {
        let ordered = segments.compactMap { spans[$0.id] }
        let chosen = selected.flatMap { spans[$0] }
        MacSplitPillContent(
            segments: segments, selected: selected, spans: $spans,
            ordered: ordered.count == segments.count ? ordered : [],
            x: chosen.map { ($0.lowerBound + $0.upperBound) / 2 } ?? 0,
            showsLens: chosen != nil, choose: choose
        )
        // The lens travels; with reduced motion it moves at once.
        .animation(reduceMotion ? nil : SplitPillStyle.slide, value: selected)
        .padding(.horizontal, Self.inset)
        .frame(height: Self.height)
        .background { Capsule().fill(.clear).glassEffect(.regular, in: Capsule()) }
        .clipShape(Capsule())
        .accessibilityElement(children: .contain)
        .accessibilityLabel("Splits")
    }

    /// The pill's width for these names, as the header lays it out.
    @MainActor static func width(of segments: [(title: String, count: Int?)]) -> CGFloat {
        segments.reduce(2 * inset) { $0 + nameWidth(title: $1.title, count: $1.count) }
    }

    /// One name's width at rest: its text, padded, as `SplitPillName` lays it out.
    @MainActor static func nameWidth(title: String, count: Int?) -> CGFloat {
        let key = "\(title)\u{1F}\(count.map(String.init) ?? "")"
        if let cached = widthCache[key] { return cached }
        let size = PlainpostTokens.Typography.headerTabSize
        func width(_ text: String, _ font: NSFont) -> CGFloat {
            ceil((text as NSString).size(withAttributes: [.font: font]).width)
        }
        var text = width(title, .systemFont(ofSize: size, weight: .semibold))
        if let count {
            text += 4 + width(count.formatted(), .monospacedDigitSystemFont(ofSize: size, weight: .semibold))
        }
        let result = max(text + 2 * SplitPillStyle.horizontalPadding, SplitPillStyle.minWidth)
        widthCache[key] = result
        return result
    }

    @MainActor private static var widthCache: [String: CGFloat] = [:]
}

/// The capsule's inside, its lens at the point `x` of the names' row: animatable, so a moving lens
/// sizes and lights the names it passes frame by frame.
private struct MacSplitPillContent: View, Animatable {
    let segments: [MacSplitPill.Segment]
    let selected: String?
    @Binding var spans: [String: ClosedRange<CGFloat>]
    /// The names' spans left to right, or empty while not all are measured.
    let ordered: [ClosedRange<CGFloat>]
    var x: CGFloat
    let showsLens: Bool
    let choose: (String) -> Void

    nonisolated var animatableData: CGFloat {
        get { x }
        set { x = newValue }
    }

    var body: some View {
        let measured = !ordered.isEmpty
        let lensWidth = measured ? InboxSplitSwipe.lensWidth(at: x, spans: ordered) : 0
        let lit = measured ? InboxSplitSwipe.lit(at: x, spans: ordered) : segments.map { $0.id == selected ? 1 : 0 }
        let lensLeading = x - lensWidth / 2
        let showsLens = showsLens && measured
        // The dim names are the buttons, each fading as it lights, so the glass has no copy of the
        // lit one to bend; the lit names lie over the lens, sharp.
        MacSplitNames(segments: segments, selected: selected, lit: false, opacity: lit.map { 1 - $0 }, choose: choose)
            .coordinateSpace(.named(MacSplitNames.space))
            .onPreferenceChange(MacSplitSpans.self) { spans = $0 }
            .background(alignment: .leading) {
                Capsule()
                    .fill(SplitPillStyle.veil)
                    .frame(width: lensWidth, height: MacSplitPill.lensHeight)
                    .offset(x: lensLeading)
                    .opacity(showsLens ? 1 : 0)
            }
            .overlay(alignment: .leading) {
                Color.clear
                    .frame(width: lensWidth, height: MacSplitPill.lensHeight)
                    .glassEffect(SplitPillStyle.lens, in: Capsule())
                    .offset(x: lensLeading)
                    .opacity(showsLens ? 1 : 0)
                    .allowsHitTesting(false)
                    .accessibilityHidden(true)
            }
            .overlay {
                MacSplitNames(segments: segments, selected: selected, lit: true, opacity: lit, choose: choose)
                    .allowsHitTesting(false)
                    .accessibilityHidden(true)
            }
    }
}

/// Each name's span along the row, by split id.
private struct MacSplitSpans: PreferenceKey {
    static let defaultValue: [String: ClosedRange<CGFloat>] = [:]
    static func reduce(value: inout [String: ClosedRange<CGFloat>], nextValue: () -> [String: ClosedRange<CGFloat>]) {
        value.merge(nextValue()) { $1 }
    }
}

/// The pill's names in a row: dim (the buttons, measured, with each tab's identifier) or lit.
private struct MacSplitNames: View {
    static let space = "MacSplitPill.row"

    let segments: [MacSplitPill.Segment]
    let selected: String?
    let lit: Bool
    /// Each name's opacity, left to right.
    let opacity: [CGFloat]
    let choose: (String) -> Void

    var body: some View {
        HStack(spacing: 0) {
            ForEach(Array(segments.enumerated()), id: \.element.id) { index, segment in
                let shown = opacity.indices.contains(index) ? opacity[index] : (lit ? 0 : 1)
                if lit {
                    SplitPillName(title: segment.title, count: segment.count, lit: true, height: MacSplitPill.height)
                        .opacity(shown)
                } else {
                    MacSplitNameButton(segment: segment, isSelected: segment.id == selected, opacity: shown) {
                        choose(segment.id)
                    }
                    .background {
                        GeometryReader { proxy in
                            let frame = proxy.frame(in: .named(Self.space))
                            Color.clear.preference(key: MacSplitSpans.self, value: [segment.id: frame.minX...frame.maxX])
                        }
                    }
                }
            }
        }
    }
}

/// One dim name as a button: a click chooses its split; under the pointer it brightens a little.
private struct MacSplitNameButton: View {
    let segment: MacSplitPill.Segment
    let isSelected: Bool
    let opacity: CGFloat
    let action: () -> Void
    @State private var isHovered = false

    var body: some View {
        Button(action: action) {
            SplitPillName(title: segment.title, count: segment.count, lit: false, height: MacSplitPill.height,
                          hovered: isHovered && !isSelected)
                .opacity(opacity)
        }
        .buttonStyle(.plain)
        .onHover { isHovered = $0 }
        .animation(.easeOut(duration: 0.12), value: isHovered)
        // Its own, since the chosen name's dim copy is see-through (lit over the lens).
        .accessibilityLabel(segment.count.map { "\(segment.title), \($0)" } ?? segment.title)
        .accessibilityAddTraits(isSelected ? .isSelected : [])
        .accessibilityIdentifier(segment.identifier)
    }
}
#endif
