import CoreGraphics
#if os(iOS)
import SwiftUI
#endif

/// Whether the mail list's floating controls (the split pill and the nav) are tucked away, as in
/// Superhuman: scrolling down through the list hides them for more rows, scrolling back up shows
/// them again. A direction counts only once the list has moved `threshold` points that way, so a
/// wobble of the finger doesn't flicker them. Near the top they always show, and the bounce past
/// the bottom changes nothing.
struct MobileScrollChrome: Equatable, Sendable {
    /// How far the list has to move one way before the controls follow.
    static let threshold: CGFloat = 24
    /// Within this of the top the controls always show.
    static let topZone: CGFloat = 24

    private(set) var isHidden = false
    /// The furthest point reached in the current direction: the lowest offset while shown, the
    /// highest while hidden. Nil until the next move after the controls were shown from outside.
    private var anchor: CGFloat?

    /// The list moved to `offset` points below its top, of `maxOffset` it can scroll at all.
    /// `isUserDriven` is false for an idle or programmatic move (rows loading, scroll to top):
    /// those reset the anchor without hiding or showing anything, except at the top.
    mutating func scrolled(to offset: CGFloat, maxOffset: CGFloat, isUserDriven: Bool) {
        if offset <= Self.topZone || maxOffset <= Self.topZone {
            isHidden = false
            anchor = offset
            return
        }
        // The rubber band past the bottom moves back up when it settles; that isn't the reader
        // scrolling up.
        let offset = min(offset, maxOffset)
        guard isUserDriven, let anchor else {
            self.anchor = offset
            return
        }
        if isHidden {
            let highest = max(anchor, offset)
            self.anchor = highest
            if highest - offset >= Self.threshold {
                isHidden = false
                self.anchor = offset
            }
        } else {
            let lowest = min(anchor, offset)
            self.anchor = lowest
            if offset - lowest >= Self.threshold {
                isHidden = true
                self.anchor = offset
            }
        }
    }

    /// Shows the controls again (another list, Select, VoiceOver); the next move starts afresh.
    mutating func show() {
        isHidden = false
        anchor = nil
    }
}

#if os(iOS)
/// Feeds a list's scroll to `MobileScrollChrome` and reports whether the floating controls hide.
/// Only the reader's own scrolling and its fling count; rows loading or a scroll to the top don't.
struct MobileScrollChromeReader: ViewModifier {
    /// Written from scroll callbacks only, never read in `body`: the list doesn't observe it.
    let tuck: MobileFloatingBarsTuck
    /// False while the controls have to stay: Select, VoiceOver.
    let isEnabled: Bool
    @State private var chrome = MobileScrollChrome()
    @State private var isUserDriven = false

    private struct Sample: Equatable {
        var offset: CGFloat
        var maxOffset: CGFloat
    }

    func body(content: Content) -> some View {
        content
            .onScrollPhaseChange { _, phase in
                isUserDriven = phase == .interacting || phase == .decelerating
            }
            .onScrollGeometryChange(for: Sample.self) { geometry in
                let insets = geometry.contentInsets
                return Sample(
                    offset: geometry.contentOffset.y + insets.top,
                    maxOffset: geometry.contentSize.height + insets.top + insets.bottom - geometry.containerSize.height
                )
            } action: { _, sample in
                guard isEnabled else { return }
                chrome.scrolled(to: sample.offset, maxOffset: sample.maxOffset, isUserDriven: isUserDriven)
                publish()
            }
            .onChange(of: isEnabled) { _, enabled in
                if !enabled { reveal() }
            }
            // Another list, or back from a conversation: the controls are there.
            .onAppear(perform: reveal)
    }

    private func reveal() {
        chrome.show()
        publish()
    }

    private func publish() {
        if tuck.isTucked != chrome.isHidden { tuck.isTucked = chrome.isHidden }
    }
}

