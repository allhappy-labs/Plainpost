import Foundation
import PlainpostAI
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

public enum MailTimestampFormatter {
    public static func inboxLabel(
        for date: Date?,
        now: Date = Date(),
        calendar: Calendar = .current,
        locale: Locale = .current
    ) -> String {
        guard let date else {
            return ""
        }
        if calendar.isDate(date, inSameDayAs: now) {
            return formattedTime(date, calendar: calendar, locale: locale)
        }
        if let yesterday = calendar.date(byAdding: .day, value: -1, to: now),
           calendar.isDate(date, inSameDayAs: yesterday) {
            return "Yesterday"
        }
        return formattedDate(date, includingYear: !calendar.isDate(date, equalTo: now, toGranularity: .year), calendar: calendar, locale: locale)
    }

    /// The time alone ("18:44"): a list row's date under a header that already names its day.
    /// A date-grouped list asks this for every row under Today and Yesterday each time it lays
    /// out, so the formatter is made once per locale and time zone.
    public static func timeLabel(for date: Date, calendar: Calendar = .current, locale: Locale = .current) -> String {
        let key = "\(locale.identifier)|\(calendar.identifier)|\(calendar.timeZone.identifier)"
        timeFormatterLock.lock()
        defer { timeFormatterLock.unlock() }
        if let formatter = timeFormatters[key] { return formatter.string(from: date) }
        let formatter = DateFormatter()
        formatter.calendar = calendar
        formatter.locale = locale
        formatter.timeZone = calendar.timeZone
        formatter.timeStyle = .short
        formatter.dateStyle = .none
        if timeFormatters.count > 8 { timeFormatters.removeAll() }
        timeFormatters[key] = formatter
        return formatter.string(from: date)
    }

    private static let timeFormatterLock = NSLock()
    private nonisolated(unsafe) static var timeFormatters: [String: DateFormatter] = [:]

    public static func readerLabel(
        for date: Date?,
        now: Date = Date(),
        calendar: Calendar = .current,
        locale: Locale = .current
    ) -> String {
        guard let date else {
            return ""
        }
        let time = formattedTime(date, calendar: calendar, locale: locale)
        if calendar.isDate(date, inSameDayAs: now) {
            return "Today at \(time)"
        }
        if let yesterday = calendar.date(byAdding: .day, value: -1, to: now),
           calendar.isDate(date, inSameDayAs: yesterday) {
            return "Yesterday at \(time)"
        }
        return "\(formattedDate(date, includingYear: !calendar.isDate(date, equalTo: now, toGranularity: .year), calendar: calendar, locale: locale)) at \(time)"
    }

    /// A short date: "00:52" today, "Yesterday 19:52", "Mon 19:52" within the week, then
    /// "4 Nov" ("4 Nov 2025" in another year). The reader's card and thread labels build on it.
    public static func compactLabel(
        for date: Date?,
        now: Date = Date(),
        calendar: Calendar = .current,
        locale: Locale = .current
    ) -> String {
        guard let date else { return "" }
        let time = timeLabel(for: date, calendar: calendar, locale: locale)
        switch dayDistance(from: date, to: now, calendar: calendar) {
        case 0: return time
        case 1: return "Yesterday \(time)"
        case let days? where days > 1 && days < 7:
            return "\(cachedFormatter(template: "EEE", calendar: calendar, locale: locale).string(from: date)) \(time)"
        default:
            let sameYear = calendar.isDate(date, equalTo: now, toGranularity: .year)
            return cachedFormatter(template: sameYear ? "dMMM" : "dMMMy", calendar: calendar, locale: locale)
                .string(from: date)
        }
    }

    /// An open message card's date: the short form with its day always named ("Today 00:52",
    /// "Yesterday 19:52", "Mon 19:52", "4 Nov 19:52"). The long form is `fullLabel`, on hover.
    public static func cardLabel(
        for date: Date?,
        now: Date = Date(),
        calendar: Calendar = .current,
        locale: Locale = .current
    ) -> String {
        guard let date else { return "" }
        let time = timeLabel(for: date, calendar: calendar, locale: locale)
        switch dayDistance(from: date, to: now, calendar: calendar) {
        case 0: return "Today \(time)"
        case let days? where days > 0 && days < 7:
            return compactLabel(for: date, now: now, calendar: calendar, locale: locale)
        default:
            return "\(compactLabel(for: date, now: now, calendar: calendar, locale: locale)) \(time)"
        }
    }

    /// A conversation's one date format, for every message in it, folded or open, on the Mac and
    /// the iPhone: the day always named, then the time ("Today 14:24", "Yesterday 19:52",
    /// "Mon 09:24", "4 Nov 19:52"). The r5 panel saw "09:24" folded over "Today 14:24" open in one
    /// thread; one rule keeps them alike.
    public static func threadLabel(
        for date: Date?,
        now: Date = Date(),
        calendar: Calendar = .current,
        locale: Locale = .current
    ) -> String {
        cardLabel(for: date, now: now, calendar: calendar, locale: locale)
    }

    /// The whole date and time, for a tooltip: "Thursday, 5 November 2026 at 00:52".
    public static func fullLabel(for date: Date?, calendar: Calendar = .current, locale: Locale = .current) -> String {
        guard let date else { return "" }
        let formatter = DateFormatter()
        formatter.calendar = calendar
        formatter.locale = locale
        formatter.timeZone = calendar.timeZone
        formatter.dateStyle = .full
        formatter.timeStyle = .short
        return formatter.string(from: date)
    }

    /// Whole calendar days from `date` to `now` (0 the same day, 1 yesterday); nil when
    /// `date` is on a later day than `now`.
    private static func dayDistance(from date: Date, to now: Date, calendar: Calendar) -> Int? {
        let days = calendar.dateComponents(
            [.day], from: calendar.startOfDay(for: date), to: calendar.startOfDay(for: now)
        ).day
        return days.flatMap { $0 >= 0 ? $0 : nil }
    }

    /// A formatter for one date template, made once per locale and time zone: the reader's
    /// headers ask on every layout.
    private static func cachedFormatter(template: String, calendar: Calendar, locale: Locale) -> DateFormatter {
        let key = "\(template)|\(locale.identifier)|\(calendar.identifier)|\(calendar.timeZone.identifier)"
        timeFormatterLock.lock()
        defer { timeFormatterLock.unlock() }
        if let formatter = templateFormatters[key] { return formatter }
        let formatter = DateFormatter()
        formatter.calendar = calendar
        formatter.locale = locale
        formatter.timeZone = calendar.timeZone
        formatter.setLocalizedDateFormatFromTemplate(template)
        if templateFormatters.count > 16 { templateFormatters.removeAll() }
        templateFormatters[key] = formatter
        return formatter
    }

    private nonisolated(unsafe) static var templateFormatters: [String: DateFormatter] = [:]

    /// The date in a reply's "On … wrote:" line and a forward's "Date:" line. Always the full
    /// date: the recipient reads it later, so "Today" would mean nothing.
    public static func quoteLabel(
        for date: Date?,
        calendar: Calendar = .current,
        locale: Locale = .current
    ) -> String {
        guard let date else {
            return ""
        }
        return "\(formattedDate(date, includingYear: true, calendar: calendar, locale: locale)) at \(formattedTime(date, calendar: calendar, locale: locale))"
    }

    private static func formattedTime(_ date: Date, calendar: Calendar, locale: Locale) -> String {
        formatter(.time, calendar: calendar, locale: locale).string(from: date)
    }

    private static func formattedDate(
        _ date: Date,
        includingYear: Bool,
        calendar: Calendar,
        locale: Locale
    ) -> String {
        formatter(includingYear ? .dateWithYear : .date, calendar: calendar, locale: locale).string(from: date)
    }

    private enum Style: Hashable { case time, date, dateWithYear }

