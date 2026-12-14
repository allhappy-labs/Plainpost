import Foundation
import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI
import PlainpostRuntimeTestSupport
import XCTest
import PlainpostNodeSeeding

/// "Badge doesn't update after I read mail or delete what was unread": only a Sync Node
/// push ever set the iPhone's badge. The app now keeps it at its own inbox unread count.
///
/// "Badge and in-app counts are out of sync" (376 on the icon, 35 on the All tab): the badge
/// counted a windowed Sync Node account's server total while the list ended at the window. Lists
/// now scroll to all of the mail (scroll past the window), so the badge counts what the Inbox
/// lists: unread conversations, a windowed Sync Node account's being the Node's (decision 5).
@MainActor
final class AppIconBadgeControllerTests: XCTestCase {
    private let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
    private static let nodeID = "00112233-4455-6677-8899-aabbccddeeff"
    private static let logicalMailboxID = String(repeating: "A", count: 43)

    func testTheCountIsEveryInboxsUnreadConversationsWithTheNodesForAWindowedAccount() throws {
        let (fixture, store) = try windowedFixture()
        // first: 2 unread conversations, second: 1, the Node account: the Node's 30 unread
        // conversations (40 messages), not the 1 it holds here.
        XCTAssertEqual(try AppIconBadgeController.inboxUnreadCount(in: store), 33)
        // The Mailboxes list's Inbox shows the same: the badge is its sum.
        let directory = try CoreInboxProjectionSource(store: store, scope: .deviceDirect).mailboxDirectory()
        let node = try XCTUnwrap(fixture.node)
        XCTAssertEqual(directory.first { $0.id == node.id }?.folders.first { $0.role == .inbox }?.unread, 30)
        XCTAssertEqual(MailboxDirectoryModel.inboxUnreadCount(in: directory), 33)
        // The Node's part of it: what a push from that Node badges (NotificationBadgeLedger).
        XCTAssertEqual(try AppIconBadgeController.inboxBadge(in: store), InboxBadgeCount(total: 33, nodeParts: [Self.nodeID: 30]))
    }

    func testANodeWithoutConversationCountsLeavesTheInboxAtTheDevicesCount() throws {
        let (fixture, store) = try windowedFixture(conversations: nil)
        // An older Node counts only messages: the Inbox can't show its 40 as conversations, so the
        // Node account counts the 1 conversation it holds here.
        XCTAssertEqual(try AppIconBadgeController.inboxUnreadCount(in: store), 4)
        // Its pushes badge messages: no part, so each adds one.
        XCTAssertEqual(try AppIconBadgeController.inboxBadge(in: store), InboxBadgeCount(total: 4))
        _ = fixture
    }

    func testTheCountMatchesTheAllTab() throws {
        let (fixture, store) = try windowedFixture()
        let source = CoreInboxProjectionSource(store: store, scope: .deviceDirect)
        XCTAssertEqual(
            try AppIconBadgeController.inboxUnreadCount(in: store),
            try source.mailboxUnreadConversationCounts(query: "").total
        )
        _ = fixture
    }

    func testReadingAMessageLowersTheBadge() async throws {
        let (fixture, store) = try windowedFixture()
        let badge = RecordingBadge()
        let controller = badge.controller(store: store)
        await controller.refresh()
        XCTAssertEqual(badge.set, [33])

        // A Sync Node message read here (the optimistic local write, before the Node confirms).
        _ = try store.markSeen(MessageID("msg_node_1"), seen: true, actor: actor, schedulesDirectFlag: false)
        await controller.refresh()
        _ = try store.markSeen(MessageID("msg_first_1"), seen: true, actor: actor)
        await controller.refresh()

        XCTAssertEqual(badge.set, [33, 32, 31])
        _ = fixture
    }

