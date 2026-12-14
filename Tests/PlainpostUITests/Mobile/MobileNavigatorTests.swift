import XCTest
import PlainpostCore
@testable import PlainpostUI

final class MobileNavigatorTests: XCTestCase {
    private let smartInboxReader = MailboxWorkspaceRoute.reader(messageID: "m1", returnContext: .mailbox(destination: .smartInbox))
    private let allInboxesContext = MailboxListContext.mailbox(destination: .allInboxes)

    func testDisabledSmartInboxRetiresReaderAndStaysOffUntilExplicitOpen() {
        var navigator = MobileNavigator(root: .smartInbox, path: [.conversation(messageID: "m1")])
        navigator.applySmartInboxEnabled(false)
        XCTAssertEqual(navigator.root, .allInboxes)
        XCTAssertEqual(navigator.path, [])
        navigator.openMailbox(.allInboxes)
        navigator.applySmartInboxEnabled(true)
        XCTAssertEqual(navigator.root, .allInboxes, "a list chosen since stays")
    }

    func testLaunchIsTheSmartInboxListWithNothingAbove() {
        XCTAssertEqual(MobileNavigator().root, .smartInbox)
        XCTAssertEqual(MobileNavigator().path, [])
    }

    func testConversationPathUnwindsOneLevelPerBack() {
        var navigator = MobileNavigator()
        navigator.reconcile(destination: .smartInbox, route: smartInboxReader)
        XCTAssertEqual(navigator.root, .smartInbox)
        XCTAssertEqual(navigator.path, [.conversation(messageID: "m1")])

        XCTAssertEqual(navigator.applySystemPath([]), [.returnFromConversation])
        navigator.reconcile(destination: .smartInbox, route: .list(.mailbox(destination: .smartInbox)))
        XCTAssertEqual(navigator.root, .smartInbox)
        XCTAssertEqual(navigator.path, [], "one Back leaves the mailbox on screen")
    }

    func testSearchResultReturnsToSearchThenToTheMailbox() {
        var navigator = MobileNavigator()
        navigator.openSearch()
        // Opening a hit moves the shared state to All Inboxes.
        navigator.reconcile(destination: .allInboxes, route: .reader(messageID: "m2", returnContext: allInboxesContext))
        XCTAssertEqual(navigator.root, .smartInbox)
        XCTAssertEqual(navigator.path, [.search, .conversation(messageID: "m2")])

        XCTAssertEqual(navigator.applySystemPath([.search]), [.returnFromConversation])
        navigator.reconcile(destination: .allInboxes, route: .list(allInboxesContext))
        XCTAssertEqual(navigator.root, .smartInbox)
        XCTAssertEqual(navigator.path, [.search], "results stay on screen")

        XCTAssertEqual(
            navigator.applySystemPath([]),
            [.closeSearch, .showMailbox(.smartInbox)]
        )
    }

    func testUnchangedSystemPathProducesNoEffects() {
        var navigator = MobileNavigator(root: .smartInbox, path: [.conversation(messageID: "m1")])
        XCTAssertEqual(navigator.applySystemPath(navigator.path), [])
        XCTAssertEqual(navigator.root, .smartInbox)
        XCTAssertEqual(navigator.path, [.conversation(messageID: "m1")])
    }

    func testPopToRootReportsEveryLevel() {
        var navigator = MobileNavigator()
        navigator.openSearch()
        navigator.reconcile(destination: .allInboxes, route: .reader(messageID: "m2", returnContext: allInboxesContext))
        XCTAssertEqual(navigator.applySystemPath([]), [.returnFromConversation, .closeSearch, .showMailbox(.smartInbox)])
    }

    func testExternalOpenFromRootBuildsMailboxAndConversation() {
        var navigator = MobileNavigator(path: [])
        navigator.reconcile(destination: .allInboxes, route: .reader(messageID: "n1", returnContext: allInboxesContext))
        XCTAssertEqual(navigator.root, .smartInbox, "the list under it stays; a notification picks All Inboxes itself")
        XCTAssertEqual(navigator.path, [.conversation(messageID: "n1")])

        var fromSettings = MobileNavigator(path: [])
        fromSettings.openSettings()
        fromSettings.reconcile(destination: .allInboxes, route: .reader(messageID: "n1", returnContext: allInboxesContext))
        XCTAssertEqual(fromSettings.path, [.conversation(messageID: "n1")])
    }