    private struct FormatterKey: Hashable {
        let style: Style
        let calendar: Calendar.Identifier
        let timeZone: String
        let locale: String
    }

    /// Formatters by style, calendar, time zone and locale. Every row's date label is made on
    /// each mailbox read, and a new `DateFormatter` per label was a large part of a read's cost.
    /// A configured formatter only formats, which is safe from any thread.
    nonisolated(unsafe) private static var formatters: [FormatterKey: DateFormatter] = [:]
    private static let formattersLock = NSLock()

    private static func formatter(_ style: Style, calendar: Calendar, locale: Locale) -> DateFormatter {
        let key = FormatterKey(style: style, calendar: calendar.identifier, timeZone: calendar.timeZone.identifier,
                               locale: locale.identifier)
        formattersLock.lock()
        defer { formattersLock.unlock() }
        if let formatter = formatters[key] { return formatter }
        let formatter = DateFormatter()
        formatter.calendar = calendar
        formatter.locale = locale
        formatter.timeZone = calendar.timeZone
        switch style {
        case .time:
            formatter.timeStyle = .short
            formatter.dateStyle = .none
        case .date:
            formatter.setLocalizedDateFormatFromTemplate("dMMM")
        case .dateWithYear:
            formatter.setLocalizedDateFormatFromTemplate("dMMMy")
        }
        formatters[key] = formatter
        return formatter
    }
}

public struct InboxViewModel: Equatable, Sendable {
    public enum SetupSource: Equatable, Sendable {
        case localAccount
        case syncNode
    }

    /// The mailbox setup state includes both the owning source and whether
    /// that source still needs setup. Keeping those facts together prevents
    /// an impossible bool/source combination from driving the UI.
    public enum SetupState: Equatable, Sendable {
        case ready(source: SetupSource)
        case requiresAccount(source: SetupSource)

        public var source: SetupSource {
            switch self {
            case let .ready(source), let .requiresAccount(source): return source
            }
        }

        public var requiresAccountSetup: Bool {
            if case .requiresAccount = self { return true }
            return false
        }
    }

    public let chrome: InboxChromeModel
    public let sidebarItems: [SidebarItemModel]
    public let classicRows: [MessageRowModel]
    public let sentRows: [MessageRowModel]
    public let selectedThread: ThreadDetailModel
    public let aiIndexStatus: AIIndexStatusModel
    public let setupState: SetupState
    /// One facet of the source-aware setup state, for callers that need only that.
    public var requiresAccountSetup: Bool { setupState.requiresAccountSetup }
    /// Identifies which setup flow owns the mailbox. A Node-backed mailbox is
    /// already account/session-authorized even when the local SQLite account
    /// projection is empty; it must never open the legacy credential form.
    public var setupSource: SetupSource { setupState.source }
    public var needsFirstAccount: Bool {
        setupSource == .localAccount && requiresAccountSetup
    }
    public let accountIdentity: MailboxAccountIdentity?
    public let totalRowCount: Int
    public let hasMoreRows: Bool
    public let hasMoreSentRows: Bool
    /// The Inbox's and Sent's older mail (scroll past the window): set on a list read to its last page whose
    /// windowed account-folders have older mail on the server. Builders that keep the same list carry them
    /// (`carryingOlderMail`).
    var olderMail: ListOlderMail?
    var sentOlderMail: ListOlderMail?
    public let mailboxLoadFailure: String?
    public let mailboxRevision: UInt64
    /// Advances whenever the row content presented by the mailbox changes.
    /// It includes optimistic projections that do not yet have a persisted
    /// mailbox revision.
    public let contentRevision: UInt64

    public init(
        chrome: InboxChromeModel,
        sidebarItems: [SidebarItemModel],
        classicRows: [MessageRowModel],
        sentRows: [MessageRowModel] = [],
        selectedThread: ThreadDetailModel,
        aiIndexStatus: AIIndexStatusModel,
        requiresAccountSetup: Bool = false,
        setupSource: SetupSource = .localAccount,
        accountIdentity: MailboxAccountIdentity? = nil,
        totalRowCount: Int? = nil,
        hasMoreRows: Bool = false,
        hasMoreSentRows: Bool = false,
        mailboxLoadFailure: String? = nil,
        mailboxRevision: UInt64 = 0,
        contentRevision: UInt64? = nil
    ) {
        self.chrome = chrome
        self.sidebarItems = sidebarItems
        self.classicRows = classicRows
        self.sentRows = sentRows
        self.selectedThread = selectedThread
        self.aiIndexStatus = aiIndexStatus
        self.setupState = requiresAccountSetup
            ? .requiresAccount(source: setupSource)
            : .ready(source: setupSource)
        self.accountIdentity = accountIdentity
        self.totalRowCount = totalRowCount ?? classicRows.count
        self.hasMoreRows = hasMoreRows
        self.hasMoreSentRows = hasMoreSentRows
        self.mailboxLoadFailure = mailboxLoadFailure
        self.mailboxRevision = mailboxRevision
        self.contentRevision = contentRevision ?? mailboxRevision
    }