    func testDeletingOrArchivingUnreadInboxMailLowersTheBadge() async throws {
        let (fixture, store) = try windowedFixture()
        let badge = RecordingBadge()
        let controller = badge.controller(store: store)
        await controller.refresh()

        _ = try store.moveMessage(MessageID("msg_first_1"), toMailboxPath: "Archive", actor: actor)
        await controller.refresh()
        _ = try store.moveMessage(MessageID("msg_second_1"), toMailboxPath: "Trash", actor: actor)
        await controller.refresh()

        XCTAssertEqual(badge.set, [33, 32, 31])
        _ = fixture
    }

    func testAnUnchangedCountSetsNothingUnlessForced() async throws {
        let (fixture, store) = try windowedFixture()
        let badge = RecordingBadge()
        let controller = badge.controller(store: store)
        await controller.refresh()
        await controller.refresh()
        XCTAssertEqual(badge.set, [33])

        // Foreground and background: a push may have set another number meanwhile.
        await controller.refresh(force: true)
        XCTAssertEqual(badge.set, [33, 33])
        _ = fixture
    }

    func testTheBadgeStopsAt999() async {
        let badge = RecordingBadge()
        let controller = AppIconBadgeController(
            count: { 1_234 }, isAuthorized: { true }, setBadge: { badge.record($0) }
        )
        await controller.refresh()
        XCTAssertEqual(badge.set, [999])
    }

    func testNothingIsSetWithoutBadgePermissionOrACount() async {
        let badge = RecordingBadge()
        var authorized = false
        let controller = AppIconBadgeController(
            count: { 5 }, isAuthorized: { authorized }, setBadge: { badge.record($0) }
        )
        await controller.refresh()
        XCTAssertEqual(badge.set, [])

        // Allowed later: the next refresh sets it.
        authorized = true
        await controller.refresh()
        XCTAssertEqual(badge.set, [5])

        let unreadable = AppIconBadgeController(count: { nil }, isAuthorized: { true }, setBadge: { badge.record($0) })
        await unreadable.refresh()
        XCTAssertEqual(badge.set, [5])
    }

