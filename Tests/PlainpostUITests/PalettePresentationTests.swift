import Foundation
import SwiftUI
import XCTest
import PlainpostCore
import PlainpostCoreTestSupport
@testable import PlainpostUI
import PlainpostDB

/// The shared palette and search-row models both apps' shells render.
final class PalettePresentationTests: XCTestCase {
    // MARK: ⌘K rows

    func testRowNamesItsGroupOnlyWhereItAddsSomething() {
        func command(_ id: String, _ title: String, _ category: CommandCenterCategory) -> CommandCenterCommand {
            CommandCenterCommand(id: id, title: title, category: category, systemImage: "gearshape")
        }
        let settings = command("open_settings", "Open settings", .accountsSettings)
        let calendarSettings = command("calendar.settings", "Calendar settings", .accountsSettings)
        let calendar = command("calendar.goTo", "Go to Calendar", .goTo)
        let zero = command("split.getMeToZero", "Get me to zero…", .mailbox)
        let recent = CommandCenterSection(title: "Recent", commands: [settings, calendarSettings, calendar, zero])
        let group = CommandCenterSection(title: "Accounts & Settings", commands: [settings])

        XCTAssertNil(recent.subtitle(for: settings), "the title says Settings already")
        XCTAssertNil(recent.subtitle(for: calendarSettings))
        XCTAssertNil(recent.subtitle(for: calendar), "the title starts with Go to")
        XCTAssertEqual(recent.subtitle(for: zero), "Mailbox", "the hint says where it lives")
        XCTAssertNil(group.subtitle(for: settings), "the section names its group")
    }

    // MARK: Palette list height

    /// A palette list shows whole rows: it stops before a row its height would cut, never ends on
    /// a group title alone, and keeps 8 pt under the last row.
    func testPaletteListShowsOnlyWholeRows() {
        let m = PlainpostPaletteMetrics.self
        let chrome = m.listInset + m.listBottomPadding
        XCTAssertEqual(m.listBottomPadding, 8)
        let rows = Array(repeating: PlainpostPaletteMetrics.ListItem.row, count: 3)
        XCTAssertEqual(m.listHeight(for: rows, maxHeight: 1_000), chrome + 3 * m.rowHeight, "all fit")
        XCTAssertEqual(m.listHeight(for: rows, maxHeight: chrome + 2.5 * m.rowHeight), chrome + 2 * m.rowHeight)
        let grouped: [PlainpostPaletteMetrics.ListItem] = [.header, .row, .row, .header, .row]
        // A list opening with a title has no top inset: the title's own 12 pt is the space.
        let groupedChrome = m.listBottomPadding
        XCTAssertEqual(
            m.listHeight(for: grouped, maxHeight: groupedChrome + m.sectionHeaderHeight + 2 * m.rowHeight + m.sectionHeaderHeight + 10),
            groupedChrome + m.sectionHeaderHeight + 2 * m.rowHeight, "the second title isn't left last on its own"
        )
    }

    func testEverySectionTitleHas12ptAboveAnd4ptBelow() {
        let m = PlainpostPaletteMetrics.self
        XCTAssertEqual(m.sectionHeaderTopSpacing, 12)
        XCTAssertEqual(m.sectionHeaderBottomSpacing, 4)
        XCTAssertEqual(m.listPadding(startsWithHeader: true).top, 0, "the first title's 12 pt is its own, not 12 + the inset")
        XCTAssertEqual(m.listPadding(startsWithHeader: false).top, m.listInset)
    }

    func testPaletteSelectionIsNeutralNotTheAccent() {
        // Neutral, and strong enough to find on the white panel (about #E8E8ED in light).
        XCTAssertEqual(PlainpostTokens.Elevation.overlaySelection(.dark), Color.white.opacity(0.12))
        XCTAssertEqual(PlainpostTokens.Elevation.overlaySelection(.light), Color.black.opacity(0.09))
    }

    func testMoveToImportantIsNotTheStar() {
        XCTAssertFalse(SenderSplitMoves.moveToImportantSymbol.contains("star"))
    }

    func testCommandCenterListEndsOnAWholeRow() {
        let commands = (0..<20).map {
            CommandCenterCommand(id: "c\($0)", title: "Command \($0)", category: .actions, systemImage: "gearshape")
        }
        let sections = [
            CommandCenterSection(title: "Recent", commands: Array(commands.prefix(3))),
            CommandCenterSection(title: "Actions", commands: Array(commands.dropFirst(3))),
        ]
        let m = PlainpostPaletteMetrics.self
        let height = CommandCenterPanel.listHeight(for: sections)
        XCTAssertLessThanOrEqual(height, CommandCenterPanel.listHeight)
        let rowsSpace = height - m.listBottomPadding - 2 * m.sectionHeaderHeight
        XCTAssertEqual(rowsSpace.truncatingRemainder(dividingBy: m.rowHeight), 0, "no cut row")
        XCTAssertEqual(CommandCenterPanel.listHeight(for: []), CommandCenterPanel.emptyListHeight)
    }

    // MARK: Search count line

