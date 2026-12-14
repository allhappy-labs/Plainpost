import PlainpostCore
@testable import PlainpostUI
import XCTest

final class MailTriageActionTests: XCTestCase {
    private func context(
        unread: Bool = false, flagged: Bool = false, mutations: Bool = true, permanent: Bool = true,
        role: MailboxFolder.Role? = nil
    ) -> MailActionContext {
        MailActionContext(isUnread: unread, isFlagged: flagged, allowsMutations: mutations, offersPermanentDelete: permanent,
                            folderRole: role, primaryRemoval: .archive)
    }

    func testDoneOnAnArchiveRowIsNotDone() {
        let done = MailTriageAction.done.resolve(in: context())
        XCTAssertEqual(done?.title, "Done")
        XCTAssertEqual(done?.mail, .archive)
        let notDone = MailTriageAction.done.resolve(in: context(role: .archive))
        XCTAssertEqual(notDone?.title, "Not done")
        XCTAssertNil(notDone?.mail, "the host knows the account's Inbox")
    }

    func testTrashOnNodeTrashIsAbsent() {
        XCTAssertNil(MailTriageAction.trash.resolve(in: context(permanent: false, role: .trash)))
    }

    func testTrashInTrashIsDeletePermanently() {
        let erase = MailTriageAction.trash.resolve(in: context(role: .trash))
        XCTAssertEqual(erase?.title, "Delete Permanently")
        XCTAssertEqual(erase?.mail, .deletePermanently)
        XCTAssertEqual(MailTriageAction.trash.resolve(in: context())?.mail, .delete)
    }

    func testReadOnlyHasNoActions() {
        for action in MailTriageAction.allCases {
            XCTAssertNil(action.resolve(in: context(mutations: false)), "\(action)")
        }
    }

    func testStarAndUnreadToggleTitles() {
        XCTAssertEqual(MailTriageAction.star.resolve(in: context())?.title, "Star")
        XCTAssertEqual(MailTriageAction.star.resolve(in: context(flagged: true))?.title, "Unstar")
        XCTAssertEqual(MailTriageAction.star.resolve(in: context(flagged: true))?.mail, .unflag)
        XCTAssertEqual(MailTriageAction.markUnread.resolve(in: context())?.title, "Mark Unread")
        XCTAssertEqual(MailTriageAction.markUnread.resolve(in: context(unread: true))?.title, "Mark Read")
        XCTAssertEqual(MailTriageAction.markUnread.resolve(in: context(unread: true))?.mail, .markRead)
    }
}
