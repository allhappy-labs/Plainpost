#if os(iOS)
import PlainpostCore
import SwiftUI

/// Smart Inbox's splits as a floating glass capsule, as Safari's tab overview shows tab groups: a glass
/// lens sits fixed in its middle, and the names ("Important 175  All 214  Newsletters 12") move under
/// it. Dragging the capsule sideways moves the names with the finger and the Inbox list with them, the
/// neighbouring split's page sliding in beside it (`InboxSplitLiveSwipe`); the lens grows or shrinks to
/// the name coming under it, and the name under it is lit. Tapping a name brings it to the lens: the
/// next or previous slides the list as a drag would, any other shows at once. At accessibility sizes
/// it collapses to a Menu (no lens), which drags the list the same way.
struct MobileSplitPill: View {
    /// The capsule's height, as Safari's bar.
    static let height: CGFloat = 48
    /// The lens's height inside the capsule.
    static let lensHeight: CGFloat = 42
    /// The space around the lens, the same above and below.
    static let lensInset: CGFloat = (height - lensHeight) / 2
    /// The capsule's widest: Safari's bar's, on the widest phones.
    static let maxWidth: CGFloat = 440
    /// A split's arrival, the list's slide and the names' with it: unhurried, no bounce.
    static let slide: Animation = SplitPillStyle.slide

    @ObservedObject var splits: InboxSplitsModel
    @ObservedObject var mailbox: MailboxController
    /// Read only in the gesture and by the names and the haptic, so a drag frame redraws neither the pill nor the shell.
    let swipe: InboxSplitLiveSwipe
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @Environment(\.accessibilityReduceMotion) private var reduceMotion
    /// Each name's span along the row, for the lens and how far a drag carries the list.
    @State private var itemSpans: [InboxSplitID: ClosedRange<CGFloat>] = [:]
    /// True while a drag is down: a drag the system cancels (no end) springs back too.
    @GestureState private var isDragging = false

    private var items: [MobileSplitPillItem] { MobileSplitPillItem.items(for: splits.tabs) }

    var body: some View {
        Group {
            if dynamicTypeSize.isAccessibilitySize {
                menu
            } else {
                MobileSplitStrip(
                    swipe: swipe, items: items, spans: $itemSpans, selected: mailbox.selectedSplitID,
                    isDragging: isDragging, choose: { choose($0) }
                )
                .frame(maxWidth: Self.maxWidth)
                // Behind the names rather than holding them, so the lens over them bends them, not the pill's glass.
                .background { Capsule().fill(.clear).glassEffect(.regular, in: Capsule()) }
                .contentShape(Capsule())
                .highPriorityGesture(swipeGesture)
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("mailbox.split-pill")
                .padding(.horizontal, 16)
            }
        }
        // Once per choice: a drag's on release, a tap's as it lands.
        .sensoryFeedback(.selection, trigger: swipe.feedback)
        .onChange(of: mailbox.selectedSplitID) { _, split in swipe.selectionChanged(to: split) }
        .onChange(of: isDragging) { _, down in
            guard !down else { return }
            // After the drag's own end, which has settled it already; one the system cancelled has none.
            Task { @MainActor in settle(swipe.release(translation: .zero, predicted: .zero)) }
        }
    }

    /// The list follows the finger, geared (`InboxSplitSwipe.pageTranslation`), and the names follow
    /// the list; on release it settles on the neighbour or springs back.
    private var swipeGesture: some Gesture {
        DragGesture(minimumDistance: 12, coordinateSpace: .global)
            .updating($isDragging) { _, down, _ in down = true }
            .onChanged { value in
                let selected = mailbox.selectedSplitID
                let scale = pageScale(from: selected, towards: InboxSplitSwipe.direction(of: value.translation.width))
                swipe.change(translation: value.translation * scale, selected: selected, reducesMotion: reduceMotion) { step in
                    splits.neighbour(of: selected, step: step)
                }
            }
            .onEnded { value in
                let scale = pageScale(from: swipe.origin ?? mailbox.selectedSplitID, towards: swipe.direction)
                settle(swipe.release(translation: value.translation * scale, predicted: value.predictedEndTranslation * scale))
            }
    }