    func testListRouteOnTheRootOrAUtilityChangesNothing() {
        var root = MobileNavigator(path: [])
        root.reconcile(destination: .smartInbox, route: .list(.mailbox(destination: .smartInbox)))
        XCTAssertEqual(root.path, [], "popping to the list is never undone by a refresh")

        var settings = MobileNavigator(path: [.settings, .settingsDestination(.section(.ai))])
        settings.reconcile(destination: .smartInbox, route: .list(.mailbox(destination: .smartInbox)))
        XCTAssertEqual(settings.path, [.settings, .settingsDestination(.section(.ai))])
    }

    func testReconcileIgnoresNonMailboxDestinations() {
        var navigator = MobileNavigator()
        navigator.reconcile(destination: .settings, route: smartInboxReader)
        navigator.reconcile(destination: .approvalQueue, route: smartInboxReader)
        XCTAssertEqual(navigator.root, .smartInbox)
        XCTAssertEqual(navigator.path, [])
    }

    func testAdjacentOpenReplacesTheConversation() {
        var navigator = MobileNavigator(root: .smartInbox, path: [.conversation(messageID: "m1")])
        navigator.reconcile(destination: .smartInbox, route: .reader(messageID: "m2", returnContext: .mailbox(destination: .smartInbox)))
        XCTAssertEqual(navigator.root, .smartInbox)
        XCTAssertEqual(navigator.path, [.conversation(messageID: "m2")])
    }

    func testFolderMailboxKeepsItsLevelWhenAConversationOpens() {
        let sent = MailFolderRef(accountID: AccountID("a"), path: "Sent", name: "Sent")
        var navigator = MobileNavigator(path: [])
        navigator.openMailbox(.folder(sent))
        navigator.reconcile(destination: .allInboxes, route: .reader(messageID: "s1", returnContext: allInboxesContext))
        XCTAssertEqual(navigator.root, .folder(sent))
        XCTAssertEqual(navigator.path, [.conversation(messageID: "s1")])
    }

    func testUtilitiesStackAndPopWithoutEffects() {
        var navigator = MobileNavigator(path: [.approvals, .approval(requestID: "r1")])
        XCTAssertEqual(navigator.applySystemPath([.approvals]), [])
        XCTAssertEqual(navigator.applySystemPath([]), [])
    }

    func testSettingsAlwaysOpensOnItsList() {
        var navigator = MobileNavigator(path: [])
        navigator.openSettings()
        _ = navigator.applySystemPath([.settings, .settingsDestination(.section(.ai))])
        navigator.openSettings()
        XCTAssertEqual(navigator.path, [.settings])
    }

    func testOpeningASettingsPageStacksItOnTheSettingsList() {
        var navigator = MobileNavigator(root: .allInboxes, path: [.settings, .settingsDestination(.section(.privacy))])
        navigator.openSettings(at: .section(.ai))
        XCTAssertEqual(navigator.root, .allInboxes)
        XCTAssertEqual(navigator.path, [.settings, .settingsDestination(.section(.ai))])
    }

    func testMailboxTitlesAndDestinations() {
        XCTAssertEqual(MobileMailbox.smartInbox.title, "Inbox")
        XCTAssertEqual(MobileMailbox.allInboxes.title, "Inbox")
        XCTAssertEqual(MobileMailbox.done.title, "Done")
        XCTAssertEqual(MobileMailbox.smartInbox.destination, .smartInbox)
        XCTAssertEqual(MobileMailbox.forDestination(.sent), .allInboxes)
        XCTAssertEqual(MobileMailbox.folder(MailFolderRef(accountID: AccountID("a"), path: "[Gmail]/Sent Mail", name: "Sent Mail")).title, "Sent Mail")
    }

