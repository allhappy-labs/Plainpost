import Foundation
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
@testable import PlainpostUI
import PlainpostRuntimeTestSupport
import XCTest

/// The Inbox's split tabs: Important first, All, then the splits, unread counts, Tab order,
/// and the session keeping the list on a split that still exists.
@MainActor
final class InboxSplitsModelTests: XCTestCase {
    private let account = AccountID("acc")
    private let newsletters = InboxSplitID("newsletters")
    private let notifications = InboxSplitID("notifications")
    private let updates = InboxSplitID("updates")
    private var uid = 0

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("inbox-splits-model")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([Account(
            id: account, displayName: "Me", email: EmailAddress("me@example.com"),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"
        )])
        return store
    }

    private func inbox(
        _ store: SQLiteMailStore, _ id: String, from: String = "x@example.com", category: SmartCategory,
        seen: Bool = false, at: Double
    ) throws {
        uid += 1
        _ = try store.commitIncomingMessage(
            MessageSummary(id: MessageID(id), threadID: ThreadID("thr_\(id)"), from: EmailAddress(from),
                           subject: id, preview: "", smartCategory: category, labels: [], isSeen: seen,
                           mailboxPath: "INBOX", isDeleted: false, body: "", sentAt: Date(timeIntervalSince1970: at)),
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account, mailboxPath: "INBOX", uidValidity: 1, uid: uid, notificationEligible: false
        )
    }

    /// Defaults of the test's own, so turning All off here never reaches another test.
    private func makeDefaults() -> UserDefaults {
        let suite = "inbox-splits-model-\(UUID().uuidString)"
        addTeardownBlock { UserDefaults().removePersistentDomain(forName: suite) }
        return UserDefaults(suiteName: suite)!
    }

    func testTabsAreImportantThenSplitsWithUnreadCounts() async throws {
        let store = try makeStore()
        try inbox(store, "person", category: .personal, at: 1)
        try inbox(store, "person-read", category: .personal, seen: true, at: 2)
        try inbox(store, "news-1", category: .newsletter, at: 3)
        try inbox(store, "news-2", category: .newsletter, at: 4)
        try inbox(store, "receipt", category: .receipt, seen: true, at: 5)
        let model = InboxSplitsModel(store: store, defaults: makeDefaults())

        await model.load(accountFilter: .all)

        XCTAssertEqual(model.tabs, [
            InboxSplitTab(id: .important, title: "Important", unreadCount: 1),
            InboxSplitTab(id: .all, title: "All", unreadCount: 3),
            InboxSplitTab(id: notifications, title: "Notifications", unreadCount: 0),
            InboxSplitTab(id: newsletters, title: "Newsletters", unreadCount: 2),
            InboxSplitTab(id: updates, title: "Updates", unreadCount: 0),
        ])
        XCTAssertEqual(model.tabs.map(\.displayCount), [1, 3, nil, 2, nil])
        await model.load(accountFilter: .accounts([AccountID("other")]))
        XCTAssertEqual(model.tabs.map(\.unreadCount), [0, 0, 0, 0, 0], "an account scope counts only its mail")
        await model.load(accountFilter: .accounts([account]))
        XCTAssertEqual(model.tabs.first { $0.id == .all }?.unreadCount, 3, "All counts the scoped account's Inbox")
    }

    /// During an Undo window the tab counts follow the optimistic change, per conversation
    /// and under the conversation's split, as the drawer's count does.
    func testTabCountsFollowTheOptimisticOverlay() async throws {
        let store = try makeStore()
        try inbox(store, "person-1", category: .personal, at: 1)
        try inbox(store, "person-2", category: .personal, at: 2)
        try inbox(store, "person-read", category: .personal, seen: true, at: 3)
        try inbox(store, "news-1", category: .newsletter, at: 4)
        let model = InboxSplitsModel(store: store, defaults: makeDefaults())
        await model.load(accountFilter: .all)
        XCTAssertEqual(model.tabs.map(\.unreadCount), [2, 3, 0, 1, 0])

        let overlays: [String: OptimisticMailboxOverlay] = [
            "person-1": .init(rowID: "person-1", action: .archive),
            "person-read": .init(rowID: "person-read", action: .markUnread),
            "news-1": .init(rowID: "news-1", action: .markRead),
        ]
        await model.load(accountFilter: .all, overlays: overlays)
        XCTAssertEqual(model.tabs.map(\.unreadCount), [2, 2, 0, 0, 0],
                       "Done -1 and Unread +1 in Important; Read -1 in Newsletters; All follows both")

        await model.load(accountFilter: .all, overlays: [:])
        XCTAssertEqual(model.tabs.map(\.unreadCount), [2, 3, 0, 1, 0], "Undo brings them back")
    }

    func testTabAndShiftTabCycleAndWrap() async throws {
        let model = InboxSplitsModel(store: try makeStore(), defaults: makeDefaults())
        await model.load(accountFilter: .all)
        XCTAssertEqual(model.tab(after: .important, offset: 1), .all, "All comes right after Important")
        XCTAssertEqual(model.tab(after: .all, offset: 1), notifications)
        XCTAssertEqual(model.tab(after: updates, offset: 1), .important, "Tab wraps past the last split")
        XCTAssertEqual(model.tab(after: .important, offset: -1), updates, "⇧Tab wraps before Important")
        XCTAssertEqual(model.tab(after: notifications, offset: -1), .all)
        XCTAssertEqual(model.tab(after: InboxSplitID("gone"), offset: 1), .all, "a missing tab counts as Important")
        model.setShowsAllTab(false)
        XCTAssertEqual(model.tab(after: .important, offset: 1), notifications, "without All, Tab skips it")
    }

    /// A swipe (the iPhone pill, the Mac trackpad) goes one tab at a time and stops at either end.
    func testSwipeGoesToTheNeighbouringTabWithoutWrapping() async throws {
        let model = InboxSplitsModel(store: try makeStore(), defaults: makeDefaults())
        await model.load(accountFilter: .all)
        XCTAssertEqual(model.neighbour(of: .important, step: 1), .all)
        XCTAssertEqual(model.neighbour(of: .all, step: 1), notifications)
        XCTAssertEqual(model.neighbour(of: .all, step: -1), .important)
        XCTAssertNil(model.neighbour(of: .important, step: -1), "nothing before Important")
        XCTAssertNil(model.neighbour(of: updates, step: 1), "nothing after the last split")
        XCTAssertNil(model.neighbour(of: newsletters, step: 0))
        XCTAssertEqual(model.neighbour(of: InboxSplitID("gone"), step: 1), .all, "a missing tab counts as Important")
        model.setShowsAllTab(false)
        XCTAssertEqual(model.neighbour(of: .important, step: 1), notifications, "without All, a swipe skips it")
    }

    func testSwipeStepFollowsTheFingerAndItsFling() {
        let threshold = InboxSplitSwipe.pillThreshold
        XCTAssertEqual(InboxSplitSwipe.step(translation: -threshold, threshold: threshold), 1, "finger left: the next tab")
        XCTAssertEqual(InboxSplitSwipe.step(translation: threshold, threshold: threshold), -1, "finger right: the previous")
        XCTAssertEqual(InboxSplitSwipe.step(translation: -threshold / 2, threshold: threshold), 0, "too short")
        XCTAssertEqual(InboxSplitSwipe.step(translation: -10, predicted: -threshold * 3, threshold: threshold), 1,
                       "a short fling still goes")
        XCTAssertEqual(InboxSplitSwipe.step(translation: -10, predicted: -threshold, threshold: threshold), 0,
                       "a slow short drag doesn't")
    }

    #if os(macOS)
    /// The Mac's two-finger swipe over the tabs: one step per swipe, begun over them, mostly
    /// sideways, in the fingers' direction whatever the scroll direction setting.
    func testTrackpadSwipeStepsOncePerSwipe() {
        var tracker = TrackpadSwipeTracker()
        func feed(_ phase: TrackpadSwipeTracker.Phase, _ dx: CGFloat, dy: CGFloat = 0, inside: Bool = true, natural: Bool = true) -> Int {
            tracker.feed(phase: phase, inside: inside, deltaX: dx, deltaY: dy, naturalDirection: natural, threshold: 60)
        }
        XCTAssertEqual(feed(.began, -20), 0)
        XCTAssertEqual(feed(.changed, -30), 0)
        XCTAssertEqual(feed(.changed, -20), 1, "fingers left past the threshold: the next tab")
        XCTAssertEqual(feed(.changed, -200), 0, "once per swipe")
        XCTAssertEqual(feed(.ended, 0), 0)
        XCTAssertEqual(feed(.began, 70, natural: false), 1, "the other scroll setting reverses the deltas")
        _ = feed(.ended, 0)
        XCTAssertEqual(feed(.began, 70), -1, "fingers right: the previous tab")
        _ = feed(.ended, 0)
        XCTAssertEqual(feed(.began, -80, inside: false), 0, "begun outside the tabs")
        XCTAssertEqual(feed(.changed, -80), 0)
        _ = feed(.ended, 0)
        XCTAssertEqual(feed(.began, -40, dy: 50), 0, "a vertical scroll")
        XCTAssertEqual(feed(.changed, -40, dy: 50), 0)
    }
    #endif

    func testWritesShowAtOnceAndReportTheWrite() async throws {
        let store = try makeStore()
        var writes = 0
        let model = InboxSplitsModel(store: store, defaults: makeDefaults(), didWrite: { writes += 1 })
        await model.load(accountFilter: .all)

        try model.move(updates, toIndex: 0)
        try model.delete(notifications)
        try model.setOverride(.split(newsletters), for: "Anna <Anna@X.com>")
        await model.settled()

        XCTAssertEqual(model.tabs.map(\.id), [.important, .all, updates, newsletters], "a move never passes All")
        XCTAssertEqual(model.override(for: "anna@x.com"), .split(newsletters))
        XCTAssertEqual(writes, 3, "each write syncs at once")
        try model.delete(newsletters)
        await model.settled()
        XCTAssertNil(model.override(for: "anna@x.com"), "an override naming a removed split shows none")
        try model.setOverride(nil, for: "anna@x.com")
        XCTAssertEqual(try store.senderSplitOverrides(), [])
        try store.saveInboxSplit(InboxSplit(
            id: InboxSplitID("filter.anna"), title: "Anna", source: .filter([.init(field: .sender, value: "anna@x.com")]),
            position: 9, alsoShowInImportant: false, updatedAt: Date()
        ))
        try model.apply(choices: [newsletters, InboxSplitID("receipts")])
        await model.settled()
        XCTAssertEqual(Set(model.splits.map(\.id)), [newsletters, InboxSplitID("receipts"), InboxSplitID("filter.anna")],
                       "a split the library doesn't offer stays; unticked library splits go")
    }

    func testDeletedSelectedSplitFallsBackToImportant() async throws {
        let store = try makeStore()
        let session = MailSession.preview()
        var applied: [InboxSplitID?] = []
        session.applyInboxSplit = { applied.append($0) }
        session.connectSplits(store: store) {}
        session.mailbox.applySmartInboxEnabled(true)
        session.mailbox.setDestination(.smartInbox)
        session.reloadSplits()
        await session.splits.settled()

        session.mailbox.selectedSplitID = newsletters
        XCTAssertEqual(session.mailbox.inboxSplit, newsletters)
        XCTAssertEqual(applied.last, newsletters, "another tab points the Inbox reads at it")

        try store.deleteInboxSplit(id: newsletters)
        session.reloadSplits()
        await session.splits.settled()

        XCTAssertEqual(session.mailbox.selectedSplitID, .important)
        XCTAssertEqual(applied.last, .important)

        session.mailbox.selectedSplitID = .all
        XCTAssertEqual(applied.last, .all, "All points the Inbox reads at the whole Inbox")
        try store.deleteInboxSplit(id: updates)
        session.reloadSplits()
        await session.splits.settled()
        XCTAssertEqual(session.mailbox.selectedSplitID, .all, "All isn't a stored split: a split change keeps it")
    }

    /// Turning All off in Settings hides its tab and, while it shows, goes back to Important;
    /// the choice stays on this device and turning it on again shows the last count at once.
    func testAllTabTurnsOffPersistsAndFallsBackToImportant() async throws {
        let store = try makeStore()
        try inbox(store, "person", category: .personal, at: 1)
        try inbox(store, "news", category: .newsletter, at: 2)
        let session = MailSession.preview()
        addTeardownBlock { UserDefaults.standard.removeObject(forKey: InboxSplitsModel.showsAllTabKey) }
        session.connectSplits(store: store) {}
        session.mailbox.applySmartInboxEnabled(true)
        session.mailbox.setDestination(.smartInbox)
        session.reloadSplits()
        await session.splits.settled()
        XCTAssertTrue(session.splits.showsAllTab, "All is on by default")
        XCTAssertEqual(session.splits.tabs.map(\.id).prefix(2), [.important, .all])

        session.mailbox.selectedSplitID = .all
        session.splits.setShowsAllTab(false)

        XCTAssertEqual(session.mailbox.selectedSplitID, .important)
        XCTAssertFalse(session.splits.tabs.contains { $0.id == .all })
        XCTAssertFalse(session.splits.hasTab(.all))
        XCTAssertFalse(InboxSplitsModel(store: store).showsAllTab, "the choice stays on this device")
        session.splits.setShowsAllTab(true)
        XCTAssertEqual(session.splits.tabs[1], InboxSplitTab(id: .all, title: "All", unreadCount: 2))
    }

    /// All is never where a sender is pinned: no "Move to split" entry, and the store refuses it.
    func testAllIsNeverAPinTarget() async throws {
        let store = try makeStore()
        let model = InboxSplitsModel(store: store, defaults: makeDefaults())
        await model.load(accountFilter: .all)
        XCTAssertTrue(model.tabs.contains { $0.id == .all })
        XCTAssertEqual(model.pinTargets.map(\.id), [.important, notifications, newsletters, updates])
        XCTAssertFalse(SenderSplitMoves(tabs: model.tabs, current: nil).splits.contains { $0.id == .all })
        XCTAssertThrowsError(try model.setOverride(.split(.all), for: "anna@x.com")) {
            XCTAssertEqual($0 as? InboxSplitValidationError, .reservedID)
        }
        XCTAssertThrowsError(try store.saveInboxSplit(InboxSplit(
            id: .all, title: "All", source: .category([.newsletter]), position: 0, alsoShowInImportant: false, updatedAt: Date()
        ))) { XCTAssertEqual($0 as? InboxSplitValidationError, .reservedID) }
        XCTAssertEqual(try store.inboxSplitTitles()[.all], "All")
    }

    /// The tab counts follow a mail change at once, as the drawer's do: a refresh bus bump or
    /// an optimistic overlay change reads them again, without waiting for a list refresh.
    func testTabCountsFollowRefreshBusAndOptimisticChanges() async throws {
        let store = try makeStore()
        try inbox(store, "person-1", category: .personal, at: 1)
        let session = MailSession.preview()
        session.connectSplits(store: store) {}
        await session.splits.settled()
        XCTAssertEqual(session.splits.tabs.first?.unreadCount, 1)

        try inbox(store, "person-2", category: .personal, at: 2)
        session.refreshBus.bump()
        let afterBump = await waitUntil { session.splits.tabs.first?.unreadCount == 2 }
        XCTAssertTrue(afterBump, "a refresh bus bump reloads the tab counts: \(session.splits.tabs)")

        try inbox(store, "person-3", category: .personal, at: 3)
        session.actions.overlayState.replaceOverlays(with: [:])
        let afterOverlay = await waitUntil { session.splits.tabs.first?.unreadCount == 3 }
        XCTAssertTrue(afterOverlay, "an optimistic change reloads the tab counts: \(session.splits.tabs)")
    }

    private func waitUntil(seconds: Double = 2, _ condition: () -> Bool) async -> Bool {
        let deadline = Date().addingTimeInterval(seconds)
        while Date() < deadline {
            if condition() { return true }
            try? await Task.sleep(for: .milliseconds(20))
        }
        return condition()
    }

    func testSplitTabsShowOnlyOnSmartInboxAndAnAccountsInbox() {
        let mailbox = MailboxController(destination: .smartInbox, selectedMessageID: nil,
                                        navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .smartInbox)))
        XCTAssertFalse(mailbox.showsSplitTabs, "a session without a store isn't split")
        mailbox.supportsSplits = true
        XCTAssertTrue(mailbox.showsSplitTabs)
        XCTAssertEqual(mailbox.inboxSplit, InboxSplitID.important)
        mailbox.setDestination(.allInboxes)
        XCTAssertFalse(mailbox.showsSplitTabs, "All Inboxes is the whole Inbox")
        XCTAssertNil(mailbox.inboxSplit)
        #if os(macOS)
        let inbox = MailFolderRef(accountID: account, path: "INBOX", name: "Inbox", role: .inbox)
        mailbox.openFolder(inbox)
        XCTAssertTrue(mailbox.showsSplitTabs, "an account's Inbox under an account scope")
        XCTAssertEqual(mailbox.accountInboxSplit, InboxSplitID.important)
        XCTAssertNil(mailbox.inboxSplit, "the folder list reads it, not the Inbox snapshot")
        mailbox.openFolder(MailFolderRef(accountID: account, path: "Receipts", name: "Receipts"))
        XCTAssertFalse(mailbox.showsSplitTabs)
        XCTAssertNil(mailbox.accountInboxSplit)
        #endif
        mailbox.setDestination(.smartInbox)
        mailbox.applySmartInboxEnabled(false)
        XCTAssertFalse(mailbox.showsSplitTabs, "splits are Smart Inbox's")
    }

    func testChangingSplitClearsTheSelection() {
        let mailbox = MailboxController(destination: .smartInbox, selectedMessageID: nil,
                                        navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .smartInbox)))
        mailbox.selection.toggle("a")
        mailbox.selectedSplitID = newsletters
        XCTAssertTrue(mailbox.selection.isEmpty)
    }

    /// Through the runtime: the selected tab is what the Inbox snapshot reads, page after page.
    func testSelectingTabLoadsThatSplitsRows() async throws {
        let fixture = try TwoDirectAccountsFixture(testCase: self)
        let store = try fixture.store()
        _ = try store.commitIncomingMessage(
            MessageSummary(id: MessageID("msg_news"), threadID: ThreadID("thr_news"), from: EmailAddress("news@example.com"),
                           subject: "Weekly", preview: "", smartCategory: .newsletter, sentAt: Date(timeIntervalSince1970: 9)),
            metadata: IncomingMessageSearchMetadata(to: [fixture.first.email], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: fixture.first.id, mailboxPath: "INBOX", uidValidity: 1, uid: 50, notificationEligible: false
        )
        let runtime = try fixture.deviceWideRuntime()
        defer { Task { await runtime.shutdown() } }
        let session = runtime.makeMailSession(
            composerPresentationPolicy: .embedded, commitDelay: .zero, deviceAccount: nil,
            initialDestination: .smartInbox, initialSelectedMessageID: nil, onAccountSetupConnected: { _ in },
            contactDirectory: nil
        )
        session.mailbox.applySmartInboxEnabled(true)
        session.mailbox.setDestination(.smartInbox)

        await session.inboxSnapshot.refresh(selectedMessageID: nil)
        XCTAssertEqual(Set(session.inboxSnapshot.model.rows(for: .smartInbox).map(\.id)),
                       ["msg_first_1", "msg_first_2", "msg_second_1"], "Important: the people")

        session.mailbox.selectedSplitID = newsletters
        await session.inboxSnapshot.refresh(selectedMessageID: nil)
        XCTAssertEqual(session.inboxSnapshot.model.rows(for: .smartInbox).map(\.id), ["msg_news"])

        session.mailbox.selectedSplitID = .all
        await session.inboxSnapshot.refresh(selectedMessageID: nil)
        XCTAssertEqual(Set(session.inboxSnapshot.model.rows(for: .smartInbox).map(\.id)),
                       ["msg_first_1", "msg_first_2", "msg_second_1", "msg_news"], "All: the whole Inbox, every split's mail")

        session.mailbox.setDestination(.allInboxes)
        await session.inboxSnapshot.refresh(selectedMessageID: nil)
        XCTAssertEqual(session.inboxSnapshot.model.rows(for: .allInboxes).count, 4, "All Inboxes reads the whole Inbox")

        session.reloadSplits()
        await session.splits.settled()
        XCTAssertEqual(session.splits.tabs.first { $0.id == newsletters }?.unreadCount, 1)
        XCTAssertEqual(session.splits.tabs.first?.unreadCount, 3)
    }

    /// What the notification extension sorts Sync pushes by, published with the splits; saved
    /// again only when it changes.
    func testPublishesTheNotificationFilterRecord() async throws {
        let store = try makeStore()
        try store.setSmartInboxEnabled(true)
        try store.setInboxNotificationPolicy(.none, accountID: account)
        try store.setSenderSplitOverride(address: "Ada@Example.com", target: .split(newsletters), now: Date(timeIntervalSince1970: 1))
        try store.setSenderSplitOverride(address: "boss@example.com", target: .important, now: Date(timeIntervalSince1970: 2))
        let model = InboxSplitsModel(store: store)
        var published: [NotificationMailFilterRecord] = []
        model.publishNotificationFilter = { published.append($0) }

        await model.load(accountFilter: .all)

        let record = try XCTUnwrap(published.last)
        XCTAssertEqual(record.policyByAddress, ["me@example.com": .none])
        let me = try XCTUnwrap(record.accounts["me@example.com"])
        XCTAssertTrue(me.claimingCategories.contains(SmartCategory.newsletter.rawValue), "\(me.claimingCategories)")
        XCTAssertEqual(me.pinnedElsewhere, ["ada@example.com"])
        XCTAssertEqual(me.pinnedImportant, ["boss@example.com"])
        await model.load(accountFilter: .all)
        XCTAssertEqual(published.count, 1, "an unchanged record isn't saved again")
        try model.setNotificationPolicy(.all, accountID: account)
        await model.settled()
        XCTAssertEqual(published.last?.policyByAddress, ["me@example.com": .all])
    }

    /// Without Smart Inbox there is no Important tab: Important alerts everything.
    func testNotificationFilterWithoutSmartInboxSortsNothing() async throws {
        let store = try makeStore()
        try store.setSmartInboxEnabled(false)
        try store.setSenderSplitOverride(address: "ada@example.com", target: .split(newsletters), now: Date(timeIntervalSince1970: 1))
        let model = InboxSplitsModel(store: store)
        var published: NotificationMailFilterRecord?
        model.publishNotificationFilter = { published = $0 }
        await model.load(accountFilter: .all)
        XCTAssertEqual(published?.policyByAddress, ["me@example.com": .important])
        XCTAssertEqual(published?.accounts["me@example.com"]?.claimingCategories, [])
        XCTAssertEqual(published?.accounts["me@example.com"]?.pinnedElsewhere, [])
    }
    // MARK: - The push filter follows the first split that matches

    private func split(_ id: String, _ source: InboxSplitSource, at position: Double, alsoImportant: Bool = false) -> InboxSplit {
        InboxSplit(id: InboxSplitID(id), title: id, source: source, position: position,
                   alsoShowInImportant: alsoImportant, updatedAt: Date(timeIntervalSince1970: 0))
    }

    /// A filter split ahead of the category splits may take any of their mail (a company's
    /// notifications shown in Important): the push can't tell, so nothing after it is claimed.
    func testAFilterSplitAheadOfTheCategoriesClaimsNothingAfterIt() throws {
        let splits = [
            split("company", .filter([InboxSplitFilterCriterion(field: .domain, value: "mycompany.com")]), at: 0, alsoImportant: true),
            split("updates", .category([.notification, .newsletter]), at: 1),
        ]
        let record = try coreRecord(splits)
        XCTAssertEqual(record.accounts["me@example.com"]?.claimingCategories, [])
    }

    /// The first category split holding a category decides it: one also shown in Important
    /// keeps that category alerting even when a later split would claim it.
    func testOverlappingCategorySplitsFollowTheFirstThatHoldsTheCategory() throws {
        let splits = [
            split("receipts", .category([.receipt]), at: 1, alsoImportant: true),
            split("updates", .category([.receipt, .travel]), at: 2),
            split("later-label", .label(id: "l"), at: 3),
            split("news", .category([.newsletter]), at: 4),
        ]
        let record = try coreRecord(splits)
        XCTAssertEqual(record.accounts["me@example.com"]?.claimingCategories, ["travel"], "receipt alerts (first held by Receipts); news follows a label split")
    }

    /// The record the core builds (`NotificationMailFilterRecord.current`) from these splits as stored.
    private func coreRecord(_ splits: [InboxSplit]) throws -> NotificationMailFilterRecord {
        let store = try makeStore()
        for existing in try store.inboxSplits() { try store.deleteInboxSplit(id: existing.id) }
        for split in splits { try store.saveInboxSplit(split) }
        return try NotificationMailFilterRecord.current(store: store, policies: [(address: "me@example.com", policy: .important)])
    }

    /// The note names the device that sorts: an iPad isn't an iPhone.
    func testTheNotificationsNoteNamesTheDevice() {
        XCTAssertTrue(InboxNotificationPolicyRow.footer(sortedOn: "this iPad").contains("Sorted on this iPad."))
        XCTAssertFalse(InboxNotificationPolicyRow.footer(sortedOn: "this iPad").contains("iPhone"))
    }
}