    /// Page points per point the names move, from `selected` towards the neighbour a `step` away.
    private func pageScale(from selected: InboxSplitID, towards step: Int) -> CGFloat {
        let width = swipe.pageWidth
        guard width > 0, let gap = MobileSplitStrip.gap(from: selected, towards: splits.neighbour(of: selected, step: step), spans: itemSpans)
        else { return 1 }
        return InboxSplitSwipe.pageTranslation(1, gap: gap, width: width)
    }

    private func settle(_ release: InboxSplitLiveSwipe.Release) {
        switch release {
        case .none:
            break
        case .springBack:
            withAnimation(.spring(duration: 0.45, bounce: 0.15)) { swipe.springBack() } completion: {
                swipe.springBackFinished()
            }
        case let .slide(id):
            withAnimation(Self.slide) { swipe.slideHome() } completion: { commit(id) }
        case let .fade(id):
            withAnimation(.easeInOut(duration: 0.2)) { swipe.fadeIn() } completion: { commit(id) }
        }
    }

    /// The slide is done: the list switches to the split under the page that slid in.
    private func commit(_ id: InboxSplitID) {
        MobileSplitPillItem.select(id, in: mailbox)
        swipe.committed(id)
    }

    /// A tap, the menu or VoiceOver: a neighbour slides in as a drag's would; any other split shows at
    /// once, its name moving to the lens.
    private func choose(_ id: InboxSplitID) {
        let selected = mailbox.selectedSplitID
        guard selected != id, swipe.incoming != id else { return }
        let ids = items.map(\.id)
        let step = (ids.firstIndex(of: id) ?? 0) - (ids.firstIndex(of: selected) ?? 0)
        let start = swipe.start(to: id, from: selected, step: step, reducesMotion: reduceMotion)
        if start == .none {
            MobileSplitPillItem.select(id, in: mailbox)
        } else {
            settle(start)
        }
    }

    private var menu: some View {
        let selected = items.first { $0.id == mailbox.selectedSplitID } ?? items.first
        return MobileSplitPillMenu(
            items: items,
            selectedID: mailbox.selectedSplitID,
            selectedTitle: selected?.menuTitle ?? "",
            choose: choose
        )
        .equatable()
        .highPriorityGesture(swipeGesture)
        .glassEffect(.regular, in: Capsule())
        .accessibilityLabel(selected?.menuTitle ?? "Splits")
        // VoiceOver's swipe up and down, as the finger's drag sideways.
        .accessibilityAdjustableAction { direction in
            let step = direction == .increment ? 1 : (direction == .decrement ? -1 : 0)
            if let id = splits.neighbour(of: mailbox.selectedSplitID, step: step) { choose(id) }
        }
        .accessibilityIdentifier("mailbox.split-pill")
        .padding(.horizontal, 16)
    }
}

/// Isolated split picker menu: equatable on `(items, selectedID)` so unrelated `MailboxController`
/// publishes (selection, scroll, unread filter) don't rebuild an open glass split menu.
private struct MobileSplitPillMenu: View, Equatable {
    let items: [MobileSplitPillItem]
    let selectedID: InboxSplitID
    let selectedTitle: String
    let choose: (InboxSplitID) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.items == rhs.items
            && lhs.selectedID == rhs.selectedID
            && lhs.selectedTitle == rhs.selectedTitle
    }

    var body: some View {
        Menu {
            ForEach(items) { item in
                Button { choose(item.id) } label: {
                    if item.id == selectedID {
                        Label(item.menuTitle, systemImage: "checkmark")
                    } else {
                        Text(item.menuTitle)
                    }
                }
                .accessibilityIdentifier(item.accessibilityIdentifier)
            }
        } label: {
            HStack(spacing: 4) {
                Text(selectedTitle).fontWeight(.semibold)
                Image(systemName: "chevron.down").accessibilityHidden(true)
            }
            .font(.subheadline)
            .foregroundStyle(Color.primary)
            .lineLimit(1)
            .padding(.horizontal, 16)
            .frame(minHeight: MobileSplitPill.height)
            .contentShape(Capsule())
        }
    }
}

