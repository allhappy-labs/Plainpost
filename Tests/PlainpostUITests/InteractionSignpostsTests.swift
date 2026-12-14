import XCTest
@testable import PlainpostUI

/// The §7.1 interaction signposts (client-runtime design; #36): an interval waiting for its result ends after the
/// main run loop commits the frame that shows it, not when the model changes. Shared by both apps.
@MainActor
final class InteractionSignpostsTests: XCTestCase {
    private var ended: [(InteractionSignposts.Interaction, Double, String)] = []

    override func setUp() async throws {
        // Another test's intervals (an open, an archive) are forgotten, and any commit they were waiting for passes.
        InteractionSignposts.resetForTesting()
        try await Task.sleep(for: .milliseconds(20))
        ended = []
        InteractionSignposts.finished = { [unowned self] in ended.append(($0, $1, $2)) }
    }

    override func tearDown() async throws {
        InteractionSignposts.finished = nil
    }

    private func waitForEnds(_ count: Int) async throws {
        let deadline = ContinuousClock.now + .seconds(10)
        while ended.count < count, ContinuousClock.now < deadline { try await Task.sleep(for: .milliseconds(5)) }
        XCTAssertEqual(ended.count, count)
    }

    func testAnIntervalEndsAfterTheCommitThatShowsItsResult() async throws {
        let shown = InboxViewModel.preview()
        let messageID = try XCTUnwrap(shown.selectedThread.messages.first?.id)
        let loading = InboxViewModel.loading(requiresAccountSetup: false)
        InteractionSignposts.modelPublished(loading) { loading }

        InteractionSignposts.begin(.conversationOpen) { $0.selectedThread.messages.contains { $0.id == messageID } }
        InteractionSignposts.modelPublished(loading) { loading }
        try await Task.sleep(for: .milliseconds(50))
        XCTAssertTrue(ended.isEmpty, "the conversation isn't shown yet")

        InteractionSignposts.modelPublished(shown) { shown }
        XCTAssertTrue(ended.isEmpty, "it ends after the commit, not at the publish")
        try await waitForEnds(1)
        XCTAssertEqual(ended.first?.0, .conversationOpen)
        XCTAssertEqual(ended.first?.2, "shown")
        XCTAssertGreaterThanOrEqual(ended.first?.1 ?? -1, 50)
    }

    func testAResultAlreadyShownEndsAtTheNextCommit() async throws {
        let shown = InboxViewModel.preview()
        let messageID = try XCTUnwrap(shown.selectedThread.messages.first?.id)
        InteractionSignposts.modelPublished(shown) { shown }

        InteractionSignposts.begin(.conversationOpen) { $0.selectedThread.messages.contains { $0.id == messageID } }
        try await waitForEnds(1)
        XCTAssertEqual(ended.first?.2, "shown")
    }

    func testACancelledIntervalEndsAtOnceAndIsNotAMeasurement() {
        let token = InteractionSignposts.begin(.actionFeedback, "action=archive")
        InteractionSignposts.cancel(token, "nothing-waiting")
        XCTAssertEqual(ended.map(\.2), ["nothing-waiting"])
        InteractionSignposts.endAfterCommit(token)
        InteractionSignposts.cancel(token)
        XCTAssertEqual(ended.count, 1, "an ended interval ends once")
    }

    func testLoadMoreSignpostsThePageItShows() async throws {
        let base = InboxViewModel.preview()
        let first = InboxViewModel(
            chrome: base.chrome, sidebarItems: [], classicRows: base.classicRows, selectedThread: base.selectedThread,
            aiIndexStatus: base.aiIndexStatus, hasMoreRows: true
        )
        let store = InboxViewModelSnapshotStore(initialModel: first, provider: { _ in first }, loadMoreProvider: { _ in base })
        await store.loadMore(selectedMessageID: nil)
        try await waitForEnds(1)
        XCTAssertEqual(ended.first?.0, .loadMorePage)
        XCTAssertEqual(ended.first?.2, "shown")
    }
}
