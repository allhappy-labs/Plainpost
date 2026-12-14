import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI

final class InboxViewModelTests: XCTestCase {
    func testSyncNodeSourceNeverProjectsLegacyAccountSetupEvenWithEmptyLocalProjection() {
        let viewModel = InboxViewModel.loading(
            requiresAccountSetup: true,
            setupSource: .syncNode
        )

        XCTAssertTrue(viewModel.requiresAccountSetup)
        XCTAssertFalse(viewModel.needsFirstAccount)
        XCTAssertEqual(viewModel.setupSource, .syncNode)
        XCTAssertEqual(viewModel.setupState, .requiresAccount(source: .syncNode))
    }

    func testTimestampFormatterUsesActualDateOrAnHonestFallback() {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = TimeZone(secondsFromGMT: 0)!
        let locale = Locale(identifier: "en_US_POSIX")
        let now = calendar.date(from: DateComponents(year: 2026, month: 7, day: 9, hour: 12))!
        let today = calendar.date(from: DateComponents(year: 2026, month: 7, day: 9, hour: 10, minute: 24))!
        let yesterday = calendar.date(from: DateComponents(year: 2026, month: 7, day: 8, hour: 10, minute: 24))!

        XCTAssertTrue(MailTimestampFormatter.inboxLabel(for: today, now: now, calendar: calendar, locale: locale).contains(":"))
        XCTAssertTrue(MailTimestampFormatter.readerLabel(for: today, now: now, calendar: calendar, locale: locale).hasPrefix("Today at "))
        XCTAssertEqual(MailTimestampFormatter.inboxLabel(for: yesterday, now: now, calendar: calendar, locale: locale), "Yesterday")
        XCTAssertTrue(MailTimestampFormatter.readerLabel(for: yesterday, now: now, calendar: calendar, locale: locale).hasPrefix("Yesterday at "))
        XCTAssertEqual(MailTimestampFormatter.inboxLabel(for: nil, now: now, calendar: calendar, locale: locale), "")
        XCTAssertEqual(MailTimestampFormatter.readerLabel(for: nil, now: now, calendar: calendar, locale: locale), "")
        let quoted = MailTimestampFormatter.quoteLabel(for: today, calendar: calendar, locale: locale)
        XCTAssertFalse(quoted.contains("Today"), "a quote's date is the full date")
        XCTAssertTrue(quoted.contains(" at "))
        XCTAssertEqual(MailTimestampFormatter.quoteLabel(for: nil), "")
    }

    /// Formatters are kept between labels: a label in another locale or time zone still gets its own.
    func testTimestampFormatterKeepsLocaleAndTimeZoneApart() {
        var utc = Calendar(identifier: .gregorian)
        utc.timeZone = TimeZone(secondsFromGMT: 0)!
        var tokyo = utc
        tokyo.timeZone = TimeZone(identifier: "Asia/Tokyo")!
        let now = utc.date(from: DateComponents(year: 2026, month: 7, day: 20, hour: 12))!
        let date = utc.date(from: DateComponents(year: 2026, month: 3, day: 9, hour: 22))!

        let english = MailTimestampFormatter.inboxLabel(for: date, now: now, calendar: utc, locale: Locale(identifier: "en_US"))
        let german = MailTimestampFormatter.inboxLabel(for: date, now: now, calendar: utc, locale: Locale(identifier: "de_DE"))
        XCTAssertEqual(english, "Mar 9")
        XCTAssertEqual(german, "9. März")
        XCTAssertEqual(MailTimestampFormatter.inboxLabel(for: date, now: now, calendar: tokyo, locale: Locale(identifier: "en_US")), "Mar 10",
                       "22:00 UTC is the next day in Tokyo")
        XCTAssertEqual(MailTimestampFormatter.inboxLabel(for: date, now: now, calendar: utc, locale: Locale(identifier: "en_US")), english)
    }

    func testSidebarIncludesCoreDestinationsAndBadges() {
        let viewModel = InboxViewModel.preview()

        XCTAssertEqual(
            viewModel.sidebarItems.map(\.title),
            [
                "Smart Inbox",
                "All Inboxes",
                "Drafts",
                "Sent",
                "Archive",
                "Trash",
                "Agent approvals",
                "Labels",
                "AI Index Status",
                "Settings"
            ]
        )
        XCTAssertEqual(viewModel.sidebarItems.first(where: { $0.title == "Smart Inbox" })?.badge, 1)
        XCTAssertEqual(viewModel.sidebarItems.first(where: { $0.title == "Agent approvals" })?.badge, 1)
    }