    func testAStoreChangeUpdatesTheBadgeAfterAShortPause() async throws {
        let (fixture, store) = try windowedFixture()
        let center = NotificationCenter()
        let badge = RecordingBadge()
        let controller = AppIconBadgeController(
            count: { try? AppIconBadgeController.inboxUnreadCount(in: store) },
            isAuthorized: { true }, setBadge: { badge.record($0) },
            debounce: .milliseconds(50), center: center
        )
        controller.start()
        defer { controller.stop() }

        _ = try store.markSeen(MessageID("msg_first_1"), seen: true, actor: actor)
        // A burst of changes is one read.
        for _ in 0..<5 {
            center.post(name: MailStoreChangeSignal.notificationName, object: nil,
                        userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.mailbox.rawValue])
        }
        // An operations-only change never reads.
        center.post(name: MailStoreChangeSignal.notificationName, object: nil,
                    userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.operations.rawValue])
        try await waitUntil { badge.set == [32] }
        try await Task.sleep(for: .milliseconds(150))
        XCTAssertEqual(badge.set, [32])
        _ = fixture
    }

    func testACrossProcessStoreChangeUpdatesTheBadgeAndCoalescesWithLocal() async throws {
        let (fixture, store) = try windowedFixture()
        let localCenter = NotificationCenter()
        let distributedCenter = NotificationCenter()
        let badge = RecordingBadge()
        let reads = ReadCounter()
        let controller = AppIconBadgeController(
            count: {
                await reads.increment()
                return try? AppIconBadgeController.inboxUnreadCount(in: store)
            },
            isAuthorized: { true }, setBadge: { badge.record($0) },
            debounce: .milliseconds(50),
            center: localCenter,
            distributedCenter: distributedCenter
        )
        controller.start()
        defer { controller.stop() }

        // A cross-process-only signal (e.g. PlainpostService seq == 0) refreshes the badge.
        _ = try store.markSeen(MessageID("msg_first_1"), seen: true, actor: actor)
        distributedCenter.post(
            name: MailStoreChangeSignal.notificationName, object: nil,
            userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.mailbox.rawValue]
        )
        try await waitUntil { badge.set == [32] }
        let readsAfterFirst = await reads.value
        XCTAssertEqual(readsAfterFirst, 1)

        // An in-process signal posted on both centers coalesces into one read.
        _ = try store.markSeen(MessageID("msg_node_1"), seen: true, actor: actor, schedulesDirectFlag: false)
        localCenter.post(
            name: MailStoreChangeSignal.notificationName, object: nil,
            userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.mailbox.rawValue]
        )
        distributedCenter.post(
            name: MailStoreChangeSignal.notificationName, object: nil,
            userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.mailbox.rawValue]
        )
        try await waitUntil { badge.set == [32, 31] }
        try await Task.sleep(for: .milliseconds(150))
        XCTAssertEqual(badge.set, [32, 31])
        let readsAfterSecond = await reads.value
        XCTAssertEqual(readsAfterSecond, 2)
        _ = fixture
    }

    func testAnAccountChangeUpdatesTheBadge() async throws {
        let localCenter = NotificationCenter()
        let countBox = CountBox(5)
        let badge = RecordingBadge()
        let controller = AppIconBadgeController(
            count: { await countBox.value },
            isAuthorized: { true }, setBadge: { badge.record($0) },
            debounce: .milliseconds(50), center: localCenter
        )
        controller.start()
        defer { controller.stop() }

        await controller.refresh()
        XCTAssertEqual(badge.set, [5])

        await countBox.set(2)
        localCenter.post(
            name: MailStoreChangeSignal.notificationName, object: nil,
            userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.accounts.rawValue]
        )
        try await waitUntil { badge.set == [5, 2] }
    }

    func testStoppingCancelsAnInFlightRefreshBeforeItWritesTheBadge() async throws {
        let gate = RefreshGate()
        let badge = RecordingBadge()
        let controller = AppIconBadgeController(
            count: {
                await gate.enterAndWait()
                return 7
            },
            isAuthorized: { true }, setBadge: { badge.record($0) }
        )

        let refresh = Task { await controller.refresh(force: true) }
        await gate.waitUntilEntered()
        controller.stop()
        await gate.release()
        await refresh.value

        XCTAssertEqual(badge.set, [])
    }

    func testStoppingWithQueuedRefreshesAndRestartingDropsPreStopWrites() async throws {
        let gate = RefreshGate()
        let reads = ReadCounter()
        let badge = RecordingBadge()
        let controller = AppIconBadgeController(
            count: {
                let call = await reads.incrementAndGet()
                if call == 1 {
                    await gate.enterAndWait()
                    return 7
                }
                return 9
            },
            isAuthorized: { true }, setBadge: { badge.record($0) },
            center: NotificationCenter()
        )
        controller.start()
        defer { controller.stop() }

        let first = Task { await controller.refresh(force: true) }
        await gate.waitUntilEntered()
        let second = Task { await controller.refresh(force: true) }
        await Task.yield()

        controller.stop()
        controller.start()
        await gate.release()
        await first.value
        await second.value

        XCTAssertEqual(badge.set, [])

        await controller.refresh(force: true)
        XCTAssertEqual(badge.set, [9])
    }

