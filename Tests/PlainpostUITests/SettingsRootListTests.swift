import Foundation
import SwiftUI
import XCTest
#if os(macOS)
import AppKit
#endif
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
@testable import PlainpostUI

final class SettingsRootListTests: XCTestCase {
    func testDirectAccountRowsNameTheProviderAndFlagReauthorization() {
        let gmail = Account(id: AccountID("a1"), displayName: "Ada", email: EmailAddress("ada@gmail.com"),
                            username: "ada@gmail.com", sentMailbox: "Sent",
                            imapHost: "imap.gmail.com", imapPort: 993, smtpHost: "smtp.gmail.com", smtpPort: 587)
        let other = Account(id: AccountID("a2"), displayName: "Work", email: EmailAddress("me@work.test"),
                            username: "me", sentMailbox: "Sent",
                            imapHost: "mail.work.test", imapPort: 993, smtpHost: "mail.work.test", smtpPort: 587)
        let rows = SettingsAccountRow.rows(
            directAccounts: [gmail, other],
            needsReauthorization: { $0 == AccountID("a1") },
            authenticationMethod: { $0 == AccountID("a1") ? .googleOAuth : .password },
            nodeAccounts: []
        )
        XCTAssertEqual(rows.map(\.title), ["ada@gmail.com", "me@work.test"])
        XCTAssertEqual(rows.map(\.subtitle), ["Gmail", "work.test"])
        XCTAssertEqual(rows.map(\.needsAttention), [true, false])
        XCTAssertEqual(rows.first?.destination, .account(AccountID("a1")))
        XCTAssertEqual(rows.map(\.accessibilityIdentifier), ["settings.account.a1", "settings.account.a2"])
    }