    func testCountLinePluralisesWhatTheRowsAre() {
        XCTAssertEqual(MailSearchResultCount.label(rows: [conversation()], hasMore: false), "1 conversation")
        XCTAssertEqual(MailSearchResultCount.label(rows: [conversation(), conversation(id: "b")], hasMore: false),
                       "2 conversations")
        XCTAssertEqual(MailSearchResultCount.label(rows: [message()], hasMore: false), "1 message")
        XCTAssertEqual(MailSearchResultCount.label(rows: [message(), message(id: "b")], hasMore: false), "2 messages")
        XCTAssertEqual(MailSearchResultCount.label(rows: [], hasMore: false), "0 conversations")
    }

    func testCountLineSaysMoreWhileMorePagesLoad() {
        XCTAssertEqual(MailSearchResultCount.label(rows: [conversation()], hasMore: true), "1+ conversations")
        XCTAssertEqual(MailSearchResultCount.label(rows: [message(), message(id: "b")], hasMore: true), "2+ messages")
    }

    // MARK: Search rows

    /// The reported row: participants mixed names and addresses, and the snippet was the subject.
    func testConversationRowShowsANameAndTheSubjectOnce() throws {
        let hit = conversation(
            subject: "Re: Q4 roadmap review",
            participants: ["Priya Shah", "priya@northwind.example", "Sam Rivera", "sam@northwind.example"],
            snippet: try MailSearchSnippet(
                text: "Re: Q4 roadmap review", highlights: [MailSearchTextRange(location: 7, length: 7)]
            ),
            sender: EmailAddress("priya@northwind.example"), senderName: "Priya Shah"
        )

        let row = MailSearchResultRowPresentation.make(hit)

        XCTAssertEqual(row.senderName, "Priya Shah")
        XCTAssertFalse(row.senderName.contains("@"))
        XCTAssertEqual(row.subject, [
            MailSearchTextRun(text: "Re: Q4 ", isHighlighted: false),
            MailSearchTextRun(text: "roadmap", isHighlighted: true),
            MailSearchTextRun(text: " review", isHighlighted: false),
        ], "the match in the subject is marked there")
        XCTAssertEqual(row.snippet, [], "no snippet repeats the subject")
        XCTAssertEqual(row.threadCount, 3)
    }

    /// The seeded roadmap thread: two messages in Inbox and your reply in Sent. The inbox chip
    /// says 2, so the search row does too.
    func testConversationCountChipCountsWhatInboxListsNotYourSentReplies() {
        XCTAssertEqual(MailSearchResultRowPresentation.make(conversation(total: 3, received: 2)).threadCount, 2)
        XCTAssertEqual(MailSearchResultRowPresentation.make(conversation(total: 2, received: 0)).threadCount, 2,
                       "a thread of only your own messages counts them, as Sent does")
        XCTAssertNil(MailSearchResultRowPresentation.make(conversation(total: 3, received: 1)).threadCount)
        XCTAssertNil(MailSearchResultRowPresentation.make(conversation(total: 1)).threadCount)
    }

    // MARK: Search refinements

    /// The chips for a search, from the core (`SearchRefinements`) as the search view model asks for them.
    private static func refinements(
        _ query: String, scope: MailSearchSelectionScope = .init(), accounts: [MailSearchAccount] = [], rows: [MailSearchHit]
    ) -> [MailSearchRefinement] {
        MailSearchRefinements.refinements(
            query: query, scope: scope, accounts: accounts, rows: rows, parser: TestCoreGrammar.searchQueryParser()
        )
    }

    func testShortListOffersTheFiltersTheQueryLacks() {
        let rows = [conversation(sender: EmailAddress("priya@northwind.example"), senderName: "Priya Shah")]
        let chips = Self.refinements("roadmap", rows: rows)
        XCTAssertEqual(chips.map(\.kind), [.from, .hasAttachment, .date])
        XCTAssertEqual(chips.map(\.systemImage), ["person", "paperclip", "calendar"])
        XCTAssertEqual(chips.first?.options.map(\.title), ["Priya Shah"])
        XCTAssertEqual(chips.first?.options.first?.application,
                       MailSearchRefinementApplication(query: "roadmap from:priya@northwind.example", scope: .init()))
    }

    func testNarrowedSearchOffersAllMailAndDropsFiltersAlreadyThere() {
        let accounts = [
            MailSearchAccount(id: AccountID("a"), displayName: "Work", email: "a@example.com"),
            MailSearchAccount(id: AccountID("b"), displayName: "Home", email: "b@example.com"),
        ]
        let chips = Self.refinements("roadmap from:priya has:attachment in:inbox", accounts: accounts, rows: [conversation()])
        XCTAssertEqual(chips.map(\.kind), [.searchAllMail, .date, .account])
        XCTAssertEqual(chips.first?.application, MailSearchRefinementApplication(query: "roadmap from:priya has:attachment", scope: .init()))
        XCTAssertEqual(chips.last?.options.map(\.application.scope.accountIDs), [[AccountID("a")], [AccountID("b")]])
        let scoped = Self.refinements(
            "roadmap", scope: MailSearchSelectionScope(accountIDs: [AccountID("a")]), accounts: accounts, rows: [conversation()]
        )
        XCTAssertEqual(scoped.first?.kind, .searchAllMail)
        XCTAssertEqual(scoped.first?.application?.scope, MailSearchSelectionScope())
        XCTAssertFalse(scoped.contains { $0.kind == .account })
    }