    public static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.contentRevision == rhs.contentRevision
            && lhs.selectedThread == rhs.selectedThread
            && lhs.mailboxLoadFailure == rhs.mailboxLoadFailure
            && lhs.olderMail == rhs.olderMail
            && lhs.sentOlderMail == rhs.sentOlderMail
    }

    /// The list's older mail for `destination`: Sent's, or the Inbox's.
    func olderMail(for destination: PlainpostDestination) -> ListOlderMail? {
        destination == .sent ? sentOlderMail : olderMail
    }

    /// This model with `base`'s older mail: a builder that keeps the same lists (an overlay, a load failure).
    func carryingOlderMail(from base: InboxViewModel) -> InboxViewModel {
        var copy = self
        copy.olderMail = base.olderMail
        copy.sentOlderMail = base.sentOlderMail
        return copy
    }

    public func withMailboxLoadFailure(
        _ message: String?, selectedThread: ThreadDetailModel? = nil
    ) -> InboxViewModel {
        InboxViewModel(
            chrome: chrome,
            sidebarItems: sidebarItems,
            classicRows: classicRows,
            sentRows: sentRows,
            selectedThread: selectedThread ?? self.selectedThread,
            aiIndexStatus: aiIndexStatus,
            requiresAccountSetup: requiresAccountSetup,
            setupSource: setupSource,
            accountIdentity: accountIdentity,
            totalRowCount: totalRowCount,
            hasMoreRows: hasMoreRows,
            hasMoreSentRows: hasMoreSentRows,
            mailboxLoadFailure: message,
            mailboxRevision: mailboxRevision,
            contentRevision: contentRevision
        ).carryingOlderMail(from: self)
    }

    public static func loading(requiresAccountSetup: Bool, setupSource: SetupSource = .localAccount) -> InboxViewModel {
        let aiIndex = AIIndexStatusModel(
            snapshot: AIIndexStatusSnapshot(
                state: .notBuilt,
                indexedMessageCount: 0,
                providerID: "local-search",
                modelID: "built-in-local-embeddings",
                isStale: true,
                localOnly: true
            )
        )
        return InboxViewModel(
            chrome: .default,
            sidebarItems: SidebarItemModel.defaultItems(
                unreadCounts: SidebarUnreadCounts(rows: []),
                pendingApprovalCount: 0,
                aiIndexWarningCount: nil
            ),
            classicRows: [],
            selectedThread: ThreadDetailModel(
                subject: "No conversation selected",
                participants: [],
                summaryStatus: "Not summarized",
                actionItems: [],
                availableActions: []
            ),
            aiIndexStatus: aiIndex,
            requiresAccountSetup: requiresAccountSetup,
            setupSource: setupSource
        )
    }

    /// The model a root or session shows when its builder passes none: the stage-0 preview in Debug (previews and
    /// tests), an empty mailbox in Release, which has no preview store (`InMemoryMailStore` is Debug only).
    public static func placeholder() -> InboxViewModel {
        #if DEBUG
        preview()
        #else
        loading(requiresAccountSetup: false)
        #endif
    }

    #if DEBUG
    public static func preview(
        store: InMemoryMailStore = .seededForStage0(),
        pendingApprovalCount: Int = 1,
        aiIndexStatus: AIIndexStatusSnapshot = AIIndexStatusSnapshot(
            state: .ready,
            indexedMessageCount: 1,
            providerID: "local-search",
            modelID: "built-in-local-embeddings",
            isStale: false,
            localOnly: true
        )
    ) -> InboxViewModel {
        let messages = store.messages
        let rows = MessageRowModel.threadedRows(from: messages)
        let unreadCounts = SidebarUnreadCounts(messages: messages)
        let aiIndex = AIIndexStatusModel(snapshot: aiIndexStatus)

        return InboxViewModel(
            chrome: .default,
            sidebarItems: SidebarItemModel.defaultItems(
                unreadCounts: unreadCounts,
                pendingApprovalCount: pendingApprovalCount,
                aiIndexWarningCount: aiIndex.needsAttention ? 1 : nil
            ),
            classicRows: rows,
            selectedThread: ThreadDetailModel(
                subject: store.threads.first?.subjectNormalized.capitalized ?? messages.first?.subject ?? "No Thread",
                participants: (store.threads.first?.participantEmails ?? []).map(\.rawValue),
                summaryStatus: "Not summarized",
                actionItems: [],
                availableActions: ["Reply", "Reply all", "Forward", "Archive", "Delete"],
                messages: messages.map { message in
                    ThreadMessageModel(
                        id: message.id.rawValue,
                        sender: message.from.rawValue,
                        senderDisplayName: message.fromDisplayName,
                        replyTo: message.replyTo?.rawValue,
                        body: message.bodyHTML.map(EmailBodyInput.html) ?? .plainText(message.body)
                    )
                },
                categoryLabel: ThreadDetailModel.categoryLabel(selected: nil, messages: messages)
            ),
            aiIndexStatus: aiIndex,
            requiresAccountSetup: false,
            accountIdentity: MailboxAccountIdentity(displayName: "Personal", email: "me@example.com")
        )
    }
    #endif

    public static func designPreview() -> InboxViewModel {
        let fixtureDate: (String) -> Date = { value in
            ISO8601DateFormatter().date(from: value)!
        }
        let rows = [
            designRow(
                id: "jessica-intro",
                sender: "Jessica Sun",
                subject: "Intro Emily <> Max",
                preview: "Hi Emily, I'd like to introduce you to Max...",
                category: .personal,
                isUnread: true,
                isPinned: false,
                dateLabel: "10:24 AM",
                smartPriority: .high,
                requiresAction: true,
                smartConfidence: 0.96,
                sentAt: fixtureDate("2026-07-22T08:24:00Z")
            ),
            designRow(
                id: "diana-kickoff",
                sender: "Diana Jones",
                subject: "Q3 planning kickoff",
                preview: "Please confirm whether you can join tomorrow...",
                category: .personal,
                isUnread: true,
                isPinned: false,
                dateLabel: "10:02 AM",
                requiresAction: true,
                smartConfidence: 0.91,
                sentAt: fixtureDate("2026-07-22T08:02:00Z")
            ),
            designRow(
                id: "stratechery",
                sender: "Stratechery by Ben Thompson",
                subject: "Big Tech's infrastructure moment",
                preview: "A deep dive into compute, power, and...",
                category: .newsletter,
                isUnread: true,
                isPinned: false,
                dateLabel: "9:48 AM",
                smartPriority: .high,
                smartConfidence: 0.21,
                sentAt: fixtureDate("2026-07-22T07:48:00Z")
            ),
            designRow(
                id: "maria-checkin",
                sender: "Maria Chen",
                subject: "Coffee next week?",
                preview: "Would Tuesday morning work for you?",
                category: .personal,
                isUnread: true,
                isPinned: false,
                dateLabel: "9:31 AM",
                smartConfidence: 0.88,
                sentAt: fixtureDate("2026-07-22T07:31:00Z")
            ),
            designRow(
                id: "github-pr",
                sender: "GitHub",
                subject: "Pull request #482 opened",
                preview: "harper/ux polish · 2 commits",
                category: .notification,
                isUnread: true,
                isPinned: false,
                dateLabel: "9:15 AM",
                smartConfidence: 0.98,
                sentAt: fixtureDate("2026-07-22T07:15:00Z"),
                threadMessageCount: 3
            ),
            designRow(
                id: "lenny-newsletter",
                sender: "Lenny's Newsletter",
                subject: "The psychology of good product decisions",
                preview: "In this week's edition, Lenny explores...",
                category: .newsletter,
                isUnread: true,
                isPinned: false,
                dateLabel: "8:46 AM",
                smartConfidence: 0.94,
                sentAt: fixtureDate("2026-07-22T06:46:00Z")
            ),
            designRow(
                id: "calendar-invitation",
                sender: "Nadia Rieben",
                subject: "Invitation: Product review",
                preview: "Thursday, 23 July · 14:00–14:45",
                category: .invitation,
                isUnread: true,
                isPinned: false,
                dateLabel: "8:20 AM",
                smartConfidence: 0.97,
                sentAt: fixtureDate("2026-07-22T06:20:00Z")
            ),
            designRow(
                id: "calendar-response",
                sender: "Alexander Denchev",
                subject: "Accepted: Product review",
                preview: "Alexander Denchev accepted this invitation.",
                category: .invitationResponse,
                isUnread: true,
                isPinned: false,
                dateLabel: "8:05 AM",
                smartConfidence: 0.99,
                sentAt: fixtureDate("2026-07-22T06:05:00Z")
            ),
            designRow(
                id: "john-update",
                sender: "John Smith",
                subject: "Project update & next steps",
                preview: "Thanks for the great sync yesterday. Here...",
                category: .personal,
                isUnread: true,
                isPinned: false,
                dateLabel: "Yesterday",
                sentAt: fixtureDate("2026-07-21T14:20:00Z")
            ),
            designRow(
                id: "linear-issue",
                sender: "Linear",
                subject: "Issue MA-128 moved to In Review",
                preview: "Design system tokens",
                category: .notification,
                isUnread: true,
                isPinned: false,
                dateLabel: "Jul 20",
                sentAt: fixtureDate("2026-07-20T12:10:00Z")
            ),
            designRow(
                id: "slack-digest",
                sender: "no-reply@slack.com",
                subject: "Slack digest: 5 new highlights",
                preview: "You have a new mention and 4 updates.",
                category: .notification,
                isUnread: false,
                isPinned: false,
                dateLabel: "Jul 16",
                sentAt: fixtureDate("2026-07-16T09:30:00Z")
            ),
            designRow(
                id: "june-receipt",
                sender: "SBB CFF FFS",
                subject: "Your ticket receipt",
                preview: "Thank you for travelling with SBB.",
                category: .receipt,
                isUnread: false,
                isPinned: false,
                dateLabel: "Jun 28",
                sentAt: fixtureDate("2026-06-28T08:00:00Z")
            )
        ]
        let aiIndex = AIIndexStatusModel(
            snapshot: AIIndexStatusSnapshot(
                state: .ready,
                indexedMessageCount: 152_834,
                providerID: "local-search",
                modelID: "built-in-local-embeddings",
                isStale: false,
                localOnly: true
            )
        )

        return InboxViewModel(
            chrome: .default,
            sidebarItems: SidebarItemModel.defaultItems(
                unreadCounts: SidebarUnreadCounts(rows: rows),
                pendingApprovalCount: 12,
                aiIndexWarningCount: nil
            ),
            classicRows: rows,
            selectedThread: ThreadDetailModel(
                subject: "Intro Emily <> Max",
                participants: ["Jessica Sun", "Emily Jones", "Max Harper"],
                summaryStatus: "Ready",
                actionItems: [
                    "Emily: Reply if you're open to a short intro this week.",
                    "Max: Prepare a brief overview of BB8 for the intro.",
                    "Jessica: Follow up if no response by end of week."
                ],
                availableActions: ["Reply", "Reply all", "Forward", "Archive", "Delete"],
                messages: [
                    ThreadMessageModel(
                        id: "jessica-intro",
                        sender: "jessica@example.com",
                        senderDisplayName: "Jessica Sun",
                        dateLabel: "10:24 AM",
                        body: .plainText("""
                        Hi Emily,

                        I'd like to introduce you to Max Harper. Max is the founder and CEO of BB8, an AI-native financial planning platform for founders and finance teams.

                        Max, Emily is Head of Strategic Finance at AAA Capital. Her team helps portfolio companies model, plan, and grow with confidence.

                        Would love to see if there's a fit for a quick intro this week.

                        Best,
                        Jessica
                        """)
                    )
                ]
            ),
            aiIndexStatus: aiIndex,
            requiresAccountSetup: false,
            accountIdentity: MailboxAccountIdentity(displayName: "Personal", email: "me@example.com")
        )
    }

