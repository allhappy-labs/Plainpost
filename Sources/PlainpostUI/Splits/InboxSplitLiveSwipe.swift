import CoreGraphics
import Observation
import PlainpostCore

/// A drag on the iPhone's split pill that the Inbox list follows live, as Safari's tab overview
/// follows a drag between tab groups: the pill's names move under its fixed lens with the finger,
/// the list slides with them, the neighbouring split's page beside it (the previous on the left, the
/// next on the right). Let go past the middle or with a flick and it settles on the neighbour;
/// otherwise it springs back. Past either end it rubber-bands. One split per drag. A tap on the
/// neighbour's name slides the same way (`start`); any other split shows at once.
///
/// The pill (an overlay) and the list (in the navigation stack) both read this, so a drag frame
/// changes only what reads the offset, never the shell. The views animate its moves; this decides.
/// With Reduce Motion nothing slides: the neighbour's page cross-fades in on release.
///
/// idle → dragging → springingBack → idle, or dragging → sliding (fading) → handingOff → idle: the
/// neighbour's page stays over the list until the list shows that split's rows (`listShows`), so the
/// switch has no flash, or until `handoffTimeout`.
@MainActor @Observable
final class InboxSplitLiveSwipe {
    enum Phase: Equatable, Sendable {
        case idle
        /// A mostly vertical drag: nothing happens until it ends.
        case ignoring
        case dragging
        case springingBack
        /// Committed: the list slides the rest of the way (Reduce Motion: the page fades in).
        case sliding
        /// The split is chosen; the neighbour's page shows until the list has its rows.
        case handingOff
    }

    /// How a release goes on: what the view animates, then reports back.
    enum Release: Equatable, Sendable {
        /// Nothing to animate (no drag, or Reduce Motion's cancel).
        case none
        /// Animate `springBack()`, then `springBackFinished()`.
        case springBack
        /// Animate `slideHome()`, then choose the split and call `committed(_:)`.
        case slide(InboxSplitID)
        /// Reduce Motion: animate `fadeIn()`, then choose the split and call `committed(_:)`.
        case fade(InboxSplitID)
    }

    private(set) var phase: Phase = .idle
    /// The split the list showed as the drag began.
    private(set) var origin: InboxSplitID?
    /// The neighbour whose page is beside the list; nil at either end.
    private(set) var target: InboxSplitID?
    /// +1 when the target is the next split (its page on the right), -1 the previous, 0 none.
    private(set) var direction = 0
    /// The list's horizontal offset.
    private(set) var offset: CGFloat = 0
    /// Reduce Motion: how far the neighbour's page has faded in over the list, 0 to 1.
    private(set) var fade: CGFloat = 0
    private(set) var reducesMotion = false
    /// The list's width, which a drag's progress and the commit's "past the middle" are of.
    var pageWidth: CGFloat = 0
    /// Bumped on each choice of split from the pill (a commit, a tap): the selection haptic's trigger,
    /// so a drag's commit plays it once, on release.
    private(set) var feedback = 0
    /// The longest the neighbour's page waits for the list's rows after a commit.
    @ObservationIgnored var handoffTimeout: Duration = .seconds(1.5)
    @ObservationIgnored private var handoffDeadline: Task<Void, Never>?

    /// How far the drag has carried the list (Reduce Motion: the fade), 0 to 1: the highlight's
    /// way from the origin's item to the target's.
    var progress: CGFloat {
        reducesMotion ? fade : InboxSplitSwipe.progress(offset: offset, width: pageWidth)
    }

    /// The neighbour's page shows beside (or over) the list.
    var showsPreview: Bool { target != nil && phase != .idle && phase != .ignoring }

    /// The split the list is on its way to, settled on but not yet chosen; nil otherwise.
    var incoming: InboxSplitID? { phase == .sliding ? target : nil }

    /// How far the pill's names have moved from where the origin's name sits under the lens, `gap`
    /// being the distance from its centre to the target's (or, with no target, its width): with the
    /// list, so the target's name is under the lens as its page is where the list was.
    func stripShift(gap: CGFloat) -> CGFloat {
        InboxSplitSwipe.stripShift(offset: offset, fade: fade, reducesMotion: reducesMotion, direction: direction, width: pageWidth, gap: gap)
    }

    /// Where the neighbour's page sits: beside the list, on the side the drag goes towards.
    var previewOffset: CGFloat { reducesMotion ? 0 : offset + CGFloat(direction) * pageWidth }

    /// The neighbour's page's opacity: whole beside the list; fading in over it with Reduce Motion.
    var previewOpacity: CGFloat { reducesMotion ? fade : 1 }

