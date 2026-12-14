#if os(macOS)
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// "Auto Labels ✦" in the drawer, and G L.
@MainActor
final class AutoLabelsDrawerTests: XCTestCase {
    private let account = AccountID("a1")

    private func label(_ id: String, _ title: String, smart: Bool = true, scope: MailLabelScope = .allAccounts) -> MailLabelDefinition {
        MailLabelDefinition(
            id: id, title: title, description: "d", isSmartInboxEnabled: smart, scope: scope,
            createdAt: Date(timeIntervalSince1970: 0), updatedAt: Date(timeIntervalSince1970: 0)
        )
    }

    private func section(scope: MailAccountScope, labels: [MailLabelDefinition]) -> MailDrawerSection? {
        MailDrawerModel.sections(
            scope: scope, accounts: [], unreadCounts: SidebarUnreadCounts(rows: []), showsSmartInbox: true,
            showsNodeMailboxes: false, labels: labels
        ).first { $0.id == MailDrawerModel.autoLabelsSectionID }
    }

    func testDrawerListsSmartLabelsInScope() throws {
        let labels = [
            label("n", "News"), label("m", "marketing"), label("off", "Manual", smart: false),
            label("mine", "Bills", scope: .account(account)), label("theirs", "Other", scope: .account(AccountID("a2"))),
        ]
        let all = try XCTUnwrap(section(scope: .all, labels: labels))
        XCTAssertEqual(all.title, "Auto Labels")
        XCTAssertEqual(all.titleSymbol, "sparkles", "the AI's sparkle as an icon, not a ✦ text glyph")
        XCTAssertEqual(all.rows.map(\.title), ["Bills", "marketing", "News", "Other"], "by title, every account's")
        XCTAssertEqual(all.rows.first?.item, .label(id: "mine"))
        XCTAssertEqual(all.rows.first?.id, "label.mine")
        let scoped = try XCTUnwrap(section(scope: .account(account), labels: labels))
        XCTAssertEqual(scoped.rows.map(\.title), ["Bills", "marketing", "News"], "the account's and every account's")
    }

    func testNoSmartLabelsNoSection() {
        XCTAssertNil(section(scope: .all, labels: [label("off", "Manual", smart: false)]))
        XCTAssertNil(section(scope: .all, labels: []))
    }

    func testTheListShowsItsRowAsSelected() {
        XCTAssertEqual(
            MailDrawerModel.selection(destination: .allInboxes, rowsSource: .label("n", nil)),
            .label(id: "n")
        )
    }

    func testOpeningALabelNarrowsAllInboxes() {
        let session = MailSession.preview()
        session.mailbox.openLabel("n", accountID: account)
        XCTAssertEqual(session.mailbox.selectedRowsSource, .label("n", account))
        XCTAssertEqual(session.mailbox.shownLabelID, "n")
        XCTAssertEqual(session.mailbox.selectedDestination, .allInboxes)
    }

    /// A label's list holds Done mail too: Done doesn't take a row off it. Trash does.
    func testDoneKeepsTheRowTrashRemovesIt() {
        XCTAssertFalse(FolderRowsModel.mutedHidesRow(after: .archive))
        XCTAssertTrue(FolderRowsModel.mutedHidesRow(after: .delete))
    }

    func testGLOpensGoToLabelCommands() throws {
        var map = MailKeyMap()
        let guards = MailKeyGuards(
            keyWindowIsMailWindow: true, firstResponderIsText: false, firstResponderInWebView: false,
            hasSheet: false, paletteOpen: false, voiceOverRunning: false)
        let start = Date(timeIntervalSince1970: 0)
        _ = map.resolve(MailKeyEvent(characters: "g", modifiers: [], isRepeat: false, specialKey: nil),
                        focus: .list, guards: guards, isSendPending: false, now: start)
        let outcome = map.resolve(MailKeyEvent(characters: "l", modifiers: [], isRepeat: false, specialKey: nil),
                                  focus: .list, guards: guards, isSendPending: false, now: start)
        XCTAssertEqual(outcome, .command(.go(.labelPicker)))

        let model = CommandCenterViewModel.preview()
        model.context = CommandContext(
            hasConversation: false, selectionCount: 0, accounts: [], smartInboxEnabled: true,
            labels: [CommandLabel(id: "n", title: "News"), CommandLabel(id: "m", title: "Marketing")]
        )
        model.open(query: CommandRegistry.labelPickerQuery)
        XCTAssertEqual(model.query, CommandRegistry.labelPickerQuery)
        let ids = model.filteredCommands.map(\.id)
        XCTAssertTrue(ids.contains("goto.label.n"), "\(ids)")
        XCTAssertTrue(ids.contains("goto.label.m"), "\(ids)")
        XCTAssertTrue(ids.first?.hasPrefix("goto.label.") == true, "\(ids)")
        XCTAssertEqual(CommandRegistry.action(forID: "goto.label.n"), .goToLabel("n"))
    }

    func testNoLabelsDestinationLeft() throws {
        var url = URL(fileURLWithPath: #filePath)
        while url.lastPathComponent != "Tests" { url.deleteLastPathComponent() }
        let source = try String(
            contentsOf: url.deletingLastPathComponent().appendingPathComponent("Sources/PlainpostUI/PlainpostDesignModels.swift"),
            encoding: .utf8
        )
        XCTAssertFalse(source.contains("case labels"))
    }

    func testLabelMailboxFromANodeSnapshot() {
        func message(_ id: String, thread: String, labels: [String], path: String = "INBOX", at time: TimeInterval) -> MessageSummary {
            MessageSummary(
                id: MessageID(id), threadID: ThreadID(thread), from: EmailAddress("x@x.example"), subject: "S", preview: "P",
                body: "", smartCategory: .personal, labels: labels, isSeen: true, sentAt: Date(timeIntervalSince1970: time)
            ).withMailboxPath(path)
        }
        let rows = LabelMailbox.rows(from: [
            message("old", thread: "t1", labels: ["News"], at: 1),
            message("new", thread: "t1", labels: ["News"], at: 2),
            message("done", thread: "t2", labels: ["News"], path: "Archive", at: 3),
            message("trash", thread: "t3", labels: ["News"], path: "Trash", at: 4),
            message("spam", thread: "t4", labels: ["News"], path: "Junk", at: 5),
            message("other", thread: "t5", labels: ["Bills"], at: 6),
        ], title: "News", limit: 50)
        XCTAssertEqual(rows.map(\.id), ["done", "new"])
    }
}
#endif
