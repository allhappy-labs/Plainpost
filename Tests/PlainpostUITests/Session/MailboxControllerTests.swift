import Combine
import XCTest
import PlainpostCore
@testable import PlainpostUI

@MainActor
final class MailboxControllerTests: XCTestCase {
    private func makeController() -> MailboxController {
        MailboxController(
            destination: .smartInbox,
            selectedMessageID: nil,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .smartInbox))
        )
    }

    func testCurrentAllInboxesMessageOpenNormalizesRetainedSmartContextsWhileDisabled() {
        let controller = makeController()
        controller.applySmartInboxEnabled(false)
        for context: MailboxListContext in [.mailbox(destination: .smartInbox)] {
            controller.openMessage("m1", from: context)
            XCTAssertEqual(controller.selectedDestination, .allInboxes)
            XCTAssertEqual(controller.mailboxNavigation.route,
                .reader(messageID: "m1", returnContext: .mailbox(destination: .allInboxes)))
            controller.returnToList()
            XCTAssertEqual(controller.mailboxNavigation.route,
                .list(.mailbox(destination: .allInboxes)))
        }
        controller.openMessage("m2", destination: .drafts,
            from: .mailbox(destination: .drafts))
        XCTAssertEqual(controller.selectedDestination, .drafts)
        XCTAssertEqual(controller.mailboxNavigation.route,
            .reader(messageID: "m2", returnContext: .mailbox(destination: .drafts)))
    }

    func testOpenAndReturnWalkTheRoute() {
        let controller = makeController()
        var routes: [MailboxWorkspaceRoute] = []
        controller.onRouteChange = { routes.append($0) }
        controller.openMessage("m1", from: .mailbox(destination: .smartInbox))
        XCTAssertEqual(controller.selectedMessageID, "m1")
        XCTAssertEqual(controller.mailboxNavigation.route, .reader(messageID: "m1", returnContext: .mailbox(destination: .smartInbox)))
        controller.returnToList()
        XCTAssertEqual(controller.mailboxNavigation.route, .list(.mailbox(destination: .smartInbox)))
        XCTAssertEqual(routes.count, 2)
    }

    func testOpenMessageBumpsNavigationRevision() {
        let controller = makeController()
        let before = controller.navigationRevision
        controller.openMessage("m1", from: .mailbox(destination: .smartInbox))
        XCTAssertGreaterThan(controller.navigationRevision, before)
    }

    func testSetDestinationChangesDestination() {
        let controller = makeController()
        controller.setDestination(.drafts)
        XCTAssertEqual(controller.selectedDestination, .drafts)
    }

    /// The split tab narrows the Inbox where it is read; the list only applies Unread Only.
    func testVisibleRowsNoLongerFilterByCategory() {
        let controller = makeController()
        let rows = [row("r", category: .receipt), row("p"), row("n", unread: false, category: .newsletter)]
        controller.selectedSplitID = InboxSplitID("newsletters")
        XCTAssertEqual(controller.visibleRows(rows).map(\.id), ["r", "p", "n"])
        controller.setUnreadOnly(true)
        XCTAssertEqual(controller.visibleRows(rows).map(\.id), ["r", "p"], "the unread filter still works")
    }

    func testAdjacentMessageFollowsListOrder() {
        let controller = makeController()
        controller.openMessage("b", from: .mailbox(destination: .smartInbox))
        XCTAssertEqual(controller.adjacentMessageID(.next, in: ["a", "b", "c"]), "c")
        XCTAssertEqual(controller.adjacentMessageID(.previous, in: ["a", "b", "c"]), "a")
        XCTAssertNil(controller.adjacentMessageID(.next, in: ["a", "b"]))
        XCTAssertNil(controller.adjacentMessageID(.next, in: ["x"]), "selection not in list")
    }

    func testRefreshBusCountsBumps() {
        let bus = MailboxRefreshBus()
        bus.bump(); bus.bump()
        XCTAssertEqual(bus.revision, 2)
    }

    private func row(_ id: String, unread: Bool = true, category: SmartCategory = .personal) -> MessageRowModel {
        MessageRowModel(
            id: id, sender: "\(id)@example.test", subject: id, preview: "",
            category: category, categoryLabel: category.displayName,
            isUnread: unread, isPinned: false, dateLabel: "", actions: []
        )
    }

    func testUnreadFilterKeepsAMessageOpenedWhileFilteringUntilBack() {
        let controller = makeController()
        controller.setUnreadOnly(true)
        XCTAssertEqual(controller.visibleRows([row("a"), row("b"), row("c", unread: false)]).map(\.id), ["a", "b"])

        controller.openMessage("a", from: .mailbox(destination: .smartInbox))
        controller.openMessage("b", from: .mailbox(destination: .smartInbox))
        let afterOpen = [row("a", unread: false), row("b", unread: false), row("c", unread: false)]
        XCTAssertEqual(controller.visibleRows(afterOpen).map(\.id), ["a", "b"], "read rows stay while the reader steps")

        controller.returnToList()
        XCTAssertEqual(controller.visibleRows(afterOpen).map(\.id), [], "Back shows only unread mail")
    }

    func testResetFiltersClearsUnreadAndKeptRows() {
        let controller = makeController()
        controller.setUnreadOnly(true)
        controller.openMessage("a", from: .mailbox(destination: .smartInbox))
        XCTAssertEqual(controller.keptUnreadIDs, ["a"], "opening it while Unread Only is on keeps it listed")
        controller.resetFilters()
        XCTAssertFalse(controller.unreadOnly)
        XCTAssertTrue(controller.keptUnreadIDs.isEmpty)
    }

    func testReturningFromSearchWithoutAHitKeepsTheListAndItsFilters() {
        let controller = makeController()
        controller.selectedSplitID = InboxSplitID("updates")
        controller.setUnreadOnly(true)
        let route = controller.mailboxNavigation.route
        let revision = controller.navigationRevision

        controller.returnFromSearch(to: .smartInbox)

        XCTAssertEqual(controller.selectedDestination, .smartInbox)
        XCTAssertEqual(controller.selectedSplitID, InboxSplitID("updates"))
        XCTAssertTrue(controller.unreadOnly)
        XCTAssertEqual(controller.mailboxNavigation.route, route)
        XCTAssertEqual(controller.navigationRevision, revision)
    }

    func testReturningFromSearchAfterAHitRepointsTheListAndKeepsItsFilters() {
        let controller = makeController()
        controller.selectedSplitID = InboxSplitID("updates")
        controller.setUnreadOnly(true)
        // Opening a search hit moves the shared destination to All Inboxes.
        controller.setDestination(.allInboxes)
        controller.openMessage("hit", destination: .allInboxes, from: controller.currentListContext())
        controller.returnToList()

        controller.returnFromSearch(to: .smartInbox)

        XCTAssertEqual(controller.selectedDestination, .smartInbox)
        XCTAssertEqual(controller.mailboxNavigation.route, .list(controller.currentListContext()))
        XCTAssertEqual(controller.selectedSplitID, InboxSplitID("updates"), "Search must not clear the split tab")
        XCTAssertTrue(controller.unreadOnly, "Search must not clear Unread Only")
    }

    /// Smart Inbox → open m1 → Back → All Inboxes → Smart Inbox, as the iPhone shell drives it.
    private func detourAfterOpeningM1(_ controller: MailboxController) {
        controller.enterMailbox(.smartInbox)
        controller.openMessage("m1", destination: .smartInbox, from: controller.currentListContext())
        controller.returnToList()
        controller.enterMailbox(.allInboxes)
        controller.enterMailbox(.smartInbox)
    }

    func testIPhoneListDoesNotRestoreALeftConversationsSelection() {
        let controller = makeController()
        controller.restoresListSelection = false
        controller.enterMailbox(.smartInbox)
        controller.openMessage("m1", destination: .smartInbox, from: controller.currentListContext())

        controller.returnToList()
        XCTAssertNil(controller.selectedMessageID, "Back from a conversation leaves no hidden selection")

        controller.openMessage("m1", destination: .smartInbox, from: controller.currentListContext())
        controller.returnToList()
        controller.enterMailbox(.allInboxes)
        controller.enterMailbox(.smartInbox)
        XCTAssertNil(controller.selectedMessageID, "re-entering the mailbox must not restore m1")
        XCTAssertEqual(controller.mailboxNavigation.route, .list(.mailbox(destination: .smartInbox)))
    }

    func testIPhoneReturnFromSearchDoesNotRestoreASelection() {
        let controller = makeController()
        controller.restoresListSelection = false
        controller.enterMailbox(.smartInbox)
        controller.openMessage("m1", destination: .smartInbox, from: controller.currentListContext())
        controller.returnToList()
        // A search hit moves the shared destination and opens its message.
        controller.setDestination(.allInboxes)
        controller.openMessage("hit", destination: .allInboxes, from: controller.currentListContext())
        controller.returnToList()

        controller.returnFromSearch(to: .smartInbox)

        XCTAssertEqual(controller.selectedDestination, .smartInbox)
        XCTAssertNil(controller.selectedMessageID)
    }

    func testSplitViewStillRestoresTheListSelection() {
        // macOS and iPad show the restored selection in their reader, so it stays.
        let controller = makeController()
        detourAfterOpeningM1(controller)
        XCTAssertEqual(controller.selectedMessageID, "m1")
    }

    func testIPhoneDetourSendsNoHumanOpenForTheLeftMessage() async throws {
        let controller = makeController()
        controller.restoresListSelection = false
        var opened: [String] = []
        let opener = HumanMessageOpenCoordinator { opened.append($0.rawValue) }
        var selections: [String?] = []
        let watch = controller.$selectedMessageID.dropFirst().sink { selections.append($0) }
        defer { watch.cancel() }

        detourAfterOpeningM1(controller)

        XCTAssertNil(controller.selectedMessageID)
        // `MailSessionLifecycle` runs one human open (setRead on a Node) per selection change.
        for selection in selections { try await opener.openIfPresent(selection) }
        XCTAssertEqual(opened, ["m1"], "only the explicit open marks read; the detour sends no setRead")
    }

    // MARK: - Account folders

    private let work = MailFolderRef(accountID: AccountID("work"), path: "INBOX", name: "Inbox", role: .inbox)
    private let workArchive = MailFolderRef(accountID: AccountID("work"), path: "Archive", name: "Archive", role: .archive)

    func testOpeningAFolderShowsAllInboxesNarrowedToIt() {
        let controller = makeController()
        controller.openFolder(work)
        XCTAssertEqual(controller.selectedFolder, work)
        XCTAssertEqual(controller.selectedDestination, .allInboxes)
    }

    func testChoosingADestinationClearsTheFolder() {
        let controller = makeController()
        controller.openFolder(work)
        controller.setDestination(.sent)
        XCTAssertNil(controller.selectedFolder)
        XCTAssertEqual(controller.selectedDestination, .sent)
        controller.openFolder(work)
        controller.setDestination(.allInboxes)
        XCTAssertNil(controller.selectedFolder, "All Inboxes returns to the combined view")
    }

    func testOpeningStarredShowsAllInboxesNarrowedToIt() {
        let controller = makeController()
        controller.openFolder(work)
        controller.openStarred()
        XCTAssertTrue(controller.showsStarred)
        XCTAssertNil(controller.selectedFolder, "Starred replaces the folder")
        XCTAssertEqual(controller.selectedDestination, .allInboxes)
        controller.reconcileFolder(withAccounts: [AccountID("home")])
        XCTAssertTrue(controller.showsStarred, "Starred spans every account, so no account leaving closes it")
        controller.setDestination(.sent)
        XCTAssertFalse(controller.showsStarred)
        controller.openStarred()
        controller.openFolder(work)
        XCTAssertFalse(controller.showsStarred, "a folder replaces Starred")
    }

    func testChoosingAnotherFolderReplacesIt() {
        let controller = makeController()
        controller.openFolder(work)
        controller.openFolder(workArchive)
        XCTAssertEqual(controller.selectedFolder, workArchive)
    }

    func testAFolderWhoseAccountLeavesReturnsToAllInboxes() {
        let controller = makeController()
        controller.openFolder(work)
        controller.reconcileFolder(withAccounts: [AccountID("home")])
        XCTAssertNil(controller.selectedFolder)
        XCTAssertEqual(controller.selectedDestination, .allInboxes)
        controller.openFolder(work)
        controller.reconcileFolder(withAccounts: [AccountID("work")])
        XCTAssertEqual(controller.selectedFolder, work, "a present account keeps its folder")
    }

    #if os(macOS)
    func testAnyOtherDestinationClearsTheFolderEvenWhenSetDirectly() {
        let controller = makeController()
        controller.openFolder(work)
        controller.selectedDestination = .calendar
        XCTAssertNil(controller.selectedFolder)
    }
    #endif

    /// A message opened from search, a notification or Ask Mail isn't from the folder list:
    /// the folder closes so the list and reader agree. A row opened in the folder keeps it.
    func testOpeningAMessageFromElsewhereLeavesTheFolder() {
        let controller = makeController()
        controller.openFolder(work)
        controller.openMessage("m1", destination: .allInboxes, from: .mailbox(destination: .allInboxes))
        XCTAssertNil(controller.selectedFolder)
        controller.openFolder(work)
        controller.openMessage(
            "m2", destination: .allInboxes, from: .mailbox(destination: .allInboxes),
            keepingFolder: true
        )
        XCTAssertEqual(controller.selectedFolder, work)
    }

    /// Down to one account the sidebar lists no account folders, so none stays open.
    func testOneListedAccountLeavesTheFolder() {
        let controller = makeController()
        controller.openFolder(work)
        let work = Account(id: AccountID("work"), displayName: "Work", email: EmailAddress("work@example.com"),
                           imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        controller.reconcileFolder(withDirectory: MailboxDirectoryModel.sections(accounts: [work], mailboxes: [], unreadCounts: [:]))
        XCTAssertNil(controller.selectedFolder)
        controller.openFolder(self.work)
        controller.reconcileFolder(withDirectory: [])
        XCTAssertEqual(controller.selectedFolder, self.work, "an unloaded directory says nothing")
    }

    /// The Mac drawer lists one account's folders under its scope, so a single account keeps them.
    func testTheMacDrawerKeepsASingleAccountsFolder() {
        let controller = makeController()
        controller.openFolder(work)
        let work = Account(id: AccountID("work"), displayName: "Work", email: EmailAddress("work@example.com"),
                           imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        let directory = MailboxDirectoryModel.sections(accounts: [work], mailboxes: [], unreadCounts: [:])
        controller.reconcileFolder(withDirectory: directory, listsSingleAccount: true)
        XCTAssertEqual(controller.selectedFolder, self.work)
        controller.reconcileFolder(withDirectory: MailboxDirectoryModel.sections(
            accounts: [Account(id: AccountID("home"), displayName: "Home", email: EmailAddress("home@example.com"),
                               imapHost: "imap.example.com", smtpHost: "smtp.example.com")],
            mailboxes: [], unreadCounts: [:]
        ), listsSingleAccount: true)
        XCTAssertNil(controller.selectedFolder, "the account left")
    }

    /// One account's Starred closes when its account leaves; every account's stays.
    func testAnAccountsStarredClosesWhenItsAccountLeaves() {
        let controller = makeController()
        controller.openStarred(accountID: AccountID("work"))
        XCTAssertTrue(controller.showsStarred)
        XCTAssertEqual(controller.selectedRowsSource, .starred(AccountID("work")))
        controller.reconcileFolder(withAccounts: [AccountID("work"), AccountID("home")])
        XCTAssertTrue(controller.showsStarred)
        controller.reconcileFolder(withAccounts: [AccountID("home")])
        XCTAssertFalse(controller.showsStarred)
        XCTAssertEqual(controller.selectedDestination, .allInboxes)
    }

    /// Done opens as All Inboxes narrowed to Done; one account's closes when its account
    /// leaves, and any other destination closes it.
    func testDoneOpensAsARowsSource() {
        let controller = makeController()
        controller.openDone(accountID: AccountID("work"))
        XCTAssertTrue(controller.showsDone)
        XCTAssertFalse(controller.showsStarred)
        XCTAssertNil(controller.selectedFolder)
        XCTAssertEqual(controller.selectedDestination, .allInboxes)
        XCTAssertEqual(controller.selectedRowsSource, .done(AccountID("work")))
        controller.reconcileFolder(withAccounts: [AccountID("home")])
        XCTAssertFalse(controller.showsDone, "the account left")
        controller.openDone()
        controller.reconcileFolder(withAccounts: [AccountID("home")])
        XCTAssertEqual(controller.selectedRowsSource, .done(nil), "every account's Done stays")
        controller.selectedDestination = .sent
        XCTAssertFalse(controller.showsDone)
    }

    #if os(macOS)
    /// Coming back from Calendar to a thread puts back the folder or account Starred the list was
    /// narrowed to, without leaving the thread.
    func testRestoringARowsSourceKeepsTheRoute() {
        let controller = makeController()
        controller.selectedDestination = .calendar
        let route = controller.mailboxNavigation.route
        controller.restoreRowsSource(.folder(work))
        XCTAssertEqual(controller.selectedDestination, .allInboxes)
        XCTAssertEqual(controller.selectedFolder, work)
        XCTAssertEqual(controller.mailboxNavigation.route, route)
        controller.restoreRowsSource(.starred(AccountID("work")))
        XCTAssertEqual(controller.selectedRowsSource, .starred(AccountID("work")))
    }
    #endif

    // MARK: List focus

    private func listController(focus: String? = nil) -> MailboxController {
        MailboxController(
            destination: .allInboxes, selectedMessageID: focus,
            navigation: MailboxWorkspaceNavigationState(initialContext: .mailbox(destination: .allInboxes))
        )
    }

    /// The list focuses its first row when nothing (or a row no longer listed) is focused;
    /// a listed focus stays, and the reader is never opened.
    func testEnsureListFocusFocusesTheFirstRowOnlyWhenNeeded() {
        let mailbox = listController()
        mailbox.ensureListFocus(orderedIDs: [])
        XCTAssertNil(mailbox.selectedMessageID, "no rows, no focus")
        mailbox.ensureListFocus(orderedIDs: ["a", "b"])
        XCTAssertEqual(mailbox.selectedMessageID, "a")
        if case .list = mailbox.mailboxNavigation.route {} else { XCTFail("stays on the list") }
        mailbox.selectedMessageID = "b"
        mailbox.ensureListFocus(orderedIDs: ["a", "b"])
        XCTAssertEqual(mailbox.selectedMessageID, "b", "a listed focus stays")
        mailbox.ensureListFocus(orderedIDs: ["c", "d"])
        XCTAssertEqual(mailbox.selectedMessageID, "c", "an unlisted focus moves to the first row")

        let context = MailboxListContext.mailbox(destination: .allInboxes)
        mailbox.openMessage("x", from: context)
        mailbox.ensureListFocus(orderedIDs: ["c", "d"])
        XCTAssertEqual(mailbox.selectedMessageID, "x", "not while the reader is open")
        XCTAssertEqual(mailbox.mailboxNavigation.route, .reader(messageID: "x", returnContext: context))
    }

    #if os(macOS)
    /// A settled list report focuses the first row, so E with nothing focused acts on it.
    func testEWithNothingFocusedActsOnTheFirstRowAfterAReport() {
        let mailbox = listController()
        let rows = MailboxScrollItemFactory.flat(messageIDs: ["a", "b"])
        mailbox.reportListRows(rows, isLoading: true)
        XCTAssertNil(mailbox.selectedMessageID, "not while loading")
        mailbox.reportListRows(rows, isLoading: false)
        XCTAssertEqual(mailbox.selectedMessageID, "a")
        XCTAssertEqual(
            MailKeyDispatch.keyMessageID(
                focus: .list, route: mailbox.mailboxNavigation.route, selectedMessageID: mailbox.selectedMessageID,
                orderedIDs: ["a", "b"]),
            "a", "E acts on the first row")
    }
    #endif

    /// The first row focused on its own isn't a move by the user: an Undo still puts the
    /// focus (and the reader) back where the action left from.
    func testAnAutomaticFocusDoesNotBlockUndosRestore() {
        let mailbox = listController(focus: "b")
        let before = mailbox.currentNavigationIntent()
        mailbox.selectedMessageID = nil
        let optimistic = mailbox.currentNavigationIntent()
        mailbox.ensureListFocus(orderedIDs: ["a", "c"])
        XCTAssertEqual(mailbox.selectedMessageID, "a")
        XCTAssertEqual(mailbox.currentNavigationIntent(), optimistic)
        mailbox.selectedMessageID = "c"
        XCTAssertNotEqual(mailbox.currentNavigationIntent(), optimistic, "a move by the user counts")
        XCTAssertNotEqual(before, optimistic)
    }

    #if os(macOS)
    /// The list's key target is its focused row only while that row is listed.
    func testTheListKeyTargetMustBeListed() {
        let list = MailboxWorkspaceRoute.list(.mailbox(destination: .allInboxes))
        XCTAssertNil(MailKeyDispatch.keyMessageID(focus: .list, route: list, selectedMessageID: "x", orderedIDs: ["a"]))
        XCTAssertEqual(MailKeyDispatch.keyMessageID(focus: .list, route: list, selectedMessageID: "a", orderedIDs: ["a"]), "a")
        let reader = MailboxWorkspaceRoute.reader(
            messageID: "x", returnContext: .mailbox(destination: .allInboxes))
        XCTAssertEqual(
            MailKeyDispatch.keyMessageID(focus: .reader, route: reader, selectedMessageID: nil, orderedIDs: []), "x",
            "the open conversation, listed or not")
        XCTAssertNil(MailKeyDispatch.keyMessageID(focus: .none, route: list, selectedMessageID: "a", orderedIDs: ["a"]))
    }
    #endif
}
