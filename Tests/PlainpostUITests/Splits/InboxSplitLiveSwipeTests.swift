import CoreGraphics
import Foundation
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// The iPhone split pill's live drag: the list follows the finger, the neighbour's page beside it,
/// and it settles past the middle or on a flick, rubber-banding at the ends. And the neighbours' rows
/// read ahead of the drag.
@MainActor
final class InboxSplitLiveSwipeTests: XCTestCase {
    private let updates = InboxSplitID("updates")
    private let width: CGFloat = 400

    // MARK: Math

    func testListFollowsTheFingerOneToOneAndRubberBandsAtTheEnds() {
        XCTAssertEqual(InboxSplitSwipe.listOffset(translation: -120, width: width, hasTarget: true), -120, "1:1")
        XCTAssertEqual(InboxSplitSwipe.listOffset(translation: -900, width: width, hasTarget: true), -width, "never past the neighbour's page")
        let banded = InboxSplitSwipe.listOffset(translation: 200, width: width, hasTarget: false)
        XCTAssertGreaterThan(banded, 0)
        XCTAssertLessThan(banded, 100, "an end resists: much less than the finger")
        XCTAssertLessThan(InboxSplitSwipe.rubberBand(10_000, dimension: width), width, "and never a whole page")
        XCTAssertEqual(InboxSplitSwipe.rubberBand(-200, dimension: width), -banded, accuracy: 0.001, "the same either way")
        XCTAssertLessThan(InboxSplitSwipe.rubberBand(400, dimension: width) - InboxSplitSwipe.rubberBand(300, dimension: width),
                          InboxSplitSwipe.rubberBand(100, dimension: width), "the further, the stiffer")
    }

    func testReleaseSettlesPastTheMiddleOrOnAFlick() {
        XCTAssertEqual(InboxSplitSwipe.liveStep(translation: -210, predicted: -230, width: width), 1, "past the middle: the next split")
        XCTAssertEqual(InboxSplitSwipe.liveStep(translation: 210, predicted: 230, width: width), -1, "past the middle the other way: the previous")
        XCTAssertEqual(InboxSplitSwipe.liveStep(translation: -150, predicted: -160, width: width), 0, "short of the middle: springs back")
        XCTAssertEqual(InboxSplitSwipe.liveStep(translation: -40, predicted: -200, width: width), 1, "a flick goes from anywhere")
        XCTAssertEqual(InboxSplitSwipe.liveStep(translation: -40, predicted: -160, width: width, flingDistance: InboxSplitSwipe.pillFlingDistance), 0,
                       "the pill's drift isn't a flick")
        XCTAssertEqual(InboxSplitSwipe.liveStep(translation: -250, predicted: -100, width: width), 0, "a flick back cancels past the middle")
        XCTAssertEqual(InboxSplitSwipe.liveStep(translation: -40, predicted: 200, width: width), 0, "a fling the other way never jumps two")
        XCTAssertEqual(InboxSplitSwipe.liveStep(translation: 0, predicted: -300, width: width), 0)
    }

    func testDirectionAxisAndProgress() {
        XCTAssertEqual(InboxSplitSwipe.direction(of: -1), 1, "finger left: the next")
        XCTAssertEqual(InboxSplitSwipe.direction(of: 1), -1)
        XCTAssertTrue(InboxSplitSwipe.isHorizontal(CGSize(width: 20, height: 10)))
        XCTAssertFalse(InboxSplitSwipe.isHorizontal(CGSize(width: 10, height: 20)), "mostly vertical")
        XCTAssertEqual(InboxSplitSwipe.progress(offset: -100, width: width), 0.25)
        XCTAssertEqual(InboxSplitSwipe.progress(offset: 900, width: width), 1)
        XCTAssertEqual(InboxSplitSwipe.progress(offset: 50, width: 0), 0)
    }