#if DEBUG
    /// A deterministic, credential-free mailbox large enough to exercise native
    /// list recycling and fast scrolling in the packaged debug app.
    public static func debugScrollProfilePreview() -> InboxViewModel {
        let preview = designPreview()
        let rows = (0..<40).flatMap { page in
            preview.classicRows.map { row in
                MessageRowModel(
                    id: "scroll-profile-\(page)-\(row.id)",
                    sender: row.sender,
                    senderDisplayName: row.senderDisplayName,
                    subject: row.subject,
                    preview: row.preview,
                    category: row.category,
                    categoryLabel: row.categoryLabel,
                    smartPriority: row.smartPriority,
                    requiresAction: row.requiresAction,
                    smartConfidence: row.smartConfidence,
                    isUnread: row.isUnread,
                    isPinned: row.isPinned,
                    dateLabel: row.dateLabel,
                    sentAt: row.sentAt,
                    actions: row.actions,
                    threadMessageCount: row.threadMessageCount
                )
            }
        }

        return InboxViewModel(
            chrome: preview.chrome,
            sidebarItems: SidebarItemModel.defaultItems(
                unreadCounts: SidebarUnreadCounts(rows: rows),
                pendingApprovalCount: 12,
                aiIndexWarningCount: nil
            ),
            classicRows: rows,
            selectedThread: preview.selectedThread,
            aiIndexStatus: preview.aiIndexStatus,
            requiresAccountSetup: false,
            accountIdentity: preview.accountIdentity,
            totalRowCount: rows.count
        )
    }
#endif

    public func rows(for destination: PlainpostDestination) -> [MessageRowModel] {
        switch destination {
        #if os(macOS)
        case .calendar: []
        #endif
        case .smartInbox, .allInboxes:
            classicRows
        case .sent:
            sentRows
        case .drafts, .scheduled, .reminders, .archive, .trash, .approvalQueue, .aiIndexStatus, .settings:
            []
        }
    }

    public func rows(for destination: PlainpostDestination, matching query: String) -> [MessageRowModel] {
        let normalizedQuery = query.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !normalizedQuery.isEmpty else {
            return rows(for: destination)
        }

        return rows(for: destination).filter { row in
            [row.sender, row.subject, row.preview, row.body].contains { value in
                value.range(
                    of: normalizedQuery,
                    options: [.caseInsensitive, .diacriticInsensitive]
                ) != nil
            }
        }
    }

    public func thread(for destination: PlainpostDestination) -> ThreadDetailModel {
        if destination == .smartInbox || destination == .allInboxes
            || destination == .sent || destination == .archive {
            return selectedThread
        }

        guard let row = rows(for: destination).first else {
            return ThreadDetailModel(
                subject: "No conversation selected",
                participants: [],
                summaryStatus: "Not summarized",
                actionItems: [],
                availableActions: [],
                categoryLabel: destination.title
            )
        }

        return ThreadDetailModel(
            subject: row.subject,
            participants: [row.sender],
            summaryStatus: "Not summarized",
            actionItems: [],
            availableActions: ["Archive", "Delete", row.isUnread ? "Mark read" : "Mark unread"],
            messages: [
                ThreadMessageModel(
                    id: "thread_\(row.id)",
                    sender: row.sender,
                    senderDisplayName: row.senderDisplayName,
                    dateLabel: row.readerDateLabel,
                    sentAt: row.sentAt,
                    body: row.bodyHTML.map(EmailBodyInput.html) ?? .plainText(row.body)
                )
            ],
            categoryLabel: row.categoryLabel
        )
    }

    private static func designRow(
        id: String,
        sender: String,
        subject: String,
        preview: String,
        category: SmartCategory,
        isUnread: Bool,
        isPinned: Bool,
        dateLabel: String,
        smartPriority: SmartPriority = .normal,
        requiresAction: Bool = false,
        smartConfidence: Double? = nil,
        sentAt: Date? = nil,
        threadMessageCount: Int = 1
    ) -> MessageRowModel {
        MessageRowModel(
            id: id,
            sender: sender,
            subject: subject,
            preview: preview,
            category: category,
            categoryLabel: category.displayName,
            smartPriority: smartPriority,
            requiresAction: requiresAction,
            smartConfidence: smartConfidence,
            isUnread: isUnread,
            isPinned: isPinned,
            dateLabel: dateLabel,
            sentAt: sentAt,
            actions: MessageRowActionModel.defaultActions(isUnread: isUnread),
            threadMessageCount: threadMessageCount
        )
    }
}

public struct MailboxAccountIdentity: Equatable, Sendable {
    public let displayName: String
    public let email: String

    public init(displayName: String, email: String) {
        self.displayName = displayName
        self.email = email
    }
}

public struct InboxChromeModel: Equatable, Sendable {
    public let title: String
    public let subtitle: String
    public let searchPrompt: String
    public let toolbarActions: [InboxToolbarActionModel]

    public init(
        title: String,
        subtitle: String,
        searchPrompt: String,
        toolbarActions: [InboxToolbarActionModel]
    ) {
        self.title = title
        self.subtitle = subtitle
        self.searchPrompt = searchPrompt
        self.toolbarActions = toolbarActions
    }

    public static let `default` = InboxChromeModel(
        title: "Plainpost",
        subtitle: "Unified local inbox",
        searchPrompt: "Search mail, people, labels, or commands",
        toolbarActions: [
            InboxToolbarActionModel(id: "sync", title: "Sync", systemImage: "arrow.triangle.2.circlepath"),
            InboxToolbarActionModel(id: "compose", title: "Compose", systemImage: "square.and.pencil"),
            InboxToolbarActionModel(id: "approvals", title: ApprovalsCopy.title, systemImage: ApprovalsCopy.systemImage),
            InboxToolbarActionModel(id: "command_center", title: "Command Center", systemImage: "command")
        ]
    )
}

public struct InboxToolbarActionModel: Equatable, Sendable, Identifiable {
    public let id: String
    public let title: String
    public let systemImage: String

    public init(id: String, title: String, systemImage: String) {
        self.id = id
        self.title = title
        self.systemImage = systemImage
    }
}

public struct SidebarItemModel: Equatable, Sendable, Identifiable {
    public let id: String
    public let title: String
    public let badge: Int?

    public init(title: String, badge: Int? = nil) {
        self.id = title
        self.title = title
        self.badge = badge
    }