    func testSubtitleNamesTheAccountAndUnreadCount() {
        XCTAssertEqual(MobileMailbox.subtitle(accountTitles: ["reader@example.test"], unread: 3), "reader@example.test · 3 unread")
        XCTAssertEqual(MobileMailbox.subtitle(accountTitles: ["a@x", "b@y"], unread: 0), "All accounts")
        XCTAssertEqual(MobileMailbox.subtitle(accountTitles: [], unread: 1), "All accounts · 1 unread")
        // Starred spans every account, so it names none even with one account set up.
        XCTAssertEqual(MobileMailbox.subtitle(accountTitles: ["a@x"], spansAllAccounts: true, unread: 0), "All accounts")
    }

    func testUnreadCountComesFromTheDirectoryNotTheLoadedRows() {
        let a = AccountID("a"), b = AccountID("b")
        let sections = [
            MailboxAccountSection(id: a, title: "A", folders: [
                MailboxFolder(id: "a|INBOX", accountID: a, name: "Inbox", path: "INBOX", role: .inbox, unread: 51),
                MailboxFolder(id: "a|Trash", accountID: a, name: "Trash", path: "Trash", role: .trash, unread: 65),
            ]),
            MailboxAccountSection(id: b, title: "B", folders: [
                MailboxFolder(id: "b|INBOX", accountID: b, name: "Inbox", path: "INBOX", role: .inbox, unread: 317),
            ]),
        ]
        for mailbox in [MobileMailbox.smartInbox, .allInboxes] {
            XCTAssertEqual(mailbox.unreadCount(in: sections), 368, "\(mailbox.title) counts every account's inbox")
        }
        let trash = MobileMailbox.folder(MailFolderRef(accountID: a, path: "trash", name: "Trash", role: .trash))
        XCTAssertEqual(trash.unreadCount(in: sections), 65)
        let gone = MobileMailbox.folder(MailFolderRef(accountID: b, path: "Trash", name: "Trash", role: .trash))
        XCTAssertNil(gone.unreadCount(in: sections), "a folder the directory doesn't list")
        XCTAssertNil(MobileMailbox.allInboxes.unreadCount(in: []), "the directory hasn't loaded")
    }

    func testEmptyStateNamesWhatTheFolderHolds() {
        func folder(_ name: String, _ role: MailboxFolder.Role) -> MobileMailbox {
            .folder(MailFolderRef(accountID: AccountID("a"), path: name, name: name, role: role))
        }
        func empty(_ mailbox: MobileMailbox, unreadOnly: Bool = false, category: String? = nil) -> [String] {
            let state = mailbox.emptyState(unreadOnly: unreadOnly, splitTitle: category)
            return [state.title, state.detail]
        }
        XCTAssertEqual(empty(.allInboxes), ["No Mail", "New messages appear here."])
        XCTAssertEqual(empty(.smartInbox, category: "Updates"), ["You're all done", "Nothing in Updates"])
        XCTAssertEqual(empty(.smartInbox, unreadOnly: true, category: "Updates"), ["You're all done", "Nothing in Updates"])
        XCTAssertEqual(empty(folder("Drafts", .drafts)), ["No Drafts", "Drafts you save appear here."])
        XCTAssertEqual(empty(folder("Sent", .sent)), ["No Sent Mail", "Messages you send appear here."])
        XCTAssertEqual(empty(folder("Archive", .archive)), ["Nothing Done Yet", "Conversations you mark Done appear here."])
        XCTAssertEqual(empty(folder("Spam", .junk)), ["No Junk Mail", "Messages in Spam appear here."])
        XCTAssertEqual(empty(folder("Trash", .trash)), ["Trash Is Empty", "Messages in Trash appear here."])
        XCTAssertEqual(empty(folder("Receipts", .other)), ["No Mail", "Messages in Receipts appear here."])
        XCTAssertEqual(empty(folder("Sent", .sent), unreadOnly: true), ["No Unread Mail", "You're all caught up."])
    }

