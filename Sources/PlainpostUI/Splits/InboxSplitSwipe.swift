import CoreGraphics
import PlainpostCore

/// A sideways swipe between the Inbox's split tabs, as Safari swipes between tab groups: the
/// iPhone's split pill (a drag on its names the list follows live, `InboxSplitLiveSwipe`) and the Mac's tab
/// header (a two-finger trackpad swipe, one step). The finger moving left shows the next tab,
/// right the previous; one tab per swipe, and none past either end (Tab/⇧Tab wrap, a swipe doesn't).
enum InboxSplitSwipe {
    /// How far a trackpad swipe's horizontal scroll must add up to.
    static let trackpadThreshold: CGFloat = 60
    /// How far past where the finger let go a fling must carry for the pill's drag to count it as
    /// one: about a quick flick's worth (the predicted end runs ~¼ s ahead of the finger).
    static let flingDistance: CGFloat = 100
    /// The pill's fling, in the list's points: a real flick, not the drift a short drag ends with.
    static let pillFlingDistance: CGFloat = 160
    /// The most the list moves per point the finger moves on the pill: a short swipe never crosses
    /// half the page, as it would if the list kept pace with the names (a page per name's gap).
    static let pillGearing: CGFloat = 2

    /// +1 (next), -1 (previous) or 0 for a horizontal finger movement of `translation` points
    /// whose fling would end at `predicted` (nil where there is no fling, as on the trackpad).
    static func step(translation: CGFloat, predicted: CGFloat? = nil, threshold: CGFloat) -> Int {
        let distance = abs(translation) >= threshold ? translation : (predicted.map { abs($0) >= threshold * 2 ? $0 : 0 } ?? 0)
        if distance <= -threshold { return 1 }
        if distance >= threshold { return -1 }
        return 0
    }

    /// Whether a drag that has moved `translation` is sideways: decided once, as it starts, so a
    /// mostly vertical drag on the pill does nothing however it wanders after.
    static func isHorizontal(_ translation: CGSize) -> Bool {
        abs(translation.width) > abs(translation.height)
    }

    /// The tab a drag goes towards: +1 (next) for the finger left of where it started, -1 right, 0 at the start.
    static func direction(of translation: CGFloat) -> Int {
        translation < 0 ? 1 : (translation > 0 ? -1 : 0)
    }

    /// Where the list sits while the finger has moved `translation` across a page `width` wide:
    /// with the finger, 1:1, as far as the neighbour's page; with no neighbour that way it
    /// rubber-bands.
    static func listOffset(translation: CGFloat, width: CGFloat, hasTarget: Bool) -> CGFloat {
        guard width > 0 else { return 0 }
        guard hasTarget else { return rubberBand(translation, dimension: width) }
        return min(max(translation, -width), width)
    }

    /// UIScrollView's edge resistance: `offset` past the end moves less the further it goes, and
    /// never more than `dimension`.
    static func rubberBand(_ offset: CGFloat, dimension: CGFloat, coefficient: CGFloat = 0.55) -> CGFloat {
        guard dimension > 0, offset != 0 else { return 0 }
        let banded = (1 - 1 / (abs(offset) * coefficient / dimension + 1)) * dimension
        return offset < 0 ? -banded : banded
    }

    /// The step a live drag settles on when the finger lets go after `translation`, its fling ending
    /// at `predicted`, on a page `width` wide: towards the neighbour it was dragged past the middle
    /// of the page towards, or flung towards; else 0 (it springs back). A fling back towards the
    /// start cancels even past the middle. Only the neighbour the drag shows: one tab per drag.
    static func liveStep(translation: CGFloat, predicted: CGFloat, width: CGFloat, flingDistance: CGFloat = flingDistance) -> Int {
        let direction = direction(of: translation)
        guard direction != 0, width > 0 else { return 0 }
        // The fling along the drag: positive carries on towards the neighbour, negative goes back.
        let fling = (predicted - translation) * (translation < 0 ? -1 : 1)
        let pastMiddle = abs(translation) >= width / 2
        let goes = fling >= flingDistance || (pastMiddle && fling > -flingDistance)
        return goes ? direction : 0
    }