    func testNodeAccountsReplaceDirectRowsAndShowTheirState() {
        let node = NodeMailAccount.fixture(providerIdentity: "grace@example.test", state: .authenticationRequired)
        let direct = Account(id: AccountID("a1"), displayName: "Ada", email: EmailAddress("ada@gmail.com"),
                             imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
        let rows = SettingsAccountRow.rows(directAccounts: [direct], needsReauthorization: { _ in false },
                                           authenticationMethod: { _ in nil }, nodeAccounts: [node])
        XCTAssertEqual(rows.map(\.title), ["grace@example.test"])
        XCTAssertEqual(rows.map(\.subtitle), ["Via Plainpost Sync"])
        XCTAssertEqual(rows.map(\.needsAttention), [true])
        XCTAssertEqual(rows.first?.destination, .nodeAccount(node.logicalMailboxID))
        XCTAssertEqual(rows.first?.accessibilityIdentifier, "settings.node-account.grace@example.test")
    }

    /// On a hosted Node the rows say Plainpost Sync (P1-6 Task 11b).
    func testNodeAccountRowsNamePlainpostSyncOnAHostedNode() {
        let node = NodeMailAccount.fixture(providerIdentity: "grace@example.test", state: .ready)
        NodeWordingStore.shared.wording = .hosted
        defer { NodeWordingStore.shared.wording = .selfHost }
        let rows = SettingsAccountRow.rows(directAccounts: [], needsReauthorization: { _ in false },
                                           authenticationMethod: { _ in nil }, nodeAccounts: [node])
        XCTAssertEqual(rows.map(\.subtitle), ["Via Plainpost Sync"])
    }

    /// A password account's row names its provider when Plainpost knows the host, or else its
    /// address's domain; never "IMAP" (spec §6.2).
    func testPasswordAccountRowShowsProviderOrDomain() {
        let fastmail = Account(id: AccountID("f"), displayName: "F", email: EmailAddress("f@mydomain.test"),
                               imapHost: "imap.fastmail.com", smtpHost: "smtp.fastmail.com")
        let purely = Account(id: AccountID("p"), displayName: "P", email: EmailAddress("p@olhapi.test"),
                             imapHost: "imap.purelymail.com", smtpHost: "smtp.purelymail.com")
        let own = Account(id: AccountID("o"), displayName: "Work", email: EmailAddress("me@Work.Example.test"),
                          imapHost: "mail.example.test", smtpHost: "mail.example.test")
        XCTAssertEqual(SettingsAccountRow.providerName(fastmail, method: .password), "Fastmail")
        XCTAssertEqual(SettingsAccountRow.providerName(purely, method: .password), "Purelymail")
        XCTAssertEqual(SettingsAccountRow.providerName(own, method: .password), "work.example.test")
        let rows = SettingsAccountRow.rows(directAccounts: [fastmail, purely, own], needsReauthorization: { _ in false },
                                           authenticationMethod: { _ in .password }, nodeAccounts: [])
        XCTAssertFalse(rows.contains { $0.subtitle.contains("IMAP") }, rows.map(\.subtitle).description)
    }

    /// A Node account's header names its provider from its address; never "IMAP".
    func testNodeAccountProviderNameComesFromTheAddress() {
        func name(_ identity: String, kind: String = "generic") -> String {
            SettingsAccountRow.providerName(nodeAccount: NodeMailAccount(
                logicalMailboxID: LogicalMailboxID(rawValue: Data(repeating: 0x41, count: 32))!, providerIdentity: identity, providerKind: kind,
                isPrimary: true, state: .ready, mailboxes: []))
        }
        XCTAssertEqual(name("g@company.test", kind: "gmail"), "Gmail")
        XCTAssertEqual(name("a@fastmail.com"), "Fastmail")
        XCTAssertEqual(name("me@Work.Example.test"), "work.example.test")
    }

    func testProviderNamesCoverMicrosoftAndICloud() {
        let outlook = Account(id: AccountID("m"), displayName: "M", email: EmailAddress("m@outlook.com"),
                              imapHost: "outlook.office365.com", smtpHost: "smtp.office365.com")
        let custom = Account(id: AccountID("c"), displayName: "C", email: EmailAddress("c@corp.test"),
                             imapHost: "imap.corp.test", smtpHost: "smtp.corp.test")
        let icloud = Account(id: AccountID("i"), displayName: "I", email: EmailAddress("i@icloud.com"),
                             imapHost: "imap.mail.me.com", smtpHost: "smtp.mail.me.com")
        XCTAssertEqual(SettingsAccountRow.providerName(outlook, method: .password), "Microsoft")
        XCTAssertEqual(SettingsAccountRow.providerName(custom, method: .microsoftOAuth), "Microsoft")
        XCTAssertEqual(SettingsAccountRow.providerName(icloud, method: .password), "iCloud")
    }

    // MARK: Selection reconciliation

    private func directRows(_ ids: [String]) -> [SettingsAccountRow] {
        SettingsAccountRow.rows(
            directAccounts: ids.map {
                Account(id: AccountID($0), displayName: $0, email: EmailAddress("\($0)@example.test"),
                        imapHost: "imap.example.test", smtpHost: "smtp.example.test")
            },
            needsReauthorization: { _ in false },
            authenticationMethod: { _ in .password },
            nodeAccounts: []
        )
    }

    func testReconciliationReplacesARemovedAccountWithTheFirstRemainingOne() {
        XCTAssertEqual(
            SettingsAccountRow.reconciledDestination(current: .account(AccountID("gone")), rows: directRows(["a1", "a2"])),
            .account(AccountID("a1"))
        )
        XCTAssertEqual(
            SettingsAccountRow.reconciledDestination(current: .account(AccountID("gone")), rows: []),
            .section(.accounts)
        )
        let node = NodeMailAccount.fixture(providerIdentity: "grace@example.test")
        XCTAssertEqual(
            SettingsAccountRow.reconciledDestination(current: .nodeAccount(node.logicalMailboxID), rows: directRows(["a1"])),
            .account(AccountID("a1"))
        )
    }

    func testReconciliationFillsAnEmptySelection() {
        XCTAssertEqual(SettingsAccountRow.reconciledDestination(current: nil, rows: directRows(["a1"])), .account(AccountID("a1")))
        XCTAssertEqual(SettingsAccountRow.reconciledDestination(current: nil, rows: []), .section(.accounts))
    }

    func testReconciliationKeepsAStillListedAccountAndAnySection() {
        let rows = directRows(["a1", "a2"])
        XCTAssertEqual(SettingsAccountRow.reconciledDestination(current: .account(AccountID("a2")), rows: rows), .account(AccountID("a2")))
        XCTAssertEqual(SettingsAccountRow.reconciledDestination(current: .section(.privacy), rows: []), .section(.privacy))
        XCTAssertEqual(SettingsAccountRow.reconciledDestination(current: .section(.accounts), rows: rows), .section(.accounts))
    }

    func testReconciliationPromotesADefaultAddAccountOnlyWhenAsked() {
        let rows = directRows(["a1"])
        XCTAssertEqual(
            SettingsAccountRow.reconciledDestination(current: .section(.accounts), rows: rows, promotingAddAccount: true),
            .account(AccountID("a1"))
        )
        XCTAssertEqual(
            SettingsAccountRow.reconciledDestination(current: .section(.accounts), rows: [], promotingAddAccount: true),
            .section(.accounts)
        )
        XCTAssertEqual(
            SettingsAccountRow.reconciledDestination(current: .section(.privacy), rows: rows, promotingAddAccount: true),
            .section(.privacy)
        )
    }

    // MARK: Navigation style

    /// Only the iPhone stack (which registers a `MobileRoute` destination) may push. The Mac
    /// sidebar and the iPad split column have no `MobileRoute` handler, so pushed rows there
    /// would be dead; they must drive the selection binding.
    func testOnlyTheIPhoneListPushesRoutesEveryOtherRootListDrivesSelection() throws {
        let selectionCallers = [
            "Sources/PlainpostUI/PlainpostRootView.swift",
            "Sources/PlainpostUI/PlainpostSettingsViews.swift",
        ]
        for path in selectionCallers {
            let source = try Self.source(path)
            let lists = source.components(separatedBy: "SettingsRootList(").count - 1
            XCTAssertGreaterThan(lists, 0, path)
            XCTAssertEqual(source.components(separatedBy: "navigation: .selection").count - 1, lists, path)
            XCTAssertFalse(source.contains("navigation: .push"), path)
        }
        let mobile = try Self.source("Sources/PlainpostUI/Mobile/MobileSettingsScreens.swift")
        XCTAssertTrue(mobile.contains("navigation: .push"))
        XCTAssertFalse(mobile.contains("navigation: .selection"))
        let rootList = try Self.source("Sources/PlainpostUI/Settings/SettingsRootList.swift")
        XCTAssertFalse(rootList.contains("#if os(macOS)"), "Row navigation must follow `navigation`, not the platform.")
        XCTAssertEqual(rootList.components(separatedBy: "NavigationLink(value: MobileRoute").count - 1, 1, "Only the .push branch pushes a route.")
    }

    /// An account page is titled by the account's name, with its address and provider under
    /// it; with no name of its own, by its address.
    func testAccountHeadingNamesTheAccountNotItsAddress() {
        XCTAssertEqual(
            SettingsAccountHeading(name: "Personal", email: "sam@rivera.example", provider: "rivera.example"),
            SettingsAccountHeading(title: "Personal", subtitle: "sam@rivera.example · rivera.example")
        )
        XCTAssertEqual(
            SettingsAccountHeading(name: "  ", email: "sam@rivera.example", provider: "Gmail"),
            SettingsAccountHeading(title: "sam@rivera.example", subtitle: "Gmail")
        )
        XCTAssertEqual(
            SettingsAccountHeading(name: "Sam@Rivera.example", email: "sam@rivera.example", provider: "Gmail"),
            SettingsAccountHeading(title: "sam@rivera.example", subtitle: "Gmail")
        )
        XCTAssertEqual(
            SettingsAccountHeading(name: "Work", email: "sam@work.example", provider: ""),
            SettingsAccountHeading(title: "Work", subtitle: "sam@work.example")
        )
    }

    #if os(macOS)
    /// The Mac's General page leads the Mail group; it holds the After marking Done setting.
    func testGeneralPageLeadsTheMailGroupOnMac() {
        XCTAssertEqual(PlainpostSettingsSection.general.title, "General")
        XCTAssertEqual(PlainpostSettingsSection.general.systemImage, "gearshape")
        XCTAssertEqual(PlainpostSettingsGroup.mail.sections.first, .general)
        XCTAssertEqual(SettingsRootList.identifier(.general), "settings.section.general")
    }

    /// Every page has a sidebar row, in order, each tagged with its page; only the account
    /// rows carry a subtitle.
    @MainActor
    func testMacSidebarListsEveryPageInOrder() {
        let rows = directRows(["a", "b"])
        let list = SettingsRootList(selection: .constant(nil), accountRows: rows, navigation: .selection)
        let items = list.sidebarGroups.flatMap(\.items)
        let expected: [PlainpostSettingsDestination] = rows.map(\.destination) + [.section(.accounts)]
            + PlainpostSettingsGroup.allCases.flatMap { $0.sections.map { .section($0) } }
        XCTAssertEqual(items.map(\.destination), expected)
        XCTAssertEqual(items.filter { $0.subtitle != nil }.map(\.destination), rows.map(\.destination))
        XCTAssertEqual(list.sidebarGroups.compactMap(\.title), ["Accounts", "Mail", "Plainpost"])
    }

    func testMacSidebarArrowKeysMoveAndClamp() {
        let all: [PlainpostSettingsDestination] = [.section(.general), .section(.inbox), .section(.ai)]
        XCTAssertEqual(SettingsSidebar.destination(from: .section(.general), by: 1, in: all), .section(.inbox))
        XCTAssertEqual(SettingsSidebar.destination(from: .section(.general), by: -1, in: all), .section(.general))
        XCTAssertEqual(SettingsSidebar.destination(from: .section(.ai), by: 1, in: all), .section(.ai))
        XCTAssertEqual(SettingsSidebar.destination(from: nil, by: 1, in: all), .section(.general))
        XCTAssertEqual(SettingsSidebar.destination(from: nil, by: -1, in: all), .section(.ai))
        XCTAssertNil(SettingsSidebar.destination(from: nil, by: 1, in: []))
    }

    #endif

    private static func source(_ relativePath: String) throws -> String {
        let root = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent()
        return try String(contentsOf: root.appendingPathComponent(relativePath), encoding: .utf8)
    }
}

private extension NodeMailAccount {
    static func fixture(
        providerIdentity: String,
        state: NodeSyncMailAccountState = .ready
    ) -> NodeMailAccount {
        NodeMailAccount(
            logicalMailboxID: LogicalMailboxID(rawValue: Data(repeating: 0x41, count: 32))!,
            providerIdentity: providerIdentity,
            providerKind: "gmail",
            isPrimary: true,
            state: state,
            mailboxes: []
        )
    }
}