#if os(macOS)
    func testDefaultControllerObservesDistributedCenterOnMacUnlessKeptInProcess() {
        let previous = MailStoreChangeSignal.debugKeepsChangesInProcess
        MailStoreChangeSignal.debugKeepsChangesInProcess = false
        defer { MailStoreChangeSignal.debugKeepsChangesInProcess = previous }

        let standard = AppIconBadgeController(count: { 0 }, isAuthorized: { true }, setBadge: { _ in true })
        XCTAssertTrue(standard.observedCenters.contains { $0 === NotificationCenter.default })
        XCTAssertTrue(standard.observedCenters.contains { $0 === DistributedNotificationCenter.default() })

        let localOnly = AppIconBadgeController(
            count: { 0 }, isAuthorized: { true }, setBadge: { _ in true },
            observeDistributedNotifications: false
        )
        XCTAssertEqual(localOnly.observedCenters.count, 1)
        XCTAssertTrue(localOnly.observedCenters.first === NotificationCenter.default)

        let isolated = AppIconBadgeController(
            count: { 0 }, isAuthorized: { true }, setBadge: { _ in true },
            center: NotificationCenter()
        )
        XCTAssertEqual(isolated.observedCenters.count, 1)
        XCTAssertFalse(isolated.observedCenters.contains { $0 === DistributedNotificationCenter.default() })

        MailStoreChangeSignal.debugKeepsChangesInProcess = true
        let seededDebug = AppIconBadgeController(count: { 0 }, isAuthorized: { true }, setBadge: { _ in true })
        XCTAssertEqual(seededDebug.observedCenters.count, 1)
        XCTAssertTrue(seededDebug.observedCenters.first === NotificationCenter.default)

        let standIn = NotificationCenter()
        let explicitStandIn = AppIconBadgeController(
            count: { 0 }, isAuthorized: { true }, setBadge: { _ in true },
            center: NotificationCenter(), distributedCenter: standIn
        )
        XCTAssertEqual(explicitStandIn.observedCenters.count, 2)
        XCTAssertTrue(explicitStandIn.observedCenters.contains { $0 === standIn })
    }
#endif

    // MARK: - Helpers

    /// Two Direct accounts (2 and 1 unread conversations in the inbox) and a Sync Node account
    /// that keeps only its recent mail: it holds 1 of the 40 unread inbox messages (30 conversations)
    /// the Node counts.
    private func windowedFixture(conversations: Int? = 30) throws -> (TwoDirectAccountsFixture, SQLiteMailStore) {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let store = try fixture.store()
        let node = try XCTUnwrap(fixture.node)
        try store.saveNodeMirrorUnreadCounts(
            [NodeMirrorUnreadCount(mailboxPath: "INBOX", unread: 40, inbox: true, conversations: conversations)],
            scope: NodeMirrorScope(accountID: node.id, nodeID: Self.nodeID, logicalMailboxID: Self.logicalMailboxID)
        )
        XCTAssertEqual(try store.folderUnreadCounts(accountID: node.id)["INBOX"], 40)
        return (fixture, store)
    }

    private func waitUntil(_ condition: @MainActor () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(10)
        while !condition() {
            guard ContinuousClock.now < deadline else { return XCTFail("timed out") }
            try await Task.sleep(for: .milliseconds(10))
        }
    }
}

@MainActor
private final class RecordingBadge {
    private(set) var set: [Int] = []

    func record(_ value: Int) -> Bool {
        set.append(value)
        return true
    }

    func controller(store: SQLiteMailStore) -> AppIconBadgeController {
        AppIconBadgeController(
            count: { try? AppIconBadgeController.inboxUnreadCount(in: store) },
            isAuthorized: { true }, setBadge: { self.record($0) }
        )
    }
}

private actor ReadCounter {
    private(set) var value = 0
    func increment() { value += 1 }
    func incrementAndGet() -> Int {
        value += 1
        return value
    }
}

private actor CountBox {
    private(set) var value: Int
    init(_ value: Int) { self.value = value }
    func set(_ value: Int) { self.value = value }
}

private actor RefreshGate {
    private var entered = false
    private var released = false
    private var enterWaiter: CheckedContinuation<Void, Never>?
    private var releaseWaiter: CheckedContinuation<Void, Never>?

    func enterAndWait() async {
        entered = true
        enterWaiter?.resume()
        enterWaiter = nil
        if !released {
            await withCheckedContinuation { releaseWaiter = $0 }
        }
    }

    func waitUntilEntered() async {
        if !entered {
            await withCheckedContinuation { enterWaiter = $0 }
        }
    }

    func release() {
        released = true
        releaseWaiter?.resume()
        releaseWaiter = nil
    }
}

#if os(macOS)
import Combine

