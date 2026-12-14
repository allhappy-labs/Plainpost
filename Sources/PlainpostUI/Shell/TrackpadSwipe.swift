#if os(macOS)
import AppKit
import SwiftUI

extension View {
    /// A two-finger horizontal trackpad swipe over this view calls `onStep` once per swipe: +1 when
    /// the fingers move left, -1 right (`InboxSplitSwipe.step`), whatever the scroll direction
    /// setting. Clicks, hovers and vertical scrolls pass through untouched.
    func trackpadSwipe(threshold: CGFloat = InboxSplitSwipe.trackpadThreshold, onStep: @escaping (Int) -> Void) -> some View {
        background(TrackpadSwipeReader(threshold: threshold, onStep: onStep))
    }
}

/// Watches the window's scroll events (a local monitor) for those over its own frame. It draws
/// nothing and is never hit, so it doesn't take the view's clicks.
private struct TrackpadSwipeReader: NSViewRepresentable {
    let threshold: CGFloat
    let onStep: (Int) -> Void

    func makeNSView(context: Context) -> ReaderView {
        let view = ReaderView()
        view.threshold = threshold
        view.onStep = onStep
        return view
    }

    func updateNSView(_ view: ReaderView, context: Context) {
        view.threshold = threshold
        view.onStep = onStep
    }

    static func dismantleNSView(_ view: ReaderView, coordinator: ()) {
        view.stop()
    }

    final class ReaderView: NSView {
        var threshold: CGFloat = InboxSplitSwipe.trackpadThreshold
        var onStep: (Int) -> Void = { _ in }
        private var monitor: Any?
        private var tracker = TrackpadSwipeTracker()

        override func hitTest(_ point: NSPoint) -> NSView? { nil }

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            stop()
            guard window != nil else { return }
            monitor = NSEvent.addLocalMonitorForEvents(matching: .scrollWheel) { [weak self] event in
                self?.handle(event)
                return event
            }
        }

        func stop() {
            if let monitor { NSEvent.removeMonitor(monitor) }
            monitor = nil
        }

        private func handle(_ event: NSEvent) {
            // A trackpad's own phases only: no mouse wheel, no momentum after the fingers lift.
            guard event.hasPreciseScrollingDeltas, event.momentumPhase.isEmpty else { return }
            let phase: TrackpadSwipeTracker.Phase
            if event.phase.contains(.began) {
                phase = .began
            } else if event.phase.contains(.ended) || event.phase.contains(.cancelled) {
                phase = .ended
            } else if event.phase.contains(.changed) {
                phase = .changed
            } else {
                return
            }
            let inside = window != nil && event.window === window && bounds.contains(convert(event.locationInWindow, from: nil))
            let step = tracker.feed(
                phase: phase, inside: inside, deltaX: event.scrollingDeltaX, deltaY: event.scrollingDeltaY,
                naturalDirection: event.isDirectionInvertedFromDevice, threshold: threshold
            )
            if step != 0 { onStep(step) }
        }
    }
}

/// One trackpad swipe's travel: it starts over the view, adds up the fingers' sideways
/// movement, and steps once when that passes the threshold.
struct TrackpadSwipeTracker {
    enum Phase { case began, changed, ended }

    private var tracking = false
    private var stepped = false
    private var travel: CGFloat = 0

    /// The step this event makes (+1 next, -1 previous, 0 none). `naturalDirection` is the
    /// event's `isDirectionInvertedFromDevice`: natural scrolling reports the fingers' way as is.
    mutating func feed(
        phase: Phase, inside: Bool, deltaX: CGFloat, deltaY: CGFloat, naturalDirection: Bool, threshold: CGFloat
    ) -> Int {
        switch phase {
        case .began:
            tracking = inside
            stepped = false
            travel = 0
        case .ended:
            tracking = false
            return 0
        case .changed:
            break
        }
        // Mostly sideways; a vertical scroll that drifts doesn't count.
        guard tracking, !stepped, abs(deltaX) > abs(deltaY) else { return 0 }
        travel += naturalDirection ? deltaX : -deltaX
        let step = InboxSplitSwipe.step(translation: travel, threshold: threshold)
        if step != 0 { stepped = true }
        return step
    }
}
#endif