    func testSidebarUnreadBadgesCountTheUnreadInbox() {
        let messages = [
            MessageSummary(
                id: MessageID("personal_unread"),
                threadID: nil,
                from: EmailAddress("person@example.com"),
                subject: "Personal",
                preview: "Unread",
                smartCategory: .personal,
                isSeen: false
            ),
            MessageSummary(
                id: MessageID("notification_unread"),
                threadID: nil,
                from: EmailAddress("alerts@example.com"),
                subject: "Notification",
                preview: "Unread",
                smartCategory: .notification,
                isSeen: false
            ),
            MessageSummary(
                id: MessageID("newsletter_read"),
                threadID: nil,
                from: EmailAddress("news@example.com"),
                subject: "Newsletter",
                preview: "Read",
                smartCategory: .newsletter,
                isSeen: true
            )
        ]
        let items = SidebarItemModel.defaultItems(
            unreadCounts: SidebarUnreadCounts(messages: messages),
            pendingApprovalCount: 0
        )

        XCTAssertEqual(items.first(where: { $0.title == "Smart Inbox" })?.badge, 2)
        XCTAssertEqual(items.first(where: { $0.title == "All Inboxes" })?.badge, 2)
    }

    func testInboxChromeExposesSparkLikeMacToolbarState() {
        let viewModel = InboxViewModel.preview()

        XCTAssertEqual(viewModel.chrome.title, "Plainpost")
        XCTAssertEqual(viewModel.chrome.subtitle, "Unified local inbox")
        XCTAssertEqual(viewModel.chrome.searchPrompt, "Search mail, people, labels, or commands")
        XCTAssertEqual(
            viewModel.chrome.toolbarActions.map(\.id),
            ["sync", "compose", "approvals", "command_center"]
        )
        XCTAssertEqual(
            viewModel.chrome.toolbarActions.map(\.systemImage),
            ["arrow.triangle.2.circlepath", "square.and.pencil", "checkmark.seal", "command"]
        )
    }

    func testPinnedMessageRowIsMarkedPinned() {
        let pinned = MessageSummary(
            id: MessageID("msg_pinned_1"),
            threadID: nil,
            from: EmailAddress("founder@example.com"),
            subject: "Board packet",
            preview: "Please keep this handy.",
            smartCategory: .personal,
            labels: ["Pinned"]
        )
        let store = InMemoryMailStore(messages: [pinned])

        let viewModel = InboxViewModel.preview(store: store, pendingApprovalCount: 0)

        XCTAssertEqual(viewModel.classicRows.first?.isPinned, true)
    }

    func testClassicRowExposesScanFields() {
        let viewModel = InboxViewModel.preview()

        XCTAssertEqual(viewModel.classicRows.count, 1)
        XCTAssertEqual(viewModel.classicRows[0].sender, "alice@example.com")
        XCTAssertEqual(viewModel.classicRows[0].subject, "Availability")
        XCTAssertEqual(viewModel.classicRows[0].preview, "Can you meet next Tuesday?")
        XCTAssertEqual(viewModel.classicRows[0].categoryLabel, "People")
        XCTAssertTrue(viewModel.classicRows[0].isUnread)
        XCTAssertFalse(viewModel.classicRows[0].isPinned)
        XCTAssertEqual(viewModel.classicRows[0].smartPriority, .normal)
        XCTAssertFalse(viewModel.classicRows[0].requiresAction)
        XCTAssertNil(viewModel.classicRows[0].smartConfidence)
    }

    func testMessageRowsExposeEffectiveLabelPresenceFromBothProjectionTypes() {
        let summary = MessageSummary(
            id: MessageID("summary"),
            threadID: nil,
            from: EmailAddress("sender@example.com"),
            subject: "Summary",
            preview: "Preview",
            smartCategory: .personal,
            labels: ["Newsletters"]
        )
        let labelledListMessage = MailboxListMessage(
            id: MessageID("labelled"),
            threadID: nil,
            from: EmailAddress("sender@example.com"),
            subject: "Labelled",
            preview: "Preview",
            smartCategory: .personal,
            labels: ["Receipts"]
        )
        let unlabelledListMessage = MailboxListMessage(
            id: MessageID("unlabelled"),
            threadID: nil,
            from: EmailAddress("sender@example.com"),
            subject: "Unlabelled",
            preview: "Preview",
            smartCategory: .personal,
            labels: []
        )

        XCTAssertTrue(MessageRowModel(message: summary).hasEffectiveLabels)
        XCTAssertTrue(MessageRowModel(message: labelledListMessage).hasEffectiveLabels)
        XCTAssertFalse(MessageRowModel(message: unlabelledListMessage).hasEffectiveLabels)
    }

