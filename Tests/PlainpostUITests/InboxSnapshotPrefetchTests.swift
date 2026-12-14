import XCTest
@testable import PlainpostUI

/// The session starts its first mailbox read as it is made (`prefetch`), so the list's rows
/// are read while its first frame draws. The first refresh adopts that read only if the
/// selection and the mail's state are the same as when it started.
@MainActor
final class InboxSnapshotPrefetchTests: XCTestCase {
    private var reads: [String?] = []
    /// The revision the mail is at: what a read started now returns.
    private var current: UInt64 = 1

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

    private func makeStore() -> InboxViewModelSnapshotStore {
        InboxViewModelSnapshotStore(
            initialModel: model(0),
            provider: { [unowned self] selection in
                reads.append(selection)
                return model(current)
            }
        )
    }

    /// Prefetches and lets the read land; then the mail moves on to revision 2.
    private func prefetch(_ store: InboxViewModelSnapshotStore, selectedMessageID: String?, mailState: String) async throws {
        store.prefetch(selectedMessageID: selectedMessageID, mailState: AnyHashable(mailState))
        for _ in 0..<200 where reads.isEmpty { try await Task.sleep(for: .milliseconds(5)) }
        XCTAssertEqual(reads.count, 1, "the prefetch read")
        current = 2
    }

    func testTheFirstRefreshFromTheSameStateAdoptsThePrefetchedRead() async throws {
        let store = makeStore()
        try await prefetch(store, selectedMessageID: "msg", mailState: "1|1|0|0")

        await store.refresh(selectedMessageID: "msg", mailState: AnyHashable("1|1|0|0"))

        XCTAssertEqual(reads, ["msg"], "the mailbox was read once")
        XCTAssertEqual(store.model.contentRevision, 1)
        XCTAssertTrue(store.hasRefreshed)
    }

    func testARefreshFromAnotherMailStateReadsAgain() async throws {
        let store = makeStore()
        try await prefetch(store, selectedMessageID: nil, mailState: "1|1|0|0")

        await store.refresh(selectedMessageID: nil, mailState: AnyHashable("2|1|0|0"))

        XCTAssertEqual(reads.count, 2)
        XCTAssertEqual(store.model.contentRevision, 2, "the fresh read is shown, not the prefetched one")
    }

    func testARefreshForAnotherSelectionReadsAgain() async throws {
        let store = makeStore()
        try await prefetch(store, selectedMessageID: nil, mailState: "1|1|0|0")

        await store.refresh(selectedMessageID: "msg", mailState: AnyHashable("1|1|0|0"))

        XCTAssertEqual(reads, [nil, "msg"])
        XCTAssertEqual(store.model.contentRevision, 2)
    }

    /// Only the first refresh may adopt it: a later one always reads the mail as it is then.
    func testOnlyTheFirstRefreshAdoptsThePrefetchedRead() async throws {
        let store = makeStore()
        try await prefetch(store, selectedMessageID: nil, mailState: "1|1|0|0")
        await store.refresh(selectedMessageID: nil, mailState: AnyHashable("1|1|0|0"))
        XCTAssertEqual(store.model.contentRevision, 1)

        await store.refresh(selectedMessageID: nil, mailState: AnyHashable("1|1|0|0"))

        XCTAssertEqual(reads.count, 2)
        XCTAssertEqual(store.model.contentRevision, 2)
    }

    func testAStoreThatHasAlreadyRefreshedDoesNotPrefetch() async {
        let store = makeStore()
        await store.refresh(selectedMessageID: nil)
        store.prefetch(selectedMessageID: nil, mailState: AnyHashable("1|1|0|0"))
        try? await Task.sleep(for: .milliseconds(50))

        XCTAssertEqual(reads.count, 1, "no second read started")
    }
}