    /// The finger has moved `translation` since the drag began on the pill showing `selected`;
    /// `neighbour` gives the split a step away (+1 next, -1 previous), nil past either end.
    func change(
        translation: CGSize, selected: InboxSplitID, reducesMotion: Bool,
        neighbour: (Int) -> InboxSplitID?
    ) {
        switch phase {
        case .ignoring, .sliding:
            return
        case .idle, .springingBack, .handingOff:
            // A new drag ends what's left of the last one at once.
            reset()
            guard InboxSplitSwipe.isHorizontal(translation) else {
                phase = .ignoring
                return
            }
            phase = .dragging
            origin = selected
            self.reducesMotion = reducesMotion
        case .dragging:
            break
        }
        let step = InboxSplitSwipe.direction(of: translation.width)
        if step != direction {
            direction = step
            target = step == 0 ? nil : neighbour(step)
        }
        offset = reducesMotion ? 0 : InboxSplitSwipe.listOffset(
            translation: translation.width, width: pageWidth, hasTarget: target != nil
        )
    }

    /// The finger let go after `translation`, its fling ending at `predicted`.
    func release(translation: CGSize, predicted: CGSize) -> Release {
        guard phase == .dragging else {
            if phase == .ignoring { phase = .idle }
            return .none
        }
        let step = reducesMotion
            ? InboxSplitSwipe.step(translation: translation.width, predicted: predicted.width, threshold: InboxSplitSwipe.pillThreshold)
            : InboxSplitSwipe.liveStep(
                translation: translation.width, predicted: predicted.width, width: pageWidth, flingDistance: InboxSplitSwipe.pillFlingDistance
            )
        guard step != 0, step == direction, let target else {
            if reducesMotion {
                reset()
                return .none
            }
            phase = .springingBack
            return .springBack
        }
        feedback &+= 1
        phase = .sliding
        return reducesMotion ? .fade(target) : .slide(target)
    }

    /// Animated: the list back where it rests.
    func springBack() { offset = 0 }

    func springBackFinished() {
        guard phase == .springingBack else { return }
        reset()
    }

    /// Animated: the list the rest of the way off, the neighbour's page where the list was.
    func slideHome() { offset = -CGFloat(direction) * pageWidth }

    /// Animated, with Reduce Motion: the neighbour's page over the list.
    func fadeIn() { fade = 1 }

    /// The split `id` is chosen: its page stays until the list shows its rows, or the timeout.
    func committed(_ id: InboxSplitID) {
        guard phase == .sliding, target == id else { return }
        phase = .handingOff
        handoffDeadline?.cancel()
        let timeout = handoffTimeout
        handoffDeadline = Task { [weak self] in
            try? await Task.sleep(for: timeout)
            guard !Task.isCancelled, let self, phase == .handingOff, target == id else { return }
            reset()
        }
    }

    /// The list now shows `split`'s rows (nil: it's still loading): the page over it goes.
    func listShows(_ split: InboxSplitID?) {
        guard phase == .handingOff, let split, split == target else { return }
        reset()
    }

    /// `target` was chosen with a tap, the menu or VoiceOver while the list showed `origin`, `step`
    /// places away (+1 the next, -1 the previous): the haptic plays, and a neighbour slides in as a
    /// drag's would. Any other split, or one chosen before the list's width is known, shows at once (`.none`).
    func start(to target: InboxSplitID, from origin: InboxSplitID, step: Int, reducesMotion: Bool) -> Release {
        reset()
        feedback &+= 1
        guard abs(step) == 1, target != origin, reducesMotion || pageWidth > 0 else { return .none }
        self.origin = origin
        self.target = target
        direction = step
        self.reducesMotion = reducesMotion
        phase = .sliding
        return reducesMotion ? .fade(target) : .slide(target)
    }

    /// The split changed another way (it was removed, the menu or VoiceOver chose one): a drag, or a
    /// slide to some other split, stops.
    func selectionChanged(to split: InboxSplitID) {
        switch phase {
        case .idle, .ignoring:
            return
        case .dragging, .springingBack:
            guard split != origin else { return }
        case .sliding:
            guard split != origin, split != target else { return }
        case .handingOff:
            guard split != target else { return }
        }
        reset()
    }

    func reset() {
        handoffDeadline?.cancel()
        handoffDeadline = nil
        phase = .idle
        origin = nil
        target = nil
        direction = 0
        offset = 0
        fade = 0
        reducesMotion = false
    }
}

extension InboxSplitSwipe {
    /// With Reduce Motion, how far the pill's drag must go, or be flung (its predicted end), to change the
    /// split on release: nothing follows the finger, so a short drag will do.
    static let pillThreshold: CGFloat = 40
}