    public static func defaultItems(
        unreadCounts: SidebarUnreadCounts,
        pendingApprovalCount: Int,
        aiIndexWarningCount: Int? = nil
    ) -> [SidebarItemModel] {
        [
            SidebarItemModel(title: "Smart Inbox", badge: unreadCounts.total),
            SidebarItemModel(title: "All Inboxes", badge: unreadCounts.total),
            SidebarItemModel(title: "Drafts"),
            SidebarItemModel(title: "Sent"),
            SidebarItemModel(title: "Archive"),
            SidebarItemModel(title: "Trash"),
            SidebarItemModel(title: "Agent approvals", badge: pendingApprovalCount),
            SidebarItemModel(title: "Labels"),
            SidebarItemModel(title: "AI Index Status", badge: aiIndexWarningCount),
            SidebarItemModel(title: "Settings")
        ]
    }
}

extension InboxViewModel {
    /// A sidebar item's badge, by its destination's title, as the sidebar shows it.
    func sidebarBadge(for destination: PlainpostDestination) -> Int? {
        sidebarItems.first { $0.title == destination.title }?.badge
    }

    /// The unread counts the sidebar items carry, for the Mac drawer.
    var sidebarUnreadCounts: SidebarUnreadCounts {
        SidebarUnreadCounts(total: sidebarBadge(for: .allInboxes) ?? 0)
    }
}

/// The Inbox's unread conversations, as the sidebar and the drawer badge them.
public struct SidebarUnreadCounts: Equatable, Sendable {
    public let total: Int

    public init(messages: [MessageSummary]) {
        total = messages.lazy.filter { !$0.isSeen }.count
    }

    public init(rows: [MessageRowModel]) {
        total = rows.lazy.filter(\.isUnread).count
    }

    init(mailboxCounts: MailboxUnreadConversationCounts) {
        total = mailboxCounts.total
    }

    init(total: Int) {
        self.total = total
    }

    func adjustingUnread(by delta: Int) -> Self {
        Self(total: max(0, total + delta))
    }
}

public struct AIIndexStatusModel: Equatable, Sendable {
    /// "152,834 messages indexed": grouped in the English the copy is written in, whatever the region, as the
    /// Sync Node's storage line is.
    static func indexedDetail(_ count: Int) -> String {
        let number = count.formatted(.number.grouping(.automatic).locale(Locale(identifier: "en_US")))
        return "\(number) \(count == 1 ? "message" : "messages") indexed"
    }

    public let title: String
    public let detail: String
    public let needsAttention: Bool

    public init(snapshot: AIIndexStatusSnapshot) {
        self.needsAttention = snapshot.isStale || snapshot.state != .ready
        self.detail = Self.indexedDetail(snapshot.indexedMessageCount)
        switch snapshot.state {
        case .notBuilt:
            self.title = "AI index not built"
        case .paused:
            self.title = "AI index paused"
        case .rebuilding:
            self.title = "AI index rebuilding"
        case .ready:
            self.title = "AI index ready"
        case .failed:
            self.title = "AI index failed"
        }
    }
}

public struct MessageRowModel: Equatable, Sendable, Identifiable {
    public let id: String
    public let sender: String
    public let senderDisplayName: String?
    public let subject: String
    public let preview: String
    public let category: SmartCategory
    public let categoryLabel: String
    public let smartPriority: SmartPriority
    public let requiresAction: Bool
    public let smartConfidence: Double?
    public let isUnread: Bool
    public let isPinned: Bool
    public let hasEffectiveLabels: Bool
    /// The trailing date. A date-grouped list sets it to the time under Today and Yesterday
    /// (`MailListDateGrouping`).
    public internal(set) var dateLabel: String
    public let sentAt: Date?
    public let actions: [MessageRowActionModel]
    public let threadMessageCount: Int
    /// A Node-backed account's change to this message was admitted by the
    /// Sync Node, or may have reached it, and is not confirmed yet. Projected
    /// from the shared store's mail-intent journal; never set for Direct mail
    /// or for a change still waiting to be sent.
    public private(set) var isWaitingForNode = false
    /// Some copy of the message carries \\Flagged.
    public private(set) var isFlagged = false
    /// When a reminder on this conversation came back, while it's unseen: the "Reminder" chip,
    /// and the order on top of Important.
    public private(set) var returnedReminderAt: Date?
    public var isReturnedReminder: Bool { returnedReminderAt != nil }
    /// The labels a row shows: the thread's, once each, without Pinned (a state, not a label).
    public private(set) var labelTitles: [String] = []
    /// The account whose mailbox holds the message, when the list knows it.
    public let accountID: AccountID?
    /// The message's thread, which an unsent reply's draft names.
    public internal(set) var threadID: String?

    public init(
        id: String,
        sender: String,
        senderDisplayName: String? = nil,
        subject: String,
        preview: String,
        body: String? = nil,
        bodyHTML: String? = nil,
        category: SmartCategory,
        categoryLabel: String,
        smartPriority: SmartPriority = .normal,
        requiresAction: Bool = false,
        smartConfidence: Double? = nil,
        isUnread: Bool,
        isPinned: Bool,
        hasEffectiveLabels: Bool = false,
        dateLabel: String,
        sentAt: Date? = nil,
        actions: [MessageRowActionModel],
        threadMessageCount: Int = 1,
        accountID: AccountID? = nil
    ) {
        self.id = id
        self.sender = sender
        self.senderDisplayName = senderDisplayName
        self.subject = subject
        self.preview = preview
        self.category = category
        self.categoryLabel = categoryLabel
        self.smartPriority = smartPriority
        self.requiresAction = requiresAction
        self.smartConfidence = smartConfidence
        self.isUnread = isUnread
        self.isPinned = isPinned
        self.hasEffectiveLabels = hasEffectiveLabels
        self.dateLabel = dateLabel
        self.sentAt = sentAt
        self.actions = actions
        self.threadMessageCount = threadMessageCount
        self.accountID = accountID
    }

    public func withWaitingForNode(_ waiting: Bool) -> MessageRowModel {
        var copy = self
        copy.isWaitingForNode = waiting
        return copy
    }

    /// The row with these labels, as `shownLabels` would show them (previews and tests).
    func replacing(labelTitles: [String]) -> MessageRowModel {
        var copy = self
        copy.labelTitles = Self.shownLabels(labelTitles)
        return copy
    }

    public func replacing(isFlagged: Bool) -> MessageRowModel {
        var copy = self
        copy.isFlagged = isFlagged
        return copy
    }

    /// Compatibility accessors for previews and older callers. List state never
    /// retains complete body data; reader content is fetched by conversation ID.
    public var body: String { preview }
    public var bodyHTML: String? { nil }

    public init(message: MailboxListMessage) {
        let isUnread = !message.isSeen
        self.init(
            id: message.id.rawValue,
            sender: message.from.rawValue,
            senderDisplayName: message.fromDisplayName,
            subject: message.subject,
            preview: message.preview,
            category: message.smartCategory,
            categoryLabel: message.smartCategory.displayName,
            smartPriority: message.smartPriority,
            requiresAction: message.smartRequiresAction,
            smartConfidence: message.smartConfidence,
            isUnread: isUnread,
            isPinned: message.labels.contains { $0.caseInsensitiveCompare("Pinned") == .orderedSame },
            hasEffectiveLabels: !message.labels.isEmpty,
            dateLabel: MailTimestampFormatter.inboxLabel(for: message.sentAt),
            sentAt: message.sentAt,
            actions: MessageRowActionModel.defaultActions(isUnread: isUnread),
            accountID: message.accountID
        )
        isFlagged = message.isFlagged
        returnedReminderAt = message.returnedReminderAt
        labelTitles = Self.shownLabels(message.labels)
        threadID = message.threadID?.rawValue
    }