/// Slides one floating control off the bottom edge and back. A spring both ways, so a reversal
/// halfway picks up from where the control is; `lag` lets the controls leave and return one
/// after another, the edge-side one leaving first, so they part rather than overlap. With Reduce
/// Motion they fade instead.
struct MobileTuckAway: ViewModifier {
    let isTucked: Bool
    /// How far down the control goes: off the screen with its shadow.
    let travel: CGFloat
    /// Seconds this control waits behind the others: (on leaving, on returning).
    var lag: (hide: Double, show: Double) = (0, 0)
    @Environment(\.accessibilityReduceMotion) private var reduceMotion

    static let hideSlide = Animation.spring(duration: 0.34, bounce: 0)
    static let showSlide = Animation.spring(duration: 0.42, bounce: 0.12)

    func body(content: Content) -> some View {
        // The nearer `animation` wins: the fade keeps its own timing inside the slide.
        content
            .opacity(isTucked ? 0 : 1)
            .animation(fade, value: isTucked)
            .offset(y: isTucked && !reduceMotion ? travel : 0)
            .animation(slide, value: isTucked)
            .allowsHitTesting(!isTucked)
            .accessibilityHidden(isTucked)
    }

    private var slide: Animation {
        isTucked ? Self.hideSlide.delay(lag.hide) : Self.showSlide.delay(lag.show)
    }

    private var fade: Animation {
        if reduceMotion { return .easeInOut(duration: 0.2) }
        // Gone a little before the slide ends, back a little before it lands.
        return isTucked ? .easeIn(duration: 0.26).delay(lag.hide + 0.04) : .easeOut(duration: 0.22).delay(lag.show)
    }
}

/// Whether the list has tucked the floating bars away. Only the views it moves read it (the bars,
/// the notices above them); the shell and the list hand it on without reading it, so a tuck
/// while scrolling re-renders the bars and not the whole mail screen. Its readers are views of
/// their own (`MobileFloatingBarTuck`, `MobileNoticeInset`): a modifier without state of its own
/// is evaluated with the view that applies it, which would observe the tuck there.
@Observable @MainActor
final class MobileFloatingBarsTuck {
    var isTucked = false
}

extension View {
    /// Tucks this floating bar when the list has and the screen allows it (`MobileTuckAway`).
    /// `isAllowed`: only the Mail list tucks its bars; Calendar, Search and a conversation keep theirs.
    func mobileFloatingBarTuck(
        tuck: MobileFloatingBarsTuck, isAllowed: Bool, travel: CGFloat, lag: (hide: Double, show: Double) = (0, 0)
    ) -> some View {
        MobileFloatingBarTuck(content: self, tuck: tuck, isAllowed: isAllowed, travel: travel, lag: lag)
    }

    /// The notices' bottom inset: above the floating bars while they show (`barsShow`: not hidden
    /// by the screen or the keyboard); when they tuck, the notices follow them down, and step
    /// back up when they return.
    func mobileNoticeInset(
        tuck: MobileFloatingBarsTuck, isAllowed: Bool, barsShow: Bool, barsInset: CGFloat, otherInset: CGFloat
    ) -> some View {
        MobileNoticeInset(content: self, tuck: tuck, isAllowed: isAllowed, barsShow: barsShow,
                          barsInset: barsInset, otherInset: otherInset)
    }
}

private struct MobileFloatingBarTuck<Content: View>: View {
    let content: Content
    let tuck: MobileFloatingBarsTuck
    let isAllowed: Bool
    let travel: CGFloat
    let lag: (hide: Double, show: Double)

    var body: some View {
        content.modifier(MobileTuckAway(isTucked: isAllowed && tuck.isTucked, travel: travel, lag: lag))
    }
}

private struct MobileNoticeInset<Content: View>: View {
    let content: Content
    let tuck: MobileFloatingBarsTuck
    let isAllowed: Bool
    let barsShow: Bool
    let barsInset: CGFloat
    let otherInset: CGFloat

    var body: some View {
        let tucked = isAllowed && tuck.isTucked
        content
            .padding(.bottom, barsShow && !tucked ? barsInset : otherInset)
            .animation(MobileTuckAway.hideSlide, value: tucked)
    }
}
#endif