/// The capsule's inside: the lens fixed in the middle and the names' row under it, moved so the
/// point the drag (or a slide) has reached is under the lens's centre. As Safari's bar: the names lie
/// dim under the lens, whose rim bends them as they reach it, and the name nearest the lens is drawn
/// lit over it, sharp, its dim copy fading as it lights, lighting and dimming as a whole. Only this reads the
/// drag's offset in the pill.
private struct MobileSplitStrip: View {
    /// The soft ends, a share of the width, which say there are more names that way.
    private static let fadeLength: CGFloat = 0.08

    let swipe: InboxSplitLiveSwipe
    let items: [MobileSplitPillItem]
    @Binding var spans: [InboxSplitID: ClosedRange<CGFloat>]
    let selected: InboxSplitID
    let isDragging: Bool
    let choose: (InboxSplitID) -> Void
    @State private var width: CGFloat = 0

    /// How far the names move from `origin`'s centre under the lens to `target`'s; with no target, `origin`'s width.
    static func gap(from origin: InboxSplitID, towards target: InboxSplitID?, spans: [InboxSplitID: ClosedRange<CGFloat>]) -> CGFloat? {
        guard let from = spans[origin] else { return nil }
        guard let target, let to = spans[target] else { return from.upperBound - from.lowerBound }
        return abs((to.lowerBound + to.upperBound) / 2 - (from.lowerBound + from.upperBound) / 2)
    }

    var body: some View {
        let origin = swipe.origin ?? selected
        let ordered = items.compactMap { spans[$0.id] }
        let from = spans[origin]
        let centre = from.map { ($0.lowerBound + $0.upperBound) / 2 } ?? 0
        let gap = Self.gap(from: origin, towards: swipe.target, spans: spans) ?? 0
        let x = centre + swipe.stripShift(gap: gap)
        let lensWidth = InboxSplitSwipe.lensWidth(at: x, spans: ordered)
        let lit = ordered.count == items.count ? InboxSplitSwipe.lit(at: x, spans: ordered) : items.map { $0.id == selected ? 1 : 0 }
        let lift: CGFloat = isDragging ? 1.06 : 1
        let offset = width / 2 - x
        // The capsule's own size; the names' row, wider, hangs off its leading edge, moved by the drag.
        // A drag frame changes only offsets, the lens's width and the names' opacities, and nothing is
        // drawn offscreen but the glass.
        Color.clear
            .frame(maxWidth: .infinity, minHeight: MobileSplitPill.height, maxHeight: MobileSplitPill.height)
            // Where the names are measured: a copy that never moves, so measuring never moves them.
            .background(alignment: .leading) { MobileSplitMeasure(items: items, spans: $spans).hidden() }
            // Under the lens a veil, so the mail behind the pill is calm there: clear glass would show it
            // sharp, since glass doesn't see the glass under it.
            .background {
                Capsule()
                    .fill(SplitPillStyle.veil)
                    .frame(width: lensWidth, height: MobileSplitPill.lensHeight)
                    .scaleEffect(lift)
                    .opacity(from == nil ? 0 : 1)
            }
            // The dim names, each fading as it lights, so the glass has no copy of the lit one to mirror.
            .overlay(alignment: .leading) {
                MobileSplitNames(items: items, selected: selected, lit: false, opacity: lit.map { 1 - $0 }, choose: choose)
                    .offset(x: offset)
            }
            .overlay {
                Color.clear
                    .frame(width: lensWidth, height: MobileSplitPill.lensHeight)
                    .glassEffect(SplitPillStyle.lens, in: Capsule())
                    .scaleEffect(lift)
                    .opacity(from == nil ? 0 : 1)
                    .allowsHitTesting(false)
                    .accessibilityHidden(true)
            }
            // The lit names over the lens, sharp.
            .overlay(alignment: .leading) {
                MobileSplitNames(items: items, selected: selected, lit: true, opacity: lit, choose: choose)
                    .offset(x: offset)
                    .allowsHitTesting(false)
                    .accessibilityHidden(true)
            }
            // A soft end says there are more names that way.
            .mask {
                LinearGradient(
                    stops: [.init(color: .clear, location: 0), .init(color: .black, location: Self.fadeLength),
                            .init(color: .black, location: 1 - Self.fadeLength), .init(color: .clear, location: 1)],
                    startPoint: .leading, endPoint: .trailing
                )
            }
            .clipShape(Capsule())
            .animation(.spring(duration: 0.3, bounce: 0.3), value: isDragging)
            .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { width = $0 }
            // A tap's name comes to the lens; a slide's has come with the list already.
            .animation(MobileSplitPill.slide, value: selected)
    }
}