    /// A conversation row as the core answers it (`MailboxRows`, client-runtime B3): the row
    /// `threadedRows` would build, its labels already as `shownLabels` shows them.
    init(row: CoreAPIV1.ConversationRow) {
        let category = SmartCategory(rawValue: row.category) ?? .unknown
        let sentAt = row.sentAt.map { Date(timeIntervalSince1970: $0) }
        self.init(
            id: row.id,
            sender: row.sender,
            senderDisplayName: row.senderDisplayName,
            subject: row.subject,
            preview: row.preview,
            category: category,
            categoryLabel: category.displayName,
            smartPriority: SmartPriority(rawValue: row.smartPriority) ?? .normal,
            requiresAction: row.requiresAction,
            smartConfidence: row.smartConfidence,
            isUnread: row.isUnread,
            isPinned: row.isPinned,
            hasEffectiveLabels: row.hasEffectiveLabels,
            dateLabel: MailTimestampFormatter.inboxLabel(for: sentAt),
            sentAt: sentAt,
            actions: MessageRowActionModel.defaultActions(isUnread: row.isUnread),
            threadMessageCount: row.threadMessageCount,
            accountID: row.accountID.map { AccountID($0) }
        )
        isFlagged = row.isFlagged
        returnedReminderAt = row.returnedReminderAt.map { Date(timeIntervalSince1970: $0) }
        labelTitles = row.labelTitles
        threadID = row.threadID
    }

    public init(message: MessageSummary) {
        let isUnread = !message.isSeen
        self.init(
            id: message.id.rawValue,
            sender: message.from.rawValue,
            senderDisplayName: message.fromDisplayName,
            subject: message.subject,
            preview: message.preview,
            body: message.body,
            bodyHTML: message.bodyHTML,
            category: message.smartCategory,
            categoryLabel: message.smartCategory.displayName,
            smartPriority: .normal,
            requiresAction: false,
            smartConfidence: nil,
            isUnread: isUnread,
            isPinned: message.labels.contains { $0.caseInsensitiveCompare("Pinned") == .orderedSame },
            hasEffectiveLabels: !message.labels.isEmpty,
            dateLabel: MailTimestampFormatter.inboxLabel(for: message.sentAt),
            sentAt: message.sentAt,
            actions: MessageRowActionModel.defaultActions(isUnread: isUnread)
        )
        isFlagged = message.isFlagged
        threadID = message.threadID?.rawValue
    }

    public static func threadedRows(from messages: [MessageSummary]) -> [MessageRowModel] {
        let groups = Dictionary(grouping: messages) { threadGroupingKey(for: $0) }
        return groups.values.compactMap { group in
            guard let newest = group.max(by: { lhs, rhs in
                let lhsDate = lhs.sentAt ?? .distantPast
                let rhsDate = rhs.sentAt ?? .distantPast
                return lhsDate == rhsDate ? lhs.id.rawValue < rhs.id.rawValue : lhsDate < rhsDate
            }) else { return nil }
            let newestRow = MessageRowModel(message: newest)
            var threaded = MessageRowModel(
                id: newestRow.id,
                sender: newestRow.sender,
                senderDisplayName: newestRow.senderDisplayName,
                subject: newestRow.subject,
                preview: newestRow.preview,
                body: newestRow.body,
                bodyHTML: newestRow.bodyHTML,
                category: newestRow.category,
                categoryLabel: newestRow.categoryLabel,
                smartPriority: newestRow.smartPriority,
                requiresAction: newestRow.requiresAction,
                smartConfidence: newestRow.smartConfidence,
                isUnread: group.contains { !$0.isSeen },
                isPinned: group.contains { $0.labels.contains { $0.caseInsensitiveCompare("Pinned") == .orderedSame } },
                hasEffectiveLabels: group.contains { !$0.labels.isEmpty },
                dateLabel: newestRow.dateLabel,
                sentAt: newestRow.sentAt,
                actions: MessageRowActionModel.defaultActions(isUnread: group.contains { !$0.isSeen }),
                threadMessageCount: group.count
            )
            threaded.isFlagged = newestRow.isFlagged
            threaded.labelTitles = shownLabels(group.flatMap(\.labels))
            threaded.threadID = newestRow.threadID
            return threaded
        }
        .sorted { lhs, rhs in
            let lhsDate = lhs.sentAt ?? .distantPast
            let rhsDate = rhs.sentAt ?? .distantPast
            return lhsDate == rhsDate ? lhs.id < rhs.id : lhsDate > rhsDate
        }
    }

    public static func threadedRows(pinningReturnedReminders: Bool = false, from messages: [MailboxListMessage]) -> [MessageRowModel] {
        let groups = Dictionary(grouping: messages) { message -> String in
            guard let threadID = message.threadID?.rawValue else {
                return "message_\(message.id.rawValue)"
            }
            return threadID.hasPrefix("thr_uid_")
                ? "legacy_subject_\(MailThreading.normalizedSubject(message.subject))"
                : threadID
        }
        return groups.values.compactMap { group in
            guard let newest = group.max(by: { lhs, rhs in
                let lhsDate = lhs.sentAt ?? .distantPast
                let rhsDate = rhs.sentAt ?? .distantPast
                return lhsDate == rhsDate ? lhs.id.rawValue < rhs.id.rawValue : lhsDate < rhsDate
            }) else { return nil }
            let row = MessageRowModel(message: newest)
            let isUnread = group.contains { !$0.isSeen }
            var threaded = MessageRowModel(
                id: row.id,
                sender: row.sender,
                senderDisplayName: row.senderDisplayName,
                subject: row.subject,
                preview: row.preview,
                category: row.category,
                categoryLabel: row.categoryLabel,
                smartPriority: row.smartPriority,
                requiresAction: row.requiresAction,
                smartConfidence: row.smartConfidence,
                isUnread: isUnread,
                isPinned: group.contains { message in
                    message.labels.contains { $0.caseInsensitiveCompare("Pinned") == .orderedSame }
                },
                hasEffectiveLabels: group.contains { !$0.labels.isEmpty },
                dateLabel: row.dateLabel,
                sentAt: row.sentAt,
                actions: MessageRowActionModel.defaultActions(isUnread: isUnread),
                threadMessageCount: group.count,
                accountID: row.accountID
            )
            threaded.isFlagged = row.isFlagged
            threaded.returnedReminderAt = group.compactMap(\.returnedReminderAt).max()
            threaded.labelTitles = shownLabels(group.flatMap(\.labels))
            threaded.threadID = row.threadID
            return threaded
        }.sorted { lhs, rhs in
            if pinningReturnedReminders, lhs.returnedReminderAt != rhs.returnedReminderAt {
                return (lhs.returnedReminderAt ?? .distantPast) > (rhs.returnedReminderAt ?? .distantPast)
            }
            let lhsDate = lhs.sentAt ?? .distantPast
            let rhsDate = rhs.sentAt ?? .distantPast
            return lhsDate == rhsDate ? lhs.id < rhs.id : lhsDate > rhsDate
        }
    }

    public static func threadGroupingKey(for message: MessageSummary) -> String {
        MailThreading.listGroupKey(for: message)
    }

    public func replacing(isUnread: Bool) -> MessageRowModel {
        var copy = MessageRowModel(
            id: id,
            sender: sender,
            senderDisplayName: senderDisplayName,
            subject: subject,
            preview: preview,
            category: category,
            categoryLabel: categoryLabel,
            smartPriority: smartPriority,
            requiresAction: requiresAction,
            smartConfidence: smartConfidence,
            isUnread: isUnread,
            isPinned: isPinned,
            hasEffectiveLabels: hasEffectiveLabels,
            dateLabel: dateLabel,
            sentAt: sentAt,
            actions: MessageRowActionModel.defaultActions(isUnread: isUnread),
            threadMessageCount: threadMessageCount,
            accountID: accountID
        )
        copy.isFlagged = isFlagged
        copy.returnedReminderAt = returnedReminderAt
        copy.labelTitles = labelTitles
        copy.isWaitingForNode = isWaitingForNode
        copy.threadID = threadID
        return copy
    }