    func testEmptyStateGlyphMatchesItsWording() {
        func glyph(_ mailbox: MobileMailbox, unreadOnly: Bool = false, category: String? = nil) -> String {
            mailbox.emptyStateGlyph(unreadOnly: unreadOnly, splitTitle: category).systemImage
        }
        func folder(_ role: MailboxFolder.Role) -> MobileMailbox {
            .folder(MailFolderRef(accountID: AccountID("a"), path: "x", name: "x", role: role))
        }
        XCTAssertEqual(glyph(.allInboxes), "tray")
        XCTAssertEqual(glyph(.muted), "bell.slash")
        XCTAssertEqual(glyph(.starred), "star")
        XCTAssertEqual(glyph(folder(.drafts)), "doc.text")
        XCTAssertEqual(glyph(folder(.trash)), "trash")
        // A caught-up list reads as done, whatever the folder.
        XCTAssertEqual(glyph(folder(.sent), unreadOnly: true), "checkmark.circle")
        XCTAssertEqual(glyph(.smartInbox, category: "Updates"), "checkmark.circle")
    }

    func testDeleteInsideTrashIsTheExplicitDeletePermanently() {
        let trash = MobileMailbox.folder(MailFolderRef(accountID: AccountID("a"), path: "Trash", name: "Trash", role: .trash))
        let sent = MobileMailbox.folder(MailFolderRef(accountID: AccountID("a"), path: "Sent", name: "Sent", role: .sent))
        // Only a recognized Trash folder turns Delete into the permanent action, with its title.
        XCTAssertEqual(trash.removalActions(primary: .delete), [.deletePermanently, .archive])
        XCTAssertEqual(trash.removalActions(primary: .archive), [.archive, .deletePermanently])
        XCTAssertEqual(trash.removalTitle(for: .deletePermanently), "Delete Permanently")
        XCTAssertEqual(trash.removalTitle(for: .archive), "Done")
        XCTAssertEqual(sent.removalActions(primary: .delete), [.delete, .archive])
        // A Sync Node runtime never erases: its Trash offers no Delete at all, not one that always fails.
        XCTAssertEqual(trash.removalActions(primary: .delete, offersPermanentDelete: false), [.archive])
        XCTAssertEqual(trash.removalActions(primary: .archive, offersPermanentDelete: false), [.archive])
        XCTAssertEqual(sent.removalActions(primary: .delete, offersPermanentDelete: false), [.delete, .archive])
        XCTAssertEqual(sent.removalTitle(for: .delete), "Delete")
        XCTAssertEqual(MobileMailbox.allInboxes.removalTitle(for: .delete), "Delete")
        XCTAssertEqual(MobileMailbox.smartInbox.removalTitle(for: .archive), "Done")
    }

    func testAConversationOpenedFromOutsideItsListDoesNotActInThatList() {
        let trash = MobileMailbox.folder(MailFolderRef(accountID: AccountID("a"), path: "Trash", name: "Trash", role: .trash))
        // Ask Mail opens an Archive message while Smart Inbox is underneath.
        XCTAssertNil(MobileMailbox.actionList(under: .smartInbox, messageID: "archived", listMessageIDs: ["m1", "m2"]))
        // A notification opens an Inbox message over a Trash list: no Delete Permanently for it.
        XCTAssertNil(MobileMailbox.actionList(under: trash, messageID: "inbox-1", listMessageIDs: ["t1"]))
        XCTAssertEqual(MobileMailbox.actionList(under: trash, messageID: "t1", listMessageIDs: ["t1"]), trash)
        XCTAssertEqual(MobileMailbox.actionList(under: .smartInbox, messageID: "m1", listMessageIDs: ["m1"]), .smartInbox)
        XCTAssertNil(MobileMailbox.actionList(under: nil, messageID: "m1", listMessageIDs: ["m1"]), "Search has no list")
    }

    func testActionsActOnTheShownMailboxCopy() {
        let sent = MobileMailbox.folder(MailFolderRef(accountID: AccountID("a"), path: "[Gmail]/Sent Mail", name: "Sent Mail", role: .sent))
        XCTAssertEqual(sent.shownMailboxPath, "[Gmail]/Sent Mail")
        XCTAssertEqual(MobileMailbox.allInboxes.shownMailboxPath, "INBOX")
        XCTAssertEqual(MobileMailbox.smartInbox.shownMailboxPath, "INBOX")
    }

