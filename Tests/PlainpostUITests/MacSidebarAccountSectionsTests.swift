import XCTest
import PlainpostCore
@testable import PlainpostUI
#if os(macOS)
import AppKit
import SwiftUI

/// The sidebar (the iPad's; the Mac drawer is `MailDrawerList`) lists each account's folders
/// after the shared sections, so one account's mail is a click away; All Inboxes stays the
/// combined view. The Mac drawer groups the same accounts under All accounts.
@MainActor
final class MacSidebarAccountSectionsTests: XCTestCase {
    private func account(_ id: String, _ name: String) -> Account {
        Account(id: AccountID(id), displayName: name, email: EmailAddress("\(id)@example.com"),
                imapHost: "imap.example.com", smtpHost: "smtp.example.com")
    }

    private func sections(_ accounts: [Account]) -> [MailboxAccountSection] {
        MailboxDirectoryModel.sections(
            accounts: accounts,
            mailboxes: accounts.flatMap { account in
                [
                    Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id,
                            name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
                    Mailbox(id: MailboxID("\(account.id.rawValue)-archive"), accountID: account.id,
                            name: "Archive", path: "Archive", specialUse: "\\Archive"),
                ]
            },
            unreadCounts: [:]
        )
    }

    private func host(_ sections: [MailboxAccountSection], openFolder: @escaping (MailFolderRef) -> Void = { _ in }) -> AcceptanceHost {
        AcceptanceHost(
            PlainpostSidebar(
                selection: .constant(.allInboxes),
                viewModel: .designPreview(),
                smartInboxActivity: nil,
                smartInboxActivityActionInFlight: false,
                smartInboxActivityActionMessage: nil,
                pauseSmartInbox: { _ in },
                resumeSmartInbox: { _ in },
                accountSections: sections,
                openFolder: openFolder
            ),
            size: NSSize(width: 280, height: 1100)
        )
    }

    // The headless host exposes no outline rows, so the rows the sidebar lists are checked
    // through the same helper the view builds them from.

    func testTwoAccountsShowASectionEachWithTheirFolders() {
        let listed = PlainpostSidebar.listedAccountSections(sections([account("home", "Home"), account("work", "Work")]))
        XCTAssertEqual(listed.map(\.id), [AccountID("home"), AccountID("work")])
        XCTAssertEqual(listed.map(\.title), ["Home", "Work"])
        XCTAssertEqual(listed.last?.folders.map(\.id), ["work|INBOX", "work|Archive"])
    }

    func testASectionCarriesItsAccountsStatus() {
        var listed = sections([account("home", "Home"), account("work", "Work")])
        listed[1].status = .syncNodeUnreachable
        XCTAssertEqual(PlainpostSidebar.listedAccountSections(listed).map(\.status), [.ok, .syncNodeUnreachable])
        XCTAssertEqual(AccountSyncStatus.syncNodeUnreachable.message, "Plainpost Sync unreachable")
    }

    func testOneAccountShowsNoAccountSections() {
        XCTAssertTrue(PlainpostSidebar.listedAccountSections(sections([account("home", "Home")])).isEmpty)
    }

    /// Under All accounts the Mac drawer has one collapsible group for each account the
    /// sidebar lists, with the same folders, and none for a single account.
    func testMacDrawerGroupsTheSameAccounts() {
        for accounts in [[account("home", "Home"), account("work", "Work")], [account("home", "Home")]] {
            let directory = sections(accounts)
            let groups = MailDrawerModel.sections(
                scope: .all, accounts: directory, unreadCounts: SidebarUnreadCounts(rows: []),
                showsSmartInbox: true, showsNodeMailboxes: false
            ).filter(\.isCollapsible)
            let listed = PlainpostSidebar.listedAccountSections(directory)
            XCTAssertEqual(groups.map(\.accountID), listed.map(\.id))
            XCTAssertEqual(groups.map(\.title), listed.map(\.title))
            XCTAssertEqual(groups.map { $0.rows.map(\.title) }, listed.map { $0.folders.map(\.name) })
        }
    }

    func testFooterSaysMailStaysOnThisDeviceWithTheAccountCount() async throws {
        let host = host(sections([account("home", "Home"), account("work", "Work")]))
        defer { host.close() }
        let footer = await host.waitFor { elements in
            let texts = elements.flatMap(HostedAX.texts)
            return texts.contains("Mail stays on this device") && texts.contains("2 accounts")
        }
        XCTAssertTrue(footer, host.axDump().joined(separator: "\n"))
    }

    func testChoosingAFolderOpensIt() {
        var opened: [MailFolderRef] = []
        let folder = MailFolderRef(accountID: AccountID("work"), path: "INBOX", name: "Inbox", role: .inbox)
        var destination = PlainpostDestination.smartInbox
        PlainpostSidebarItem.folder(folder).apply(selectDestination: { destination = $0 }, openFolder: { opened.append($0) })
        XCTAssertEqual(opened, [folder])
        XCTAssertEqual(destination, .smartInbox)
        PlainpostSidebarItem.destination(.sent).apply(selectDestination: { destination = $0 }, openFolder: { opened.append($0) })
        XCTAssertEqual(destination, .sent)
        XCTAssertEqual(
            PlainpostSidebarItem.current(destination: .allInboxes, folder: folder), .folder(folder),
            "an open folder is the sidebar's selection"
        )
        XCTAssertEqual(PlainpostSidebarItem.current(destination: .sent, folder: nil), .destination(.sent))
    }

    func testChoosingStarredOpensIt() {
        var starred = 0
        PlainpostSidebarItem.starred.apply(selectDestination: { _ in XCTFail("not a destination") },
                                           openFolder: { _ in XCTFail("not a folder") }, openStarred: { starred += 1 })
        XCTAssertEqual(starred, 1)
        XCTAssertEqual(PlainpostSidebarItem.current(destination: .allInboxes, folder: nil, starred: true), .starred,
                       "Starred is the sidebar's selection while the list shows it")
    }

    /// The Mac drawer's row under an account that can't sync opens that account's settings page,
    /// as the iPhone drawer's does, under the shared id `mailboxes.account-settings.<id>`.
    func testDrawerAccountSettingsRowOpensTheAccountsPage() async throws {
        var directory = sections([account("home", "Home"), account("work", "Work")])
        directory[1].status = .syncNodeUnreachable
        let requests = SettingsSectionRequests.shared
        _ = requests.take()
        let host = AcceptanceHost(
            MailDrawerList(
                scope: .all, accounts: directory,
                sections: MailDrawerModel.sections(scope: .all, accounts: directory, unreadCounts: SidebarUnreadCounts(rows: []),
                                                   showsSmartInbox: true, showsNodeMailboxes: false),
                selection: nil, selectScope: { _ in }, select: { _ in }
            ),
            size: NSSize(width: 280, height: 900)
        )
        defer { host.close() }
        let id = "mailboxes.account-settings.work"
        let shown = await host.waitFor { elements in elements.contains { HostedAX.identifier($0) == id } }
        XCTAssertTrue(shown, host.axDump().joined(separator: "\n"))
        XCTAssertNil(host.element(identifier: "mailboxes.account-settings.home"), "an account that syncs has no row")
        try await host.press(identifier: id)
        XCTAssertEqual(requests.take(), .account(AccountID("work")))
    }
}
#endif