    func testLensTakesTheWidthOfTheNameUnderIt() {
        let spans: [ClosedRange<CGFloat>] = [0...100, 100...160, 160...300]
        XCTAssertEqual(InboxSplitSwipe.lensWidth(at: 50, spans: spans), 100, "a name's centre under it: that name's width")
        XCTAssertEqual(InboxSplitSwipe.lensWidth(at: 130, spans: spans), 60)
        XCTAssertEqual(InboxSplitSwipe.lensWidth(at: 90, spans: spans), 80, "halfway between two centres: between their widths")
        XCTAssertEqual(InboxSplitSwipe.lensWidth(at: -40, spans: spans), 100, "past the first: the first's")
        XCTAssertEqual(InboxSplitSwipe.lensWidth(at: 900, spans: spans), 140, "past the last: the last's")
        XCTAssertEqual(InboxSplitSwipe.lensWidth(at: 10, spans: []), 0)
    }

    func testTheNameNearestTheLensIsLitAsAWhole() {
        let spans: [ClosedRange<CGFloat>] = [0...100, 100...160, 160...300]
        XCTAssertEqual(InboxSplitSwipe.lit(at: 50, spans: spans), [1, 0, 0], "a name under the lens: it alone")
        let halfway = InboxSplitSwipe.lit(at: 90, spans: spans)
        XCTAssertEqual(halfway[0], 0.5, accuracy: 0.001, "halfway: both half lit")
        XCTAssertEqual(halfway[1], 0.5, accuracy: 0.001)
        let near = InboxSplitSwipe.lit(at: 62, spans: spans)
        XCTAssertEqual(near[0], 1, accuracy: 0.001, "a fifth of the way off: still whole")
        XCTAssertEqual(near[1], 0, accuracy: 0.001)
        let quick = InboxSplitSwipe.lit(at: 75, spans: spans)
        XCTAssertGreaterThan(quick[0], 0.75, "eased, not a straight line: past a quarter it still holds most of it")
        XCTAssertEqual(quick[0] + quick[1], 1, accuracy: 0.001, "the light passes from one to the other")
        XCTAssertEqual(InboxSplitSwipe.lit(at: -20, spans: spans), [1, 0, 0], "past the first, rubber-banding: it keeps its light")
    }

    func testNamesAndListArriveTogether() {
        // The next name's centre is 80 pt over; the list's page is 400 wide.
        XCTAssertEqual(InboxSplitSwipe.pageTranslation(-40, gap: 300, width: width), -40 * 4 / 3, accuracy: 0.001,
                       "a wide gap: the list keeps pace with the names")
        XCTAssertEqual(InboxSplitSwipe.pageTranslation(-40, gap: 80, width: width), -80,
                       "a narrow gap: geared down, so a short swipe stays short of half the page")
        XCTAssertEqual(InboxSplitSwipe.pageTranslation(-40, gap: 0, width: width), -40, "nothing measured: 1:1")
        XCTAssertEqual(InboxSplitSwipe.stripShift(offset: -200, fade: 0, reducesMotion: false, direction: 1, width: width, gap: 80), 40,
                       "the names move back as far as the finger moved them")
        XCTAssertEqual(InboxSplitSwipe.stripShift(offset: 0, fade: 0.5, reducesMotion: true, direction: -1, width: width, gap: 80), -40,
                       "Reduce Motion: with the fade")
        XCTAssertEqual(InboxSplitSwipe.stripShift(offset: -200, fade: 0, reducesMotion: false, direction: 1, width: 0, gap: 80), 0)
    }

    // MARK: The drag

    private func makeSwipe() -> InboxSplitLiveSwipe {
        let swipe = InboxSplitLiveSwipe()
        swipe.pageWidth = width
        return swipe
    }

    /// Important · All · Updates.
    private func neighbour(of split: InboxSplitID) -> (Int) -> InboxSplitID? {
        { step in InboxSplitSwipe.neighbour(of: split, step: step, in: [.important, .all, self.updates]) }
    }