    /// How far a drag of `offset` has carried the list across its page `width`, 0 to 1.
    static func progress(offset: CGFloat, width: CGFloat) -> CGFloat {
        guard width > 0 else { return 0 }
        return min(abs(offset) / width, 1)
    }

    /// The list's offset for the finger having moved `translation` on the pill, when the next name
    /// over is `gap` from the one under the lens: the list keeps pace with the names (a page per gap)
    /// up to `pillGearing` times the finger, past which the names move less than the finger. Either
    /// way the next name reaches the lens as its page reaches the screen (`stripShift`).
    static func pageTranslation(_ translation: CGFloat, gap: CGFloat, width: CGFloat) -> CGFloat {
        gap > 0 ? translation * min(width / gap, pillGearing) : translation
    }

    /// How far the pill's names have moved, the list at `offset` on a page `width` wide (with Reduce
    /// Motion, the neighbour's page `fade` of the way in, `direction` +1 the next): the inverse of
    /// `pageTranslation`, so the names follow the finger and every animation of the list.
    static func stripShift(
        offset: CGFloat, fade: CGFloat, reducesMotion: Bool, direction: Int, width: CGFloat, gap: CGFloat
    ) -> CGFloat {
        if reducesMotion { return CGFloat(direction) * fade * gap }
        return width > 0 ? -offset * gap / width : 0
    }

    /// How lit each name is, 0 to 1, with the point `x` of the names' row under the lens's centre, the
    /// names spanning `spans` left to right: whole for the name whose centre is there (or past it at
    /// either end), none once the next name's is, and between them a quick ease, so a name lights as a whole as it nears the
    /// lens, not along a straight line.
    static func lit(at x: CGFloat, spans: [ClosedRange<CGFloat>]) -> [CGFloat] {
        let centres = spans.map { ($0.lowerBound + $0.upperBound) / 2 }
        return centres.indices.map { index in
            let distance = x - centres[index]
            let neighbour = distance >= 0 ? index + 1 : index - 1
            // Past either end (a rubber band) the end name keeps its light.
            guard centres.indices.contains(neighbour) else { return 1 }
            let gap = abs(centres[neighbour] - centres[index])
            guard gap > 0 else { return distance == 0 ? 1 : 0 }
            let nearness = min(max(1 - abs(distance) / gap, 0), 1)
            // Smoothstep over the middle half: still near either name, quick between.
            let t = min(max((nearness - 0.25) / 0.5, 0), 1)
            return t * t * (3 - 2 * t)
        }
    }

    /// The lens's width with the point `x` of the names' row under its centre, the names spanning
    /// `spans` left to right: a name's own width while its centre is there, and between two names,
    /// as Safari's lens does, a width between theirs.
    static func lensWidth(at x: CGFloat, spans: [ClosedRange<CGFloat>]) -> CGFloat {
        guard let first = spans.first, let last = spans.last else { return 0 }
        func centre(_ span: ClosedRange<CGFloat>) -> CGFloat { (span.lowerBound + span.upperBound) / 2 }
        func width(_ span: ClosedRange<CGFloat>) -> CGFloat { span.upperBound - span.lowerBound }
        if x <= centre(first) { return width(first) }
        for (left, right) in zip(spans, spans.dropFirst()) where x <= centre(right) {
            let span = centre(right) - centre(left)
            let p = span > 0 ? (x - centre(left)) / span : 1
            return width(left) + (width(right) - width(left)) * p
        }
        return width(last)
    }
}

extension InboxSplitsModel {
    /// The tab `step` places from `id` (+1 the next, -1 the previous), without wrapping; nil
    /// past either end or for a step of 0. A tab no longer listed counts as Important.
    func neighbour(of id: InboxSplitID, step: Int) -> InboxSplitID? {
        InboxSplitSwipe.neighbour(of: id, step: step, in: tabs.map(\.id))
    }
}

extension InboxSplitSwipe {
    /// The tab `step` places from `id` among `ids` (see `InboxSplitsModel.neighbour`).
    static func neighbour(of id: InboxSplitID, step: Int, in ids: [InboxSplitID]) -> InboxSplitID? {
        guard step != 0 else { return nil }
        let index = (ids.firstIndex(of: id) ?? 0) + step
        return ids.indices.contains(index) ? ids[index] : nil
    }
}
