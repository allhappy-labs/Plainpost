import PlainpostCore
@testable import PlainpostUI
import XCTest

final class MobileDrawerModelTests: XCTestCase {
    private func account(_ id: String, roles: [MailboxFolder.Role], others: [String] = []) -> MailboxAccountSection {
        let a = AccountID(id)
        let folders = roles.map { role in
            MailboxFolder(id: "\(id)|\(role)", accountID: a, name: "\(role)", path: "\(role)", role: role, unread: 0)
        } + others.map { MailboxFolder(id: "\(id)|\($0)", accountID: a, name: $0, path: $0, role: .other, unread: 0) }
        return MailboxAccountSection(id: a, title: id, folders: folders)
    }

    private let allRoles: [MailboxFolder.Role] = [.inbox, .drafts, .sent, .archive, .junk, .trash]

    func testDrawerOrderMatchesSpec() {
        let model = MobileDrawerModel(.init(
            accounts: [account("a", roles: allRoles)], showsScheduled: true
        ))
        XCTAssertEqual(model.mailboxes.map(\.title), ["Inbox", "Starred", "Drafts", "Sent", "Done", "Reminders", "Scheduled", "Muted", "Spam", "Trash"])
        XCTAssertEqual(model.footer.map(\.title), ["Agent Approvals", "Settings"])
    }

    /// Agent Approvals reads the same on both apps: the iPhone drawer row, the Mac drawer row
    /// (its destination) and the command, with one symbol and one empty state.
    func testAgentApprovalsReadsTheSameOnBothApps() {
        let phone = MobileDrawerModel(.init()).footer.first { $0.id == "approvals" }
        XCTAssertEqual(phone?.title, ApprovalsCopy.title)
        XCTAssertEqual(phone?.systemImage, ApprovalsCopy.systemImage)
        XCTAssertEqual(PlainpostDestination.approvalQueue.title, "Agent Approvals")
        XCTAssertEqual(PlainpostDestination.approvalQueue.systemImage, ApprovalsCopy.systemImage)
        XCTAssertEqual(ApprovalsCopy.emptyMessage, "When an agent asks to send an email, it waits here until you send or decline it.")
    }

    func testAllAccountsGroupsFoldersPerAccount() {
        let model = MobileDrawerModel(.init(
            accounts: [account("a", roles: allRoles, others: ["Work"]), account("b", roles: allRoles)]
        ))
        XCTAssertEqual(model.folders.map(\.title), ["a", "b"])
        XCTAssertEqual(model.folders[0].rows.count, 7, "every folder, in its account's group")
        XCTAssertFalse(model.mailboxes.map(\.title).contains("Sent"), "no one account's folder to open")
        XCTAssertFalse(model.mailboxes.map(\.title).contains("Trash"))
    }

    func testOneAccountShowsOnlyItsFolders() {
        let model = MobileDrawerModel(.init(
            scope: .account(AccountID("b")),
            accounts: [account("a", roles: allRoles, others: ["Work"]), account("b", roles: allRoles, others: ["Home"])]
        ))
        XCTAssertEqual(model.folders.map(\.title), [nil])
        XCTAssertEqual(model.folders[0].rows.map(\.title), ["Home"])
        guard case let .mailbox(.folder(sent)) = model.mailboxes.first(where: { $0.title == "Sent" })?.target else {
            return XCTFail("Sent opens the account's folder")
        }
        XCTAssertEqual(sent.accountID, AccountID("b"))
    }

    func testInboxIsTheSmartListOnlyWithAISorting() {
        XCTAssertEqual(MobileDrawerModel(.init(showsSmartInbox: true)).mailboxes[0].target, .mailbox(.smartInbox))
        XCTAssertEqual(MobileDrawerModel(.init(showsSmartInbox: false)).mailboxes[0].target, .mailbox(.allInboxes))
    }

    func testSavedDraftsShowWithoutADraftsFolder() {
        let none = MobileDrawerModel(.init(accounts: [account("a", roles: [.inbox])], savedDraftCount: 0))
        XCTAssertFalse(none.mailboxes.map(\.title).contains("Drafts"))
        let saved = MobileDrawerModel(.init(accounts: [account("a", roles: [.inbox])], savedDraftCount: 2, notSentCount: 1))
        XCTAssertEqual(saved.mailboxes.first { $0.title == "Drafts" }?.target, .route(.savedDrafts(notSentOnly: false)))
        XCTAssertEqual(saved.mailboxes.first { $0.title == "Not Sent" }?.target, .route(.savedDrafts(notSentOnly: true)))
    }

    /// Auto Labels on the iPhone follow the Mac's rule: Smart Inbox labels in the scope, by title.
    func testAutoLabelsAreTheScopesSmartLabelsByTitle() {
        func label(_ id: String, _ title: String, smart: Bool = true, scope: MailLabelScope = .allAccounts) -> MailLabelDefinition {
            MailLabelDefinition(id: id, title: title, description: "d", isSmartInboxEnabled: smart, scope: scope,
                                createdAt: Date(timeIntervalSince1970: 0), updatedAt: Date(timeIntervalSince1970: 0))
        }
        let labels = [label("z", "Zoo"), label("m", "Manual", smart: false), label("a", "Alpha"),
                      label("o", "Other", scope: .account(AccountID("other")))]
        let model = MobileDrawerModel(.init(scope: .account(AccountID("a")), accounts: [account("a", roles: allRoles)], labels: labels))
        XCTAssertEqual(model.autoLabels.map(\.title), ["Alpha", "Zoo"])
        XCTAssertEqual(model.autoLabels.first?.target, .mailbox(.label(id: "a", title: "Alpha")))
        XCTAssertEqual(model.autoLabels.first?.accessibilityIdentifier, "mailboxes.row.label.a")
    }
}

