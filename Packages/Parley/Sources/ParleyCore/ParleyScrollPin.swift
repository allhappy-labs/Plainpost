/// Whether a chat transcript follows its newest content. It starts pinned to the bottom and
/// asks for a scroll to the bottom whenever the content or the viewport changes size. The
/// reader scrolling up unpins it; scrolling back to the bottom, or sending, pins it again.
/// Pinned, it also asks for a scroll when the view is left past the end of content that got
/// shorter, so no blank space stays below the last item.
public struct ParleyScrollPin: Equatable, Sendable {
    public struct Geometry: Equatable, Sendable {
        /// How far the content is scrolled: the top of the viewport, in content coordinates.
        public var offset: Double
        public var contentHeight: Double
        public var viewportHeight: Double

        public init(offset: Double, contentHeight: Double, viewportHeight: Double) {
            self.offset = offset; self.contentHeight = contentHeight; self.viewportHeight = viewportHeight
        }

        /// Content below the viewport; negative when the viewport reaches past the end.
        var below: Double { contentHeight - offset - viewportHeight }
        var scrolls: Bool { contentHeight > viewportHeight }
    }

    /// Within this distance of the end the reader counts as at the bottom.
    public static let nearBottom: Double = 24

    public private(set) var isPinned = true
    private var last: Geometry?

    public init() {}

    /// Takes the scroll view's new geometry and returns whether to scroll to the bottom now.
    /// `isUserScrolling` is true while the reader's finger or momentum moves the content:
    /// nothing scrolls under it, and where it is decides the pin.
    public mutating func geometryChanged(_ geometry: Geometry, isUserScrolling: Bool = false) -> Bool {
        defer { last = geometry }
        let atBottom = geometry.below <= Self.nearBottom
        if isUserScrolling {
            isPinned = atBottom
            return false
        }
        guard let last else { return wantsScroll(geometry) }
        let resized = geometry.contentHeight != last.contentHeight || geometry.viewportHeight != last.viewportHeight
        guard resized else {
            // Only the offset moved: the reader scrolled, or a scroll this asked for landed.
            isPinned = atBottom
            return isPinned && geometry.scrolls && geometry.below < -0.5
        }
        // Moved up although the content didn't get shorter: the reader scrolling while a reply grows.
        if geometry.offset < last.offset - 0.5, geometry.contentHeight >= last.contentHeight, !atBottom {
            isPinned = false
            return false
        }
        return wantsScroll(geometry)
    }

    /// The reader sent a message: pinned again, and the transcript scrolls to it.
    public mutating func sent() -> Bool {
        isPinned = true
        return true
    }

    private func wantsScroll(_ geometry: Geometry) -> Bool {
        isPinned && geometry.scrolls && abs(geometry.below) > 0.5
    }
}