    func testThreadedProjectionUsesNewestTriageMetadataAndAggregatesUnreadAndPinned() {
        let threadID = ThreadID("thread")
        let older = MailboxListMessage(
            id: MessageID("older"),
            threadID: threadID,
            from: EmailAddress("older@example.com"),
            subject: "Older",
            preview: "Older",
            smartCategory: .personal,
            smartPriority: .normal,
            smartRequiresAction: false,
            smartConfidence: 0.99,
            labels: ["Pinned"],
            isSeen: false,
            sentAt: Date(timeIntervalSince1970: 1)
        )
        let newest = MailboxListMessage(
            id: MessageID("newest"),
            threadID: threadID,
            from: EmailAddress("newest@example.com"),
            subject: "Newest",
            preview: "Newest",
            smartCategory: .invitation,
            smartPriority: .high,
            smartRequiresAction: true,
            smartConfidence: 0.31,
            labels: [],
            isSeen: true,
            sentAt: Date(timeIntervalSince1970: 2)
        )

        let row = MessageRowModel.threadedRows(from: [older, newest]).first

        XCTAssertEqual(row?.id, "newest")
        XCTAssertEqual(row?.category, .invitation)
        XCTAssertEqual(row?.smartPriority, .high)
        XCTAssertEqual(row?.requiresAction, true)
        XCTAssertEqual(row?.smartConfidence, 0.31)
        XCTAssertEqual(row?.isUnread, true)
        XCTAssertEqual(row?.isPinned, true)
    }

    /// The row's star is its newest message's, the one the star button and S act on (`flagAction`).
    func testAThreadedRowKeepsItsNewestMessagesStar() {
        func listMessage(_ id: String, flagged: Bool, sent: TimeInterval) -> MailboxListMessage {
            MailboxListMessage(
                id: MessageID(id), threadID: ThreadID("thread"), from: EmailAddress("a@example.com"), subject: "Plans", preview: "",
                smartCategory: .unknown, smartPriority: .normal, smartRequiresAction: false, smartConfidence: nil, labels: [],
                isSeen: true, sentAt: Date(timeIntervalSince1970: sent), isFlagged: flagged
            )
        }
        func summary(_ id: String, flagged: Bool, sent: TimeInterval) -> MessageSummary {
            MessageSummary(
                id: MessageID(id), threadID: ThreadID("thread"), from: EmailAddress("a@example.com"), subject: "Plans", preview: "",
                smartCategory: .unknown, labels: [], isSeen: true, sentAt: Date(timeIntervalSince1970: sent)
            ).flagged(flagged)
        }
        XCTAssertEqual(MessageRowModel.threadedRows(from: [
            listMessage("older", flagged: false, sent: 1), listMessage("newest", flagged: true, sent: 2),
        ]).map(\.isFlagged), [true])
        XCTAssertEqual(MessageRowModel.threadedRows(from: [
            summary("older", flagged: false, sent: 1), summary("newest", flagged: true, sent: 2),
        ]).map(\.isFlagged), [true])
        XCTAssertEqual(MessageRowModel.threadedRows(from: [
            listMessage("older", flagged: true, sent: 1), listMessage("newest", flagged: false, sent: 2),
        ]).map(\.isFlagged), [false])
    }

    func testDestinationRowsAreTheInboxUnfiltered() {
        let viewModel = InboxViewModel.designPreview()

        XCTAssertEqual(viewModel.rows(for: .allInboxes).count, 12)
        XCTAssertEqual(viewModel.rows(for: .smartInbox), viewModel.rows(for: .allInboxes),
                       "a split tab narrows the Inbox where it is read, not in memory")
        XCTAssertEqual(viewModel.rows(for: .sent), [])
    }

