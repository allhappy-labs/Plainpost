import SwiftUI
#if os(macOS)
import AppKit
#endif

/// What a Remind Me popover opens beside: the control that asked for it.
public enum RemindMeAnchor: Hashable, Sendable {
    /// The open conversation's header button.
    case conversationHeader
    /// A row's clock: a mail row by its message, or a reminder row by its job.
    case row(String)
    /// A whole mail row: where `row` falls back when its clock isn't showing.
    case rowFrame(String)
}

/// Where the popover sits over the window, given the control it belongs to.
enum RemindMePopoverPlacement {
    static let margin: CGFloat = 8
    static let gap: CGFloat = 4
    /// No control to stand by: the top of the window, as the Command Center opens.
    static let unanchoredTop: CGFloat = 96

    /// Below the control with their trailing edges aligned, above it if it doesn't fit below,
    /// and always inside the window.
    static func origin(anchor: CGRect?, popover: CGSize, container: CGSize) -> CGPoint {
        func clamped(_ value: CGFloat, _ size: CGFloat, in length: CGFloat) -> CGFloat {
            max(margin, min(value, length - size - margin))
        }
        guard let anchor else {
            return CGPoint(x: clamped((container.width - popover.width) / 2, popover.width, in: container.width),
                           y: clamped(unanchoredTop, popover.height, in: container.height))
        }
        let below = anchor.maxY + gap
        let above = anchor.minY - gap - popover.height
        let y = below + popover.height <= container.height - margin || above < margin ? below : above
        return CGPoint(x: clamped(anchor.maxX - popover.width, popover.width, in: container.width),
                       y: clamped(y, popover.height, in: container.height))
    }
}

#if os(macOS)
/// The views that can anchor a popover at this moment. Rows come and go as the list scrolls, so
/// each marks itself and the popover looks it up when it opens.
@MainActor
public final class RemindMeAnchors {
    private final class Box {
        weak var view: NSView?
        init(_ view: NSView) { self.view = view }
    }

    private var boxes: [RemindMeAnchor: Box] = [:]

    public init() {}

    func register(_ view: NSView, as anchor: RemindMeAnchor) { boxes[anchor] = Box(view) }

    func unregister(_ view: NSView, from anchor: RemindMeAnchor) {
        if boxes[anchor]?.view === view { boxes[anchor] = nil }
    }

    /// A row's clock shows only under the pointer; the row itself is always there.
    private static func withFallback(_ anchor: RemindMeAnchor) -> [RemindMeAnchor] {
        if case let .row(id) = anchor { [anchor, .rowFrame(id)] } else { [anchor] }
    }

    /// The frame of the first of `anchors` on screen in `host`'s window, in `host`'s coordinates.
    func frame(of anchors: [RemindMeAnchor], in host: NSView) -> CGRect? {
        for anchor in anchors.flatMap(Self.withFallback) {
            guard let view = boxes[anchor]?.view, view.window != nil, view.window === host.window, !view.visibleRect.isEmpty else { continue }
            return host.convert(view.bounds, from: view)
        }
        return nil
    }
}

/// Behind a control, marks it as an anchor. Takes no clicks and adds nothing to accessibility.
struct RemindMeAnchorMarker: NSViewRepresentable {
    let anchor: RemindMeAnchor
    let anchors: RemindMeAnchors?

    func makeNSView(context: Context) -> MarkerView { MarkerView() }

    func updateNSView(_ view: MarkerView, context: Context) { view.update(anchor: anchor, anchors: anchors) }

    static func dismantleNSView(_ view: MarkerView, coordinator: ()) { view.update(anchor: nil, anchors: nil) }

    final class MarkerView: NSView {
        private var anchor: RemindMeAnchor?
        private var anchors: RemindMeAnchors?

        func update(anchor: RemindMeAnchor?, anchors: RemindMeAnchors?) {
            if let old = self.anchor, old != anchor || self.anchors !== anchors { self.anchors?.unregister(self, from: old) }
            self.anchor = anchor
            self.anchors = anchors
            if let anchor { anchors?.register(self, as: anchor) }
        }

        override func hitTest(_ point: NSPoint) -> NSView? { nil }
    }
}

/// Fills the popover's overlay and reads where its anchor is, in the overlay's coordinates.
struct RemindMeAnchorReader: NSViewRepresentable {
    let anchors: [RemindMeAnchor]
    let registry: RemindMeAnchors
    let onChange: (CGRect?) -> Void

    func makeNSView(context: Context) -> ReaderView { ReaderView() }

    func updateNSView(_ view: ReaderView, context: Context) {
        view.anchors = anchors
        view.registry = registry
        view.onChange = onChange
        view.read()
    }

    final class ReaderView: NSView {
        var anchors: [RemindMeAnchor] = []
        var registry: RemindMeAnchors?
        var onChange: (CGRect?) -> Void = { _ in }
        private var last: CGRect??
        private(set) var latched: CGRect?

        override var isFlipped: Bool { true }
        override func hitTest(_ point: NSPoint) -> NSView? { nil }

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            read()
        }

        override func layout() {
            super.layout()
            read()
        }

        func read() {
            // The first frame found holds for the popover's life: the hover clock leaves with
            // the pointer, and the popover doesn't follow it.
            guard latched == nil, window != nil, let registry else { return }
            let frame = registry.frame(of: anchors, in: self)
            latched = frame
            guard last != .some(frame) else { return }
            last = .some(frame)
            // During a layout pass: the state it sets waits for the next.
            DispatchQueue.main.async { [onChange] in onChange(frame) }
        }
    }
}
#endif
