import PlainpostCore
@testable import PlainpostUI
import XCTest

/// What the iPhone's list says and marks, in the words every platform uses.
final class MobileRowModelTests: XCTestCase {
    func testArchiveStatusIsDoneOnEveryPlatform() {
        XCTAssertEqual(InboxMailAction.archive.statusMessage, "Done")
        XCTAssertEqual(MailRemovalPolicy.title(for: .archive), "Done")
        XCTAssertEqual(PlainpostDestination.archive.title, "Done")
    }

    func testEmptySplitCopy() {
        let state = MobileMailbox.allInboxes.emptyState(unreadOnly: false, splitTitle: "Newsletters")
        XCTAssertEqual(state.title, "You're all done")
        XCTAssertEqual(state.detail, "Nothing in Newsletters")
    }

    func testAnEmptyDoneFolderSaysDone() {
        let folder = MailFolderRef(accountID: AccountID("a"), path: "Archive", name: "Archive", role: .archive)
        let state = MobileMailbox.folder(folder).emptyState(unreadOnly: false, splitTitle: nil)
        XCTAssertEqual(state.title, "Nothing Done Yet")
        XCTAssertEqual(state.detail, "Conversations you mark Done appear here.")
    }
}

/// When the bottom nav shows, and what the Search tab leaves behind.
final class MobileShellTabTests: XCTestCase {
    func testNavShowsOnRootsOnly() {
        XCTAssertTrue(MobileNavigator().showsBottomNav(tab: .mail))
        XCTAssertTrue(MobileNavigator(path: [.search]).showsBottomNav(tab: .search))
        XCTAssertTrue(MobileNavigator(path: [.settings]).showsBottomNav(tab: .calendar), "Calendar is its own stack")
        XCTAssertFalse(MobileNavigator(path: [.settings]).showsBottomNav(tab: .mail))
    }

    func testConversationHidesNav() {
        XCTAssertFalse(MobileNavigator(path: [.conversation(messageID: "m")]).showsBottomNav(tab: .mail))
        XCTAssertFalse(MobileNavigator(path: [.search, .conversation(messageID: "m")]).showsBottomNav(tab: .search))
    }

    func testSearchTabPopsBackToTheList() {
        var navigator = MobileNavigator(root: .starred)
        navigator.openSearch()
        XCTAssertEqual(navigator.mailStackTab, .search)
        XCTAssertEqual(navigator.applySystemPath([]), [.closeSearch, .showMailbox(.starred)])
        XCTAssertEqual(navigator.mailStackTab, .mail)
        XCTAssertEqual(navigator.root, .starred, "the root can't be popped")
    }
}