/// The pill's names in a row, dim (the buttons, with each split's identifier) or lit.
private struct MobileSplitNames: View {
    let items: [MobileSplitPillItem]
    let selected: InboxSplitID
    let lit: Bool
    /// Each name's opacity, left to right.
    let opacity: [CGFloat]
    let choose: (InboxSplitID) -> Void

    var body: some View {
        HStack(spacing: 0) {
            ForEach(Array(items.enumerated()), id: \.element.id) { index, item in
                let shown = opacity.indices.contains(index) ? opacity[index] : (lit ? 0 : 1)
                if lit {
                    MobileSplitName(item: item, lit: true).opacity(shown)
                } else {
                    Button { choose(item.id) } label: { MobileSplitName(item: item, lit: false).opacity(shown) }
                        .buttonStyle(.plain)
                        // Its own, since the chosen name's dim copy is see-through (lit over the lens).
                        .accessibilityLabel(item.unreadCount.map { "\(item.title), \($0)" } ?? item.title)
                        .accessibilityAddTraits(item.id == selected ? .isSelected : [])
                        .accessibilityIdentifier(item.accessibilityIdentifier)
                }
            }
        }
        .fixedSize()
    }
}

/// The names as they'd lie at rest, hidden, measured.
private struct MobileSplitMeasure: View {
    let items: [MobileSplitPillItem]
    @Binding var spans: [InboxSplitID: ClosedRange<CGFloat>]

    var body: some View {
        HStack(spacing: 0) {
            ForEach(items) { item in
                MobileSplitName(item: item, lit: false)
                    .onGeometryChange(for: ClosedRange<CGFloat>.self) { proxy in
                        let frame = proxy.frame(in: .named(MobileSplitStripSpace.name))
                        return frame.minX...frame.maxX
                    } action: { spans[item.id] = $0 }
            }
        }
        .fixedSize()
        .coordinateSpace(.named(MobileSplitStripSpace.name))
        .accessibilityHidden(true)
    }
}

/// One split's name and unread count, the shared name at the pill's height.
private struct MobileSplitName: View {
    let item: MobileSplitPillItem
    let lit: Bool

    var body: some View {
        SplitPillName(title: item.title, count: item.unreadCount, lit: lit, height: MobileSplitPill.height)
    }
}

private enum MobileSplitStripSpace {
    static let name = "MobileSplitStrip.row"
}

private extension CGSize {
    static func * (size: CGSize, scale: CGFloat) -> CGSize {
        CGSize(width: size.width * scale, height: size.height * scale)
    }
}
#endif
