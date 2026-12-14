import Combine
import XCTest
@testable import PlainpostUI

/// While the mail list scrolls, background mailbox reads wait: each one would rebuild the whole
/// list mid-scroll, and a sync can land five a second.
@MainActor
final class InboxSnapshotScrollHoldTests: XCTestCase {
    private var revision: UInt64 = 0
    private var publishes = 0
    private var subscription: AnyCancellable?

    private func model(_ revision: UInt64) -> InboxViewModel {
        let base = InboxViewModel.preview()
        return InboxViewModel(
            chrome: .default,
            sidebarItems: [],
            classicRows: [],
            selectedThread: base.selectedThread,
            aiIndexStatus: base.aiIndexStatus,
            mailboxRevision: revision
        )
    }

    /// A store that has shown its first read, which never waits: a fresh list must not sit empty.
    private func makeStore() async -> InboxViewModelSnapshotStore {
        let store = InboxViewModelSnapshotStore(
            initialModel: model(0),
            provider: { [unowned self] _ in
                revision += 1
                return model(revision)
            }
        )
        await store.refresh(selectedMessageID: nil)
        revision = 0
        subscription = store.$model.dropFirst().sink { [unowned self] _ in publishes += 1 }
        return store
    }

    func testBackgroundReadsWaitWhileTheListScrollsAndTheNewestShowsWhenItStops() async {
        let store = await makeStore()
        store.setListScrolling(true)

        for _ in 0..<5 {
            await store.refresh(selectedMessageID: nil, holdsWhileListScrolls: true)
        }

        XCTAssertEqual(publishes, 0)
        XCTAssertEqual(store.completedRefreshes, 1)

        store.setListScrolling(false)

        XCTAssertEqual(publishes, 1)
        XCTAssertEqual(store.model.contentRevision, 5)
        XCTAssertEqual(store.completedRefreshes, 2)
    }

    func testAReadTheUserAskedForShowsAtOnceAndDropsTheHeldOne() async {
        let store = await makeStore()
        store.setListScrolling(true)
        await store.refresh(selectedMessageID: nil, holdsWhileListScrolls: true)

        await store.refresh(selectedMessageID: "msg")

        XCTAssertEqual(publishes, 1)
        XCTAssertEqual(store.model.contentRevision, 2)
        store.setListScrolling(false)
        XCTAssertEqual(publishes, 1)
        XCTAssertEqual(store.model.contentRevision, 2)
    }

    func testAHeldReadThatCanNoLongerPublishIsDropped() async {
        let store = await makeStore()
        var current = true
        store.setListScrolling(true)
        await store.refresh(selectedMessageID: nil, canPublish: { current }, holdsWhileListScrolls: true)

        current = false
        store.setListScrolling(false)

        XCTAssertEqual(publishes, 0)
    }

    func testAHeldReadShowsAfterTheLongestHoldEvenIfScrollingNeverStops() async throws {
        let store = await makeStore()
        store.maximumScrollHold = .milliseconds(50)
        store.setListScrolling(true)
        await store.refresh(selectedMessageID: nil, holdsWhileListScrolls: true)
        XCTAssertEqual(publishes, 0)

        try await Task.sleep(for: .milliseconds(300))

        XCTAssertEqual(publishes, 1)
        XCTAssertEqual(store.model.contentRevision, 1)
    }

    /// `afterNextRefresh` waits for a read that started after it was asked: one already in
    /// flight may have read the mail from before the change.
    func testAfterNextRefreshWaitsForAReadThatStartedLater() async {
        var release: CheckedContinuation<Void, Never>?
        var gated = true
        let store = InboxViewModelSnapshotStore(
            initialModel: model(0),
            provider: { [unowned self] _ in
                if gated { await withCheckedContinuation { release = $0 } }
                return model(1)
            }
        )
        let inFlight = Task { await store.refresh(selectedMessageID: nil) }
        while release == nil { await Task.yield() }
        var ran = 0
        store.afterNextRefresh { ran += 1 }

        release?.resume()
        await inFlight.value
        XCTAssertEqual(ran, 0, "the read in flight started before")

        gated = false
        await store.refresh(selectedMessageID: nil)
        XCTAssertEqual(ran, 1)
        await store.refresh(selectedMessageID: nil)
        XCTAssertEqual(ran, 1, "once")
    }

    /// A held read counts once it shows.
    func testAfterNextRefreshRunsWhenAHeldReadShows() async {
        let store = await makeStore()
        var ran = 0
        store.afterNextRefresh { ran += 1 }
        store.setListScrolling(true)
        await store.refresh(selectedMessageID: nil, holdsWhileListScrolls: true)
        XCTAssertEqual(ran, 0)
        store.setListScrolling(false)
        XCTAssertEqual(ran, 1)
    }

    func testReadsShowAtOnceWhenTheListIsStill() async {
        let store = await makeStore()

        await store.refresh(selectedMessageID: nil, holdsWhileListScrolls: true)

        XCTAssertEqual(publishes, 1)
        XCTAssertEqual(store.model.contentRevision, 1)
    }

    func testAFreshListShowsItsFirstReadEvenWhileScrolling() async {
        let store = InboxViewModelSnapshotStore(
            initialModel: model(0),
            provider: { [unowned self] _ in self.model(7) }
        )
        store.setListScrolling(true)

        await store.refresh(selectedMessageID: nil, holdsWhileListScrolls: true)

        XCTAssertEqual(store.model.contentRevision, 7)
    }
}