    /// The chips sit above the results, so a long or paged list keeps them (it needs narrowing
    /// most); only a search without results has none.
    func testLongListsKeepTheirRefinementsAndEmptyOnesHaveNone() {
        let six = (0..<6).map { conversation(id: "c\($0)") }
        XCTAssertEqual(Self.refinements("x", rows: six).map(\.kind), [.hasAttachment, .date])
        XCTAssertTrue(Self.refinements("x", rows: []).isEmpty)
    }

    func testApplyingARefinementTakesTheCoresSearch() {
        let date = Self.refinements("roadmap ", rows: [conversation()]).first { $0.kind == .date }
        XCTAssertEqual(date?.options.map(\.application.query), ["roadmap since:7d", "roadmap since:1m", "roadmap since:1y"])
    }

    func testConversationRowKeepsABodySnippetWithItsMatchMarked() throws {
        let hit = conversation(
            subject: "Offsite",
            snippet: try MailSearchSnippet(
                text: "The roadmap moved", highlights: [MailSearchTextRange(location: 4, length: 7)]
            )
        )

        let row = MailSearchResultRowPresentation.make(hit)

        XCTAssertEqual(row.subject, [MailSearchTextRun(text: "Offsite", isHighlighted: false)])
        XCTAssertEqual(row.snippet.filter(\.isHighlighted).map(\.text), ["roadmap"])
    }

    /// Without the best match's sender, a name from the participants wins over an address.
    func testConversationRowWithoutSenderFallsBackToAParticipantName() {
        let hit = conversation(participants: ["priya@northwind.example", "Priya Shah"])

        XCTAssertEqual(MailSearchResultRowPresentation.make(hit).senderName, "Priya Shah")
    }

    func testAddressOnlyParticipantStillReadsAsAName() {
        let hit = conversation(participants: ["priya.shah@northwind.example"])

        XCTAssertFalse(MailSearchResultRowPresentation.make(hit).senderName.contains("@"))
    }

    func testMessageRowNamesTheSenderNotTheRecipients() {
        let row = MailSearchResultRowPresentation.make(message())

        XCTAssertEqual(row.senderName, "Alex Kim")
        XCTAssertNil(row.threadCount)
        XCTAssertTrue(row.isUnread)
    }

    // MARK: Hint strip

    func testSearchHasItsOwnHints() {
        let list = MailboxWorkspaceRoute.list(.mailbox(destination: .smartInbox))
        XCTAssertEqual(
            HintStripContent.context(route: list, isCalendar: false, composeFocused: false, askFocused: false, searchOpen: true),
            .search
        )
        XCTAssertEqual(
            HintStripContent.context(route: list, isCalendar: false, composeFocused: true, askFocused: false, searchOpen: true),
            .compose
        )
        XCTAssertEqual(HintStripContent.hints(for: .search).map(\.keys), ["↩", "↑↓", "Esc", "⌘K"])
        XCTAssertEqual(HintStripContent.hints(for: .search).first?.title, "Open")
    }

    // MARK: Fixtures

    private func conversation(
        id: String = "a",
        subject: String = "Project",
        participants: [String] = ["Alex"],
        snippet: MailSearchSnippet? = nil,
        sender: EmailAddress? = nil,
        senderName: String? = nil,
        total: Int = 3,
        received: Int? = nil
    ) -> MailSearchHit {
        .conversation(MailConversationSearchHit(
            stableID: "thread:\(id)",
            threadID: ThreadID(id),
            accountID: AccountID("account"),
            bestMatchingMessageID: MessageID("best-\(id)"),
            subject: subject,
            participants: participants,
            latestActivity: Date(timeIntervalSince1970: 1_720_000_000),
            snippet: snippet ?? (try! MailSearchSnippet(text: "Notes", highlights: [])),
            matchingMessageCount: 1,
            totalMessageCount: total,
            receivedMessageCount: received,
            unreadMessageCount: 0,
            hasAttachments: false,
            hasDocuments: false,
            bestMatchSender: sender,
            bestMatchSenderDisplayName: senderName
        ))
    }

    private func message(id: String = "m") -> MailSearchHit {
        .message(MailMessageSearchHit(
            stableID: "message:\(id)",
            messageID: MessageID(id),
            threadID: ThreadID("thread-\(id)"),
            accountID: AccountID("account"),
            sender: EmailAddress("alex@example.com"),
            senderDisplayName: "Alex Kim",
            recipients: [EmailAddress("me@example.com")],
            subject: "Project",
            sentAt: Date(timeIntervalSince1970: 1_720_000_000),
            snippet: try! MailSearchSnippet(text: "Project", highlights: []),
            isUnread: true,
            isFlagged: false,
            isDelegated: false,
            mailboxIDs: [MailboxID("inbox")],
            hasAttachments: false,
            hasDocuments: false
        ))
    }
}