    func testSentDestinationUsesItsOwnRowsWithoutAddingThemToInbox() {
        let preview = InboxViewModel.designPreview()
        let sent = MessageRowModel(
            id: "sent-one", sender: "me@example.com", subject: "Accepted send",
            preview: "Delivered body", category: .personal, categoryLabel: "Personal",
            isUnread: false, isPinned: false, dateLabel: "Today", actions: []
        )
        let viewModel = InboxViewModel(
            chrome: preview.chrome, sidebarItems: preview.sidebarItems,
            classicRows: preview.classicRows,
            sentRows: [sent], selectedThread: preview.selectedThread,
            aiIndexStatus: preview.aiIndexStatus
        )

        XCTAssertEqual(viewModel.rows(for: .sent).map(\.id), ["sent-one"])
        XCTAssertFalse(viewModel.rows(for: .allInboxes).contains { $0.id == "sent-one" })
    }

    func testDebugScrollProfileUsesAStableFourHundredAndEightyRowMailbox() {
        let viewModel = InboxViewModel.debugScrollProfilePreview()

        XCTAssertEqual(viewModel.classicRows.count, 480)
        XCTAssertEqual(Set(viewModel.classicRows.map(\.id)).count, 480)
        XCTAssertEqual(viewModel.totalRowCount, 480)
        XCTAssertEqual(viewModel.classicRows.first?.sender, "Jessica Sun")
    }

    func testThreadDetailExposesSummaryAndActions() {
        let viewModel = InboxViewModel.preview()

        XCTAssertEqual(viewModel.selectedThread.subject, "Availability")
        XCTAssertEqual(viewModel.selectedThread.participants, ["alice@example.com", "me@example.com"])
        XCTAssertEqual(viewModel.selectedThread.summaryStatus, "Not summarized")
        XCTAssertEqual(viewModel.selectedThread.availableActions, ["Reply", "Reply all", "Forward", "Archive", "Delete"])
    }

    func testLocalSearchMatchesSenderSubjectAndPreviewAcrossInboxViews() {
        let viewModel = InboxViewModel.designPreview()

        let results = viewModel.rows(for: .allInboxes, matching: "GITHUB")
        XCTAssertEqual(results.map(\.id), ["github-pr"])

        XCTAssertEqual(viewModel.rows(for: .allInboxes, matching: "   ").count, viewModel.classicRows.count)
        XCTAssertTrue(viewModel.rows(for: .allInboxes, matching: "not-present").isEmpty)
    }

    func testThreadDetailExposesSanitizedMessagesAndBlockedRemoteImages() {
        let message = ThreadMessageModel(
            id: "msg_html_1",
            sender: "alice@example.com",
            body: .html(#"<p>Hello <strong>Alice</strong></p><script>alert(1)</script><img src="https://tracker.example/pixel.png">"#)
        )
        let thread = ThreadDetailModel(
            subject: "HTML Update",
            participants: ["alice@example.com"],
            summaryStatus: "Not summarized",
            actionItems: [],
            availableActions: ["Reply"],
            messages: [message]
        )

        XCTAssertEqual(thread.messages[0].safeBodyText, "Hello Alice")
        XCTAssertEqual(thread.messages[0].blockedRemoteImageCount, 1)
        XCTAssertEqual(thread.messages[0].blockedRemoteImageStatus, "1 remote image blocked")
        XCTAssertTrue(thread.messages[0].safeHTML?.contains("<strong>Alice</strong>") == true)
        XCTAssertTrue(thread.messages[0].safeHTML?.contains("tracker.example/pixel.png") == true)
        XCTAssertFalse(thread.messages[0].safeHTML?.contains("<script") == true)
        XCTAssertFalse(thread.messages[0].safeBodyText.contains("script"))
        XCTAssertFalse(thread.messages[0].safeBodyText.contains("tracker.example"))
    }

    /// The Mac mail list narrowed to one account folder lists exactly that folder's rows, in
    /// the combined view's shell.
    func testNarrowedToFolderRowsListsOnlyThem() {
        let combined = InboxViewModel.designPreview()
        let folderRows = Array(combined.classicRows.suffix(2))
        let narrowed = combined.narrowed(toFolderRows: folderRows, hasMore: true)
        XCTAssertEqual(narrowed.rows(for: .allInboxes).map(\.id), folderRows.map(\.id))
        XCTAssertEqual(narrowed.totalRowCount, folderRows.count)
        XCTAssertTrue(narrowed.hasMoreRows)
        XCTAssertEqual(narrowed.sidebarItems, combined.sidebarItems)
        XCTAssertNotEqual(
            narrowed.contentRevision,
            combined.narrowed(toFolderRows: Array(folderRows.prefix(1)), hasMore: false).contentRevision,
            "different folder rows are a different list"
        )
    }
}