    static func shownLabels(_ labels: [String]) -> [String] {
        var seen = Set<String>()
        return labels.filter {
            $0.caseInsensitiveCompare("Pinned") != .orderedSame && seen.insert($0.lowercased()).inserted
        }
    }

    /// Whether `keys` (`ReplyDraftMarkers.keys`) name this row's conversation.
    func showsReplyDraft(in keys: Set<String>) -> Bool {
        keys.contains(threadID ?? id)
    }

    /// "Auto Draft" shows when nothing the user wrote does: their own "Draft" wins.
    func showsAutoDraft(in keys: Set<String>, replyDraftKeys: Set<String>) -> Bool {
        !showsReplyDraft(in: replyDraftKeys) && keys.contains(threadID ?? id)
    }

    public var readerDateLabel: String {
        sentAt.map { MailTimestampFormatter.readerLabel(for: $0) } ?? dateLabel
    }
}

public struct MessageRowActionModel: Equatable, Sendable, Identifiable {
    public let id: String
    public let title: String
    public let systemImage: String
    public let action: InboxMailAction

    public init(id: String, title: String, systemImage: String, action: InboxMailAction) {
        self.id = id
        self.title = title
        self.systemImage = systemImage
        self.action = action
    }

    public static func defaultActions(isUnread: Bool) -> [MessageRowActionModel] {
        [
            isUnread
                ? MessageRowActionModel(id: "mark_read", title: "Mark read", systemImage: "envelope.open", action: .markRead)
                : MessageRowActionModel(id: "mark_unread", title: "Mark unread", systemImage: "envelope.badge", action: .markUnread),
            MessageRowActionModel(id: "archive", title: "Done", systemImage: "checkmark", action: .archive),
            MessageRowActionModel(id: "delete", title: "Delete", systemImage: "trash", action: .delete)
        ]
    }
}

public struct ThreadDetailModel: Equatable, Sendable {
    public let subject: String
    public let participants: [String]
    public let summaryStatus: String
    public let actionItems: [String]
    public let availableActions: [String]
    public internal(set) var messages: [ThreadMessageModel]
    public let categoryLabel: String
    /// The conversation's drafts on the server (a reply saved to Drafts, here or by another device or app),
    /// oldest first. They are never among `messages`: the reply offers them (`ComposeCoordinator.draftOffer`).
    public let drafts: [ThreadDraftModel]

    public init(
        subject: String,
        participants: [String],
        summaryStatus: String,
        actionItems: [String],
        availableActions: [String],
        messages: [ThreadMessageModel] = [],
        categoryLabel: String = "",
        drafts: [ThreadDraftModel] = []
    ) {
        self.subject = subject
        self.participants = participants
        self.summaryStatus = summaryStatus
        self.actionItems = actionItems
        self.availableActions = availableActions
        self.messages = messages
        self.categoryLabel = categoryLabel
        self.drafts = drafts
    }
}

/// A draft the server holds for a conversation, as the reply continues it: who it's to, its subject and text, what
/// it answers, and the server copy the continuing reply takes over (and so replaces, then erases on send).
public struct ThreadDraftModel: Equatable, Sendable, Identifiable {
    /// The draft's message ID.
    public let id: String
    public let accountID: AccountID
    public let to: [String]
    public let cc: [String]
    public let bcc: [String]
    public let subject: String
    public let bodyText: String
    public let inReplyTo: String?
    public let sentAt: Date?
    public let serverCopy: ServerDraftCopy
    /// This device's draft whose server copy it is; nil for another device's or app's draft.
    public let localDraftID: String?

    public init(
        id: String, accountID: AccountID, to: [String], cc: [String] = [], bcc: [String] = [], subject: String,
        bodyText: String, inReplyTo: String? = nil, sentAt: Date? = nil, serverCopy: ServerDraftCopy,
        localDraftID: String? = nil
    ) {
        self.id = id
        self.accountID = accountID
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.bodyText = bodyText
        self.inReplyTo = inReplyTo
        self.sentAt = sentAt
        self.serverCopy = serverCopy
        self.localDraftID = localDraftID
    }

    init(_ draft: ThreadServerDraft) {
        let message = draft.message
        self.init(
            id: message.id.rawValue, accountID: draft.accountID, to: message.to.map(\.rawValue),
            cc: message.cc.map(\.rawValue), bcc: message.bcc.map(\.rawValue), subject: message.subject,
            bodyText: message.body, inReplyTo: message.inReplyTo, sentAt: message.sentAt,
            serverCopy: ServerDraftCopy(mailboxPath: draft.mailboxPath, uid: draft.uid),
            localDraftID: draft.draftID?.rawValue
        )
    }
}

public struct ThreadMessageModel: Equatable, Sendable, Identifiable {
    public let id: String
    public let sender: String
    public let senderDisplayName: String?
    public let replyTo: String?
    public let dateLabel: String
    /// When it was sent, for the reader's short dates (`MailTimestampFormatter.compactLabel`);
    /// nil where only `dateLabel` is known.
    public let sentAt: Date?
    public let bodyKind: EmailBodyKind
    public let safeBodyText: String
    public let safeHTML: String?
    public let blockedRemoteImageURLs: [String]
    public let translationSourceFingerprint: String
    public let sourceThreadID: ThreadID?
    public let rfcMessageID: String?
    public let inReplyTo: String?
    public let references: [String]
    public let attachments: [MailAttachment]
    public let to: [String]
    public let cc: [String]
    /// Unseen when the conversation was read in: the Mac reader lands on the first such message.
    public var isUnread = false
    let deferredBody: EmailBodyInput?
    /// The large body parts the open didn't read, because the reader doesn't land on the message (client-runtime
    /// C3, P4): it shows its preview until the reader scrolls to it, then reads them
    /// (`InboxProjectionRepository.messageWithBody`).
    var unreadBodyParts: [CoreAPIV1.BodyPart] = []
    /// The message waits for its large body: `withBodies` gives the whole message.
    var awaitsBody: Bool { !unreadBodyParts.isEmpty }

    public init(
        id: String,
        sender: String,
        senderDisplayName: String? = nil,
        replyTo: String? = nil,
        dateLabel: String = "",
        sentAt: Date? = nil,
        body: EmailBodyInput,
        sourceThreadID: ThreadID? = nil,
        rfcMessageID: String? = nil,
        inReplyTo: String? = nil,
        references: [String] = [],
        attachments: [MailAttachment] = [],
        to: [String] = [],
        cc: [String] = []
    ) {
        let rendered = EmailBodyRenderer.render(body)
        self.init(
            id: id,
            sender: sender,
            senderDisplayName: senderDisplayName,
            replyTo: replyTo,
            dateLabel: dateLabel,
            sentAt: sentAt,
            renderedBody: rendered,
            translationSourceFingerprint: MailTranslationFingerprint.source(
                messageID: MessageID(id),
                body: body
            ),
            sourceThreadID: sourceThreadID,
            rfcMessageID: rfcMessageID,
            inReplyTo: inReplyTo,
            references: references,
            attachments: attachments,
            to: to,
            cc: cc
        )
    }

    init(
        id: String,
        sender: String,
        senderDisplayName: String? = nil,
        replyTo: String? = nil,
        dateLabel: String = "",
        sentAt: Date? = nil,
        renderedBody: RenderedEmailBody,
        translationSourceFingerprint: String? = nil,
        sourceThreadID: ThreadID? = nil,
        rfcMessageID: String? = nil,
        inReplyTo: String? = nil,
        references: [String] = [],
        attachments: [MailAttachment] = [],
        to: [String] = [],
        cc: [String] = []
    ) {
        self.id = id
        self.sender = sender
        self.senderDisplayName = senderDisplayName
        self.replyTo = replyTo
        self.dateLabel = dateLabel
        self.sentAt = sentAt
        self.bodyKind = renderedBody.kind
        self.safeBodyText = renderedBody.safeText
        self.safeHTML = renderedBody.safeHTML
        self.blockedRemoteImageURLs = renderedBody.blockedRemoteImageURLs
        self.translationSourceFingerprint = translationSourceFingerprint
            ?? MailTranslationFingerprint.source(
                messageID: MessageID(id),
                renderedBody: renderedBody
            )
        self.sourceThreadID = sourceThreadID
        self.rfcMessageID = rfcMessageID
        self.inReplyTo = inReplyTo
        self.references = references
        self.attachments = attachments
        self.to = to
        self.cc = cc
        self.deferredBody = nil
    }