    private func drag(_ swipe: InboxSplitLiveSwipe, _ dx: CGFloat, dy: CGFloat = 0, from split: InboxSplitID = .all, reducesMotion: Bool = false) {
        swipe.change(translation: CGSize(width: dx, height: dy), selected: split, reducesMotion: reducesMotion, neighbour: neighbour(of: split))
    }

    func testDragShowsTheNeighbourOnTheSideItGoesTowards() {
        let swipe = makeSwipe()
        drag(swipe, -80)
        XCTAssertEqual(swipe.phase, .dragging)
        XCTAssertEqual(swipe.origin, .all)
        XCTAssertEqual(swipe.target, updates, "finger left: the next split")
        XCTAssertEqual(swipe.offset, -80)
        XCTAssertEqual(swipe.previewOffset, 320, "its page on the right, beside the list")
        XCTAssertEqual(swipe.progress, 0.2)
        XCTAssertTrue(swipe.showsPreview)
        drag(swipe, 60)
        XCTAssertEqual(swipe.target, .important, "back past the start: the previous split")
        XCTAssertEqual(swipe.previewOffset, -340, "its page on the left")
    }

    func testDragPastTheEndRubberBandsWithNoPage() {
        let swipe = makeSwipe()
        drag(swipe, 200, from: .important)
        XCTAssertNil(swipe.target, "nothing before Important")
        XCTAssertFalse(swipe.showsPreview)
        XCTAssertGreaterThan(swipe.offset, 0)
        XCTAssertLessThan(swipe.offset, 100)
        XCTAssertEqual(swipe.release(translation: CGSize(width: 300, height: 0), predicted: CGSize(width: 600, height: 0)), .springBack,
                       "no split there: back")
    }

    func testMostlyVerticalDragDoesNothing() {
        let swipe = makeSwipe()
        drag(swipe, -10, dy: 30)
        XCTAssertEqual(swipe.phase, .ignoring)
        drag(swipe, -300, dy: 30)
        XCTAssertEqual(swipe.offset, 0, "however it wanders after")
        XCTAssertNil(swipe.target)
        XCTAssertEqual(swipe.release(translation: CGSize(width: -300, height: 30), predicted: CGSize(width: -600, height: 30)), .none)
        XCTAssertEqual(swipe.phase, .idle)
        XCTAssertEqual(swipe.feedback, 0)
    }

    func testCommitSlidesHomeThenHandsOffWhenTheListShowsTheSplit() {
        let swipe = makeSwipe()
        drag(swipe, -250)
        XCTAssertEqual(swipe.release(translation: CGSize(width: -250, height: 0), predicted: CGSize(width: -260, height: 0)), .slide(updates))
        XCTAssertEqual(swipe.feedback, 1, "the haptic on release, once")
        XCTAssertEqual(swipe.phase, .sliding)
        swipe.slideHome()
        XCTAssertEqual(swipe.offset, -width, "the list all the way off")
        XCTAssertEqual(swipe.previewOffset, 0, "the page where the list was")
        swipe.committed(updates)
        XCTAssertEqual(swipe.phase, .handingOff)
        XCTAssertTrue(swipe.showsPreview, "the page stays until the list has the split's rows")
        swipe.selectionChanged(to: updates)
        XCTAssertEqual(swipe.phase, .handingOff, "choosing the split itself doesn't end it")
        swipe.listShows(nil)
        swipe.listShows(.all)
        XCTAssertEqual(swipe.phase, .handingOff, "still reading, or the old split's rows")
        swipe.listShows(updates)
        XCTAssertEqual(swipe.phase, .idle)
        XCTAssertEqual(swipe.offset, 0)
        XCTAssertFalse(swipe.showsPreview)
        XCTAssertEqual(swipe.feedback, 1)
    }