    func testArchiveIsNotOfferedInsideAnArchiveFolder() {
        let archive = MobileMailbox.folder(MailFolderRef(accountID: AccountID("a"), path: "Archive", name: "Archive", role: .archive))
        let trash = MobileMailbox.folder(MailFolderRef(accountID: AccountID("a"), path: "Trash", name: "Trash", role: .trash))
        XCTAssertEqual(archive.removalActions(primary: .archive), [.delete], "Gmail's primary Archive becomes Delete")
        XCTAssertEqual(archive.removalActions(primary: .delete), [.delete], "the secondary Archive is dropped")
        XCTAssertEqual(trash.removalActions(primary: .delete), [.deletePermanently, .archive])
        XCTAssertEqual(MobileMailbox.allInboxes.removalActions(primary: .archive), [.archive, .delete])
        XCTAssertEqual(MobileMailbox.smartInbox.removalActions(primary: .delete), [.delete, .archive])
    }

    func testNotificationLaunchOpensTheConversationAboveItsMailbox() {
        var navigator = MobileNavigator()
        navigator.adoptLaunchDestination(.smartInbox)
        navigator.reconcile(destination: .smartInbox, route: .reader(messageID: "n1", returnContext: .mailbox(destination: .smartInbox)))
        XCTAssertEqual(navigator.root, .smartInbox)
        XCTAssertEqual(navigator.path, [.conversation(messageID: "n1")])
    }

    func testAccountInboxNotificationLaunchesInAllInboxes() {
        var navigator = MobileNavigator()
        navigator.adoptLaunchDestination(.allInboxes)
        XCTAssertEqual(navigator.root, .allInboxes)
        XCTAssertEqual(navigator.path, [])
        navigator.adoptLaunchDestination(.smartInbox)
        XCTAssertEqual(navigator.root, .allInboxes)
        XCTAssertEqual(navigator.path, [], "only the untouched launch path follows")
    }

    func testTurningSmartInboxOffKeepsUtilitiesAndOnReturnsToIt() {
        var navigator = MobileNavigator(path: [.settings, .settingsDestination(.section(.ai))])
        navigator.applySmartInboxEnabled(false)
        XCTAssertEqual(navigator.root, .allInboxes)
        XCTAssertEqual(navigator.path, [.settings, .settingsDestination(.section(.ai))], "Settings stays open")
        navigator.applySmartInboxEnabled(true)
        XCTAssertEqual(navigator.root, .smartInbox)
    }

    func testTurningSmartInboxOffDropsTheConversationOnly() {
        var navigator = MobileNavigator(path: [.conversation(messageID: "m")])
        navigator.applySmartInboxEnabled(false)
        XCTAssertEqual(navigator.path, [])
    }

    func testAChosenListIsNotReplacedWhenSmartInboxTurnsOn() {
        var navigator = MobileNavigator(root: .starred)
        navigator.applySmartInboxEnabled(false)
        navigator.applySmartInboxEnabled(true)
        XCTAssertEqual(navigator.root, .starred)
    }

    func testBackFromANotificationRestoresTheList() {
        var navigator = MobileNavigator(root: .starred)
        navigator.openForNotification()
        XCTAssertEqual(navigator.root, .allInboxes)
        XCTAssertNil(navigator.takeRootToRestore(), "not while its conversation is open")
        navigator.reconcile(destination: .allInboxes, route: .reader(messageID: "m", returnContext: allInboxesContext))
        XCTAssertNil(navigator.takeRootToRestore())
        _ = navigator.applySystemPath([])
        XCTAssertEqual(navigator.takeRootToRestore(), .starred)
        XCTAssertNil(navigator.takeRootToRestore(), "once")
    }

    func testTheDoneViewOffersNoDone() {
        XCTAssertEqual(MobileMailbox.done.removalActions(primary: .archive), [.delete])
    }
}