    init(
        id: String,
        sender: String,
        senderDisplayName: String? = nil,
        replyTo: String? = nil,
        dateLabel: String = "",
        sentAt: Date? = nil,
        deferredBody: EmailBodyInput,
        fallbackText: String,
        blockedRemoteImageURLs: [String],
        translationSourceFingerprint: String? = nil,
        sourceThreadID: ThreadID? = nil,
        rfcMessageID: String? = nil,
        inReplyTo: String? = nil,
        references: [String] = [],
        attachments: [MailAttachment] = [],
        to: [String] = [],
        cc: [String] = [],
        isUnread: Bool = false
    ) {
        self.id = id
        self.sender = sender
        self.senderDisplayName = senderDisplayName
        self.replyTo = replyTo
        self.dateLabel = dateLabel
        self.sentAt = sentAt
        self.isUnread = isUnread
        self.bodyKind = switch deferredBody {
        case .html: .html
        case .plainText: .plainText
        }
        self.safeBodyText = fallbackText
        self.safeHTML = nil
        self.blockedRemoteImageURLs = blockedRemoteImageURLs
        self.translationSourceFingerprint = translationSourceFingerprint
            ?? MailTranslationFingerprint.source(
                messageID: MessageID(id),
                body: deferredBody
            )
        self.sourceThreadID = sourceThreadID
        self.rfcMessageID = rfcMessageID
        self.inReplyTo = inReplyTo
        self.references = references
        self.attachments = attachments
        self.to = to
        self.cc = cc
        self.deferredBody = deferredBody
    }

    /// The message with the bodies its open left unread (`unreadBodyParts`); a part not left unread keeps what it
    /// holds. Nil bodies read as a message without them (deleted since the open).
    func withBodies(plain loadedPlain: String?, html loadedHTML: String?) -> ThreadMessageModel {
        guard awaitsBody else { return self }
        let plain = unreadBodyParts.contains(.plain) ? loadedPlain ?? "" : safeBodyText
        let html: String?
        if unreadBodyParts.contains(.html) {
            html = loadedHTML
        } else if case .html(let held)? = deferredBody {
            html = held
        } else {
            html = nil
        }
        var whole = ThreadMessageModel(
            id: id, sender: sender, senderDisplayName: senderDisplayName, replyTo: replyTo, dateLabel: dateLabel,
            sentAt: sentAt, deferredBody: html.map(EmailBodyInput.html) ?? .plainText(plain), fallbackText: plain,
            blockedRemoteImageURLs: html.map(EmailBodyRenderer.remoteImageURLs(inHTML:)) ?? [],
            translationSourceFingerprint: MailTranslationFingerprint.source(
                messageID: MessageID(id), plainBody: plain, htmlBody: html
            ),
            sourceThreadID: sourceThreadID, rfcMessageID: rfcMessageID, inReplyTo: inReplyTo, references: references,
            attachments: attachments, to: to, cc: cc, isUnread: isUnread
        )
        whole.unreadBodyParts = []
        return whole
    }

    var renderedBodySnapshot: RenderedEmailBody {
        RenderedEmailBody(
            kind: bodyKind,
            safeText: safeBodyText,
            safeHTML: safeHTML,
            blockedRemoteImageURLs: blockedRemoteImageURLs
        )
    }

    public var blockedRemoteImageCount: Int {
        blockedRemoteImageURLs.count
    }

    public var blockedRemoteImageStatus: String? {
        switch blockedRemoteImageCount {
        case 0:
            return nil
        case 1:
            return "1 remote image blocked"
        default:
            return "\(blockedRemoteImageCount) remote images blocked"
        }
    }
}

extension ThreadMessageModel {
    /// The message's date wherever a conversation shows it, on every message's header
    /// (Mac and iPhone): `MailTimestampFormatter.threadLabel`, or the stored label when the send
    /// time isn't known.
    func threadDateLabel(now: Date = Date()) -> String {
        sentAt.map { MailTimestampFormatter.threadLabel(for: $0, now: now) } ?? dateLabel
    }

    /// The long form for the date's tooltip.
    var fullDateLabel: String {
        sentAt.map { MailTimestampFormatter.fullLabel(for: $0) } ?? dateLabel
    }
}

extension SmartCategory {
    var displayName: String {
        switch self {
        case .personal:
            // Not "Personal": that is a common account name, and the badge sat beside it.
            "People"
        case .notification:
            "Notifications"
        case .newsletter:
            "Newsletters"
        case .receipt:
            "Receipts"
        case .security:
            "Security"
        case .finance:
            "Finance"
        case .travel:
            "Travel"
        case .support:
            "Support"
        case .social:
            "Social"
        case .system:
            "System"
        case .invitation:
            "Invitation"
        case .invitationResponse:
            "Invitation response"
        case .unknown:
            "Unknown"
        }
    }
}

extension InboxViewModel {
    /// The combined view's shell listing one account folder's rows instead: the Mac mail list
    /// with a sidebar folder open. Its content revision follows the rows, so the list redraws
    /// when the folder's rows change.
    func narrowed(toFolderRows rows: [MessageRowModel], hasMore: Bool) -> InboxViewModel {
        var revision: UInt64 = 0xcbf2_9ce4_8422_2325
        for row in rows {
            for byte in "\(row.id)\u{0}\(row.isUnread)\u{0}".utf8 {
                revision = (revision ^ UInt64(byte)) &* 0x0000_0100_0000_01b3
            }
        }
        return InboxViewModel(
            chrome: chrome,
            sidebarItems: sidebarItems,
            classicRows: rows,
            selectedThread: selectedThread,
            aiIndexStatus: aiIndexStatus,
            requiresAccountSetup: requiresAccountSetup,
            setupSource: setupSource,
            accountIdentity: accountIdentity,
            totalRowCount: rows.count,
            hasMoreRows: hasMore,
            mailboxLoadFailure: mailboxLoadFailure,
            mailboxRevision: mailboxRevision,
            contentRevision: revision
        )
    }
}

extension ThreadDetailModel {
    /// The reader's category badge, one rule for every builder: the selected message's
    /// category, else the newest message's. Empty (no badge) for an unknown category.
    static func categoryLabel(selected: MessageSummary?, messages: [MessageSummary]) -> String {
        let newest = messages.max { ($0.sentAt ?? .distantPast) < ($1.sentAt ?? .distantPast) }
        return categoryLabel((selected ?? newest)?.smartCategory)
    }

    static func categoryLabel(_ category: SmartCategory?) -> String {
        guard let category, category != .unknown else { return "" }
        return category.displayName
    }

    /// A conversation shown at once from what a list row already knows (sender, subject, date
    /// and preview) until the conversation itself loads.
    static func provisional(_ row: MessageRowModel) -> ThreadDetailModel {
        ThreadDetailModel(
            subject: row.subject,
            participants: [row.sender],
            summaryStatus: "Not summarized",
            actionItems: [],
            availableActions: [],
            messages: [
                ThreadMessageModel(id: row.id, sender: row.sender, senderDisplayName: row.senderDisplayName,
                                   dateLabel: row.readerDateLabel, body: .plainText(row.body))
            ],
            categoryLabel: categoryLabel(row.category)
        )
    }
}