    func testHandOffEndsAtTheTimeoutWithoutTheRows() async throws {
        let swipe = makeSwipe()
        swipe.handoffTimeout = .milliseconds(20)
        drag(swipe, -250)
        _ = swipe.release(translation: CGSize(width: -250, height: 0), predicted: CGSize(width: -250, height: 0))
        swipe.committed(updates)
        for _ in 0..<100 where swipe.phase != .idle { try await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(swipe.phase, .idle)
    }

    func testCancelSpringsBackAndANewDragEndsWhatsLeft() {
        let swipe = makeSwipe()
        drag(swipe, -100)
        XCTAssertEqual(swipe.release(translation: CGSize(width: -100, height: 0), predicted: CGSize(width: -120, height: 0)), .springBack)
        XCTAssertEqual(swipe.feedback, 0, "no haptic for a cancel")
        swipe.springBack()
        XCTAssertEqual(swipe.offset, 0)
        drag(swipe, 30, from: .all)
        XCTAssertEqual(swipe.phase, .dragging, "a drag during the spring starts afresh")
        XCTAssertEqual(swipe.target, .important)
        swipe.springBackFinished()
        XCTAssertEqual(swipe.phase, .dragging, "the old spring's end doesn't stop the new drag")
    }

    func testAnotherChoiceDuringTheDragStopsIt() {
        let swipe = makeSwipe()
        drag(swipe, -100)
        swipe.selectionChanged(to: .important)
        XCTAssertEqual(swipe.phase, .idle)
        XCTAssertEqual(swipe.offset, 0)
    }

    func testReduceMotionSwitchesOnReleaseWithAFade() {
        let swipe = makeSwipe()
        drag(swipe, -50, reducesMotion: true)
        XCTAssertEqual(swipe.offset, 0, "nothing slides")
        XCTAssertEqual(swipe.previewOffset, 0)
        XCTAssertEqual(swipe.previewOpacity, 0)
        XCTAssertEqual(swipe.release(translation: CGSize(width: -50, height: 0), predicted: CGSize(width: -60, height: 0)), .fade(updates),
                       "a short drag will do, as before")
        swipe.fadeIn()
        XCTAssertEqual(swipe.previewOpacity, 1)
        XCTAssertEqual(swipe.progress, 1, "the lens follows the fade")
        swipe.committed(updates)
        swipe.listShows(updates)
        XCTAssertEqual(swipe.phase, .idle)

        drag(swipe, -20, reducesMotion: true)
        XCTAssertEqual(swipe.release(translation: CGSize(width: -20, height: 0), predicted: CGSize(width: -30, height: 0)), .none)
        XCTAssertEqual(swipe.phase, .idle, "too short: nothing to undo")
    }

    // MARK: A tap

    func testTappingTheNextNameSlidesTheListAsADragWould() {
        let swipe = makeSwipe()
        XCTAssertEqual(swipe.start(to: updates, from: .all, step: 1, reducesMotion: false), .slide(updates))
        XCTAssertEqual(swipe.feedback, 1, "the haptic as the choice lands")
        XCTAssertEqual(swipe.incoming, updates, "the pill shows it chosen while the list goes")
        XCTAssertEqual(swipe.previewOffset, width, "its page beside the list, on the right")
        swipe.slideHome()
        XCTAssertEqual(swipe.offset, -width)
        XCTAssertEqual(swipe.stripShift(gap: 80), 80, "its name has come to the lens with the page")
        swipe.committed(updates)
        XCTAssertNil(swipe.incoming)
        swipe.listShows(updates)
        XCTAssertEqual(swipe.phase, .idle)
    }

    func testTappingAFarNameOrBeforeTheListIsMeasuredShowsAtOnce() {
        let swipe = makeSwipe()
        XCTAssertEqual(swipe.start(to: updates, from: .important, step: 2, reducesMotion: false), .none, "two places away: no page read for it")
        XCTAssertEqual(swipe.phase, .idle)
        XCTAssertEqual(swipe.feedback, 1, "still the haptic")
        XCTAssertEqual(InboxSplitLiveSwipe().start(to: updates, from: .all, step: 1, reducesMotion: false), .none)
        XCTAssertEqual(swipe.start(to: .important, from: .all, step: -1, reducesMotion: true), .fade(.important))
    }

    func testAnotherChoiceDuringATapsSlideStopsIt() {
        let swipe = makeSwipe()
        _ = swipe.start(to: updates, from: .all, step: 1, reducesMotion: false)
        swipe.selectionChanged(to: .all)
        XCTAssertEqual(swipe.phase, .sliding, "the list still on the split it leaves")
        swipe.selectionChanged(to: .important)
        XCTAssertEqual(swipe.phase, .idle, "another split chosen some other way")
        XCTAssertEqual(swipe.offset, 0)
    }

    // MARK: Neighbours' rows

    private func row(_ id: String, unread: Bool = true) -> MessageRowModel {
        MessageRowModel(id: id, sender: "s@example.com", subject: id, preview: "", category: .personal, categoryLabel: "Personal",
                        isUnread: unread, isPinned: false, dateLabel: "", actions: [])
    }

    private let tabs = [
        InboxSplitTab(id: .important, title: "Important", unreadCount: 3),
        InboxSplitTab(id: .all, title: "All", unreadCount: 5),
        InboxSplitTab(id: InboxSplitID("updates"), title: "Updates", unreadCount: 2),
    ]

    private func waitUntil(_ condition: () -> Bool) async throws {
        for _ in 0..<200 where !condition() { try await Task.sleep(for: .milliseconds(5)) }
    }

    func testNeighboursRowsLoadAheadOfTheDrag() async throws {
        let previews = InboxSplitPreviews()
        var reads: [InboxSplitID] = []
        let key = InboxSplitPreviews.Key(shown: .all, tabs: tabs, account: nil, revision: [0])
        XCTAssertEqual(key.neighbours, [.important, updates], "the previous and the next")
        XCTAssertEqual(previews.page(.important), .loading, "a plain placeholder until read")
        previews.refresh(key) { split in
            reads.append(split)
            return split == .important ? [self.row("a")] : []
        }
        try await waitUntil { previews.page(updates) != .loading }
        XCTAssertEqual(previews.page(.important), .rows([row("a")]))
        XCTAssertEqual(previews.page(updates), .rows([]), "an empty split: the list's empty state")
        previews.refresh(key) { _ in XCTFail("the same key reads nothing"); return [] }
        XCTAssertEqual(reads.count, 2)

        let ends = InboxSplitPreviews.Key(shown: .important, tabs: tabs, account: nil, revision: [0])
        XCTAssertEqual(ends.neighbours, [.all], "Important has only a next")
    }

    func testAStaleReadNeverLandsAndAnotherAccountDropsTheRows() async throws {
        let previews = InboxSplitPreviews()
        previews.settleDelay = .zero
        let first = InboxSplitPreviews.Key(shown: .all, tabs: tabs, account: AccountID("a"), revision: [0])
        previews.refresh(first) { _ in [self.row("old")] }
        try await waitUntil { previews.page(updates) != .loading }

        // A slow read for a change in the mail, overtaken by another before it lands.
        let gate = AsyncGate()
        let changed = InboxSplitPreviews.Key(shown: .all, tabs: tabs, account: AccountID("a"), revision: [1])
        previews.refresh(changed) { _ in await gate.wait(); return [self.row("stale")] }
        XCTAssertEqual(previews.page(updates), .rows([row("old")]), "the rows shown stay until fresh ones land")
        let newer = InboxSplitPreviews.Key(shown: .all, tabs: tabs, account: AccountID("a"), revision: [2])
        previews.refresh(newer) { _ in [self.row("new")] }
        try await waitUntil { previews.page(updates) == .rows([row("new")]) }
        await gate.open()
        try await Task.sleep(for: .milliseconds(30))
        XCTAssertEqual(previews.page(updates), .rows([row("new")]), "the overtaken read never lands")

        let otherAccount = InboxSplitPreviews.Key(shown: .all, tabs: tabs, account: AccountID("b"), revision: [2])
        previews.refresh(otherAccount) { _ in await gate.wait(); return [] }
        XCTAssertEqual(previews.page(updates), .loading, "another account's rows never show")
        previews.clear()
        XCTAssertTrue(previews.pages.isEmpty)
    }

    func testTheSplitJustChosenKeepsItsPage() async throws {
        let previews = InboxSplitPreviews()
        previews.settleDelay = .zero
        previews.refresh(InboxSplitPreviews.Key(shown: .all, tabs: tabs, account: nil, revision: [0])) { _ in [self.row("u")] }
        try await waitUntil { previews.page(updates) != .loading }
        // The drag lands on Updates: its page stays for the list to show until Updates' own rows are in.
        let gate = AsyncGate()
        previews.refresh(InboxSplitPreviews.Key(shown: updates, tabs: tabs, account: nil, revision: [0])) { _ in
            await gate.wait(); return []
        }
        XCTAssertEqual(previews.page(updates), .rows([row("u")]))
        XCTAssertEqual(previews.page(.important), .loading, "no longer beside the list")
        await gate.open()
    }

    func testTheListShowsTheChosenSplitsPageUntilItsOwnRowsAreIn() {
        let old = [row("old")], page = [row("new")]
        func shown(_ listShows: InboxSplitID?, _ page: InboxSplitPreviews.Page?, isLoaded: Bool = true) -> InboxSplitPreviews.ShownList {
            InboxSplitPreviews.listShowing(old, isLoaded: isLoaded, listShows: listShows, selected: updates, page: page)
        }
        XCTAssertEqual(shown(updates, .rows(page)), .init(rows: old, isLoaded: true), "its own rows once they're in")
        XCTAssertEqual(shown(.all, .rows(page)), .init(rows: page, isLoaded: true), "not the last split's rows")
        XCTAssertEqual(shown(nil, .rows([])), .init(rows: [], isLoaded: true), "an empty split: its empty state")
        XCTAssertEqual(shown(.all, nil), .init(rows: [], isLoaded: false), "no page read: placeholders, never the last split's rows")
        XCTAssertEqual(shown(.all, .loading), .init(rows: [], isLoaded: false))
        XCTAssertEqual(
            InboxSplitPreviews.listShowing(old, isLoaded: false, listShows: nil, selected: nil, page: nil),
            .init(rows: old, isLoaded: false), "no splits: the list as it is"
        )
    }

    func testPreviewRowsAreTheOnesTheListWouldShow() {
        let rows = [row("gone"), row("read", unread: true), row("kept", unread: false)]
        let overlays = [
            "gone": OptimisticMailboxOverlay(rowID: "gone", action: .delete),
            "read": OptimisticMailboxOverlay(rowID: "read", action: .markRead),
        ]
        let shown = InboxSplitPreviews.visible(rows, hiding: overlays, unreadOnly: false)
        XCTAssertEqual(shown.map(\.id), ["read", "kept"], "an action in flight takes its row out")
        XCTAssertEqual(shown.first?.isUnread, false, "and its read change shows")
        XCTAssertEqual(InboxSplitPreviews.visible(rows, hiding: [:], unreadOnly: true).map(\.id), ["gone", "read"], "Unread Only")
    }
}

/// Holds a read until the test lets it go.
private actor AsyncGate {
    private var isOpen = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    func wait() async {
        guard !isOpen else { return }
        await withCheckedContinuation { waiters.append($0) }
    }

    func open() {
        isOpen = true
        waiters.forEach { $0.resume() }
        waiters = []
    }
}