/// The Mac's Dock badge shows the iPhone badge's number; a locked vault (no runtime) clears it.
@MainActor
final class PlainpostDockBadgeTests: XCTestCase {
    private let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
    private static let nodeID = "00112233-4455-6677-8899-aabbccddeeff"
    private static let logicalMailboxID = String(repeating: "A", count: 43)

    func testTheLabelIsTheCountAndNoneAtZero() {
        XCTAssertNil(PlainpostDockBadge.label(for: 0))
        XCTAssertEqual(PlainpostDockBadge.label(for: 35), "35")
    }

    func testNoRuntimeClearsTheBadge() {
        let runtimes = PassthroughSubject<PlainpostAppRuntime?, Never>()
        var labels: [String?] = []
        let badge = PlainpostDockBadge(runtimes: runtimes.eraseToAnyPublisher()) { labels.append($0) }
        runtimes.send(nil)
        XCTAssertEqual(labels, [nil])
        _ = badge
    }

    func testDockBadgeCountsUnreadConversationsAndFollowsCrossProcessChanges() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self, withNodeAccount: true)
        let store = try fixture.store()
        let node = try XCTUnwrap(fixture.node)
        try store.saveNodeMirrorUnreadCounts(
            [NodeMirrorUnreadCount(mailboxPath: "INBOX", unread: 40, inbox: true, conversations: 30)],
            scope: NodeMirrorScope(accountID: node.id, nodeID: Self.nodeID, logicalMailboxID: Self.logicalMailboxID)
        )

        let runtime = try PlainpostAppRuntime(
            configuration: PlainpostAppRuntimeConfiguration(
                databaseURL: fixture.databaseURL,
                keychainService: "PlainpostDockBadgeTests.\(UUID().uuidString)",
                serviceClient: RuntimeServiceClientFake()
            ),
            notificationScheduler: NoopLocalNotificationScheduler()
        )
        defer { Task { await runtime.shutdown() } }

        // Mac runtime's badge count agrees with the iPhone's shared store reader (unread conversations, not 40 messages).
        let runtimeCount = await runtime.inboxBadgeCount()
        XCTAssertEqual(runtimeCount, try AppIconBadgeController.inboxUnreadCount(in: store))
        XCTAssertEqual(runtimeCount, 33)

        let localCenter = NotificationCenter()
        let distributedCenter = NotificationCenter()
        let runtimes = PassthroughSubject<PlainpostAppRuntime?, Never>()
        var labels: [String?] = []
        let badge = PlainpostDockBadge(
            runtimes: runtimes.eraseToAnyPublisher(),
            debounce: .milliseconds(50),
            center: localCenter,
            distributedCenter: distributedCenter
        ) { labels.append($0) }

        runtimes.send(runtime)
        try await waitUntil { labels == ["33"] }

        // A cross-process-only signal from PlainpostService refreshes the Dock badge.
        _ = try store.markSeen(MessageID("msg_first_1"), seen: true, actor: actor)
        distributedCenter.post(
            name: MailStoreChangeSignal.notificationName, object: nil,
            userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.mailbox.rawValue]
        )
        try await waitUntil { labels == ["33", "32"] }

        // Locking the vault clears the badge and stops following store changes.
        runtimes.send(nil)
        XCTAssertEqual(labels, ["33", "32", nil])
        distributedCenter.post(
            name: MailStoreChangeSignal.notificationName, object: nil,
            userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.mailbox.rawValue]
        )
        localCenter.post(
            name: MailStoreChangeSignal.notificationName, object: nil,
            userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.mailbox.rawValue]
        )
        try await Task.sleep(for: .milliseconds(150))
        XCTAssertEqual(labels, ["33", "32", nil])
        _ = badge
    }

    private func waitUntil(_ condition: @MainActor () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(10)
        while !condition() {
            guard ContinuousClock.now < deadline else { return XCTFail("timed out") }
            try await Task.sleep(for: .milliseconds(10))
        }
    }
}
#endif
