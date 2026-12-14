import XCTest
import GRDB
import PlainpostAccountProtocol
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostProtocolTypes

/// Settings › Inbox › Notifications: each account's Important / All / None, applied when
/// `resolveMacNewMailEvents` makes an alert ready, from the rule category and the split plan.
final class InboxNotificationPolicyTests: XCTestCase {
    private let account = AccountID("acc-policy")
    private let ownAddress = "me@example.com"
    private var store: SQLiteMailStore!
    private var uid = 0

    override func setUpWithError() throws {
        let url = SQLiteTestFiles.databaseURL("inbox-notification-policy")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([Account(
            id: account, displayName: "Me", email: EmailAddress(ownAddress),
            imapHost: "imap.example.com", smtpHost: "smtp.example.com"
        )])
    }

    func testDefaultIsImportant() throws {
        XCTAssertEqual(InboxNotificationPolicy.default, .important)
        XCTAssertEqual(try store.inboxNotificationPolicy(accountID: account), .important)
        try store.setInboxNotificationPolicy(.none, accountID: account)
        XCTAssertEqual(try store.inboxNotificationPolicy(accountID: account), .none)
        try store.setInboxNotificationPolicy(.all, accountID: account)
        XCTAssertEqual(try store.inboxNotificationPolicy(accountID: account), .all)
        XCTAssertEqual(try store.inboxNotificationPolicy(accountID: AccountID("unknown")), .important)
    }

    func testImportantPolicySuppressesNewsletterButNotPerson() throws {
        let person = try arrive("person", from: "anna@x.com", category: .personal)
        let newsletter = try arrive("newsletter", from: "news@shop.com", category: .newsletter)
        let notification = try arrive("notification", from: "alerts@bank.com", category: .notification)

        try resolve([person, newsletter, notification])

        XCTAssertEqual(try outcome(person), .ready)
        XCTAssertEqual(try outcome(newsletter), .suppressed("not_important"))
        XCTAssertEqual(try outcome(notification), .suppressed("not_important"))
    }

    func testAlwaysImportantSenderNotifies() throws {
        try store.setSenderSplitOverride(address: "news@shop.com", target: .important, now: Date())
        let newsletter = try arrive("pinned", from: "News@Shop.com", category: .newsletter)

        try resolve([newsletter])

        XCTAssertEqual(try outcome(newsletter), .ready)
    }

    func testWrittenInReplyNotifies() throws {
        try commit(message("sent", from: ownAddress, category: .personal, thread: "t1"),
                   mailbox: "Sent", disposition: .ineligible)
        let reply = try arrive("reply", from: "news@shop.com", category: .newsletter, thread: "t1")
        let other = try arrive("other", from: "news@shop.com", category: .newsletter, thread: "t2")

        try resolve([reply, other])

        XCTAssertEqual(try outcome(reply), .ready)
        XCTAssertEqual(try outcome(other), .suppressed("not_important"))
    }

    func testAlsoShowInImportantSplitNotifies() throws {
        var newsletters = try XCTUnwrap(store.inboxSplits().first { $0.id == InboxSplitID("newsletters") })
        newsletters.alsoShowInImportant = true
        try store.saveInboxSplit(newsletters)
        let newsletter = try arrive("newsletter", from: "news@shop.com", category: .newsletter)
        let update = try arrive("update", from: "billing@shop.com", category: .receipt)

        try resolve([newsletter, update])

        XCTAssertEqual(try outcome(newsletter), .ready)
        XCTAssertEqual(try outcome(update), .suppressed("not_important"))
    }

    func testAllPolicyNotifiesEverything() throws {
        try store.setInboxNotificationPolicy(.all, accountID: account)
        let person = try arrive("person", from: "anna@x.com", category: .personal)
        let newsletter = try arrive("newsletter", from: "news@shop.com", category: .newsletter)

        try resolve([person, newsletter])

        XCTAssertEqual(try outcome(person), .ready)
        XCTAssertEqual(try outcome(newsletter), .ready)
    }

    func testNonePolicySuppressesEverything() throws {
        try store.setInboxNotificationPolicy(.none, accountID: account)
        let person = try arrive("person", from: "anna@x.com", category: .personal)
        try store.setSenderSplitOverride(address: "boss@x.com", target: .important, now: Date())
        let pinned = try arrive("pinned", from: "boss@x.com", category: .personal)

        try resolve([person, pinned])

        XCTAssertEqual(try outcome(person), .suppressed("policy_none"))
        XCTAssertEqual(try outcome(pinned), .suppressed("policy_none"))
    }

    func testRuleSuppressionStillWins() throws {
        try store.setInboxNotificationPolicy(.all, accountID: account)
        let person = try arrive("person", from: "anna@x.com", category: .personal)
        let newsletter = try arrive("newsletter", from: "news@shop.com", category: .newsletter)
        try store.setInboxNotificationPolicy(.important, accountID: account)

        try resolve([person, newsletter], suppressed: [person, newsletter])

        XCTAssertEqual(try outcome(person), .suppressed("rule_suppressed"))
        XCTAssertEqual(try outcome(newsletter), .suppressed("rule_suppressed"))
    }

    /// With Smart Inbox off there is no Important tab: Important alerts for everything.
    func testSmartInboxOffMeansAll() throws {
        try store.setSmartInboxEnabled(false)
        let newsletter = try arrive("newsletter", from: "news@shop.com", category: .newsletter)
        try store.setInboxNotificationPolicy(.none, accountID: account)
        let quiet = try arrive("quiet", from: "news@shop.com", category: .newsletter)
        try store.setInboxNotificationPolicy(.important, accountID: account)

        try resolve([newsletter])
        try store.setInboxNotificationPolicy(.none, accountID: account)
        try resolve([quiet])

        XCTAssertEqual(try outcome(newsletter), .ready)
        XCTAssertEqual(try outcome(quiet), .suppressed("policy_none"), "None still means none")
    }

    /// The rules mark many real people unknown (john1985@gmail.com, jo@x.com), which lists
    /// under Updates; a missed person is worse than an extra alert, so unknown still alerts.
    /// A sender the user put in a split stays quiet.
    func testUnknownCategoryStillAlertsUnderImportant() throws {
        let unknown = try arrive("unknown", from: "john1985@gmail.com", category: .unknown)
        let newsletter = try arrive("newsletter", from: "news@shop.com", category: .newsletter)
        let notification = try arrive("notification", from: "alerts@bank.com", category: .notification)
        try store.setSenderSplitOverride(address: "jo@x.com", target: .split(InboxSplitID("updates")), now: Date())
        let pinned = try arrive("pinned", from: "jo@x.com", category: .unknown)

        try resolve([unknown, newsletter, notification, pinned])

        XCTAssertEqual(try outcome(unknown), .ready)
        XCTAssertEqual(try outcome(newsletter), .suppressed("not_important"))
        XCTAssertEqual(try outcome(notification), .suppressed("not_important"))
        XCTAssertEqual(try outcome(pinned), .suppressed("not_important"))
        XCTAssertEqual(try store.inboxSplitAssignments(messageIDs: [unknown])[unknown], InboxSplitID("updates"),
                       "the tab doesn't change")
    }

    /// A pin to a split that was later removed is ignored everywhere (the mail goes back to
    /// the classifier's split), so it doesn't keep unknown mail quiet either.
    func testPinToRemovedSplitDoesNotSilenceUnknownMail() throws {
        try store.setSenderSplitOverride(address: "jo@x.com", target: .split(InboxSplitID("gone")), now: Date())
        let pinned = try arrive("pinned-gone", from: "jo@x.com", category: .unknown)

        try resolve([pinned])

        XCTAssertEqual(try outcome(pinned), .ready)
        XCTAssertEqual(try store.inboxSplitAssignments(messageIDs: [pinned])[pinned], InboxSplitID("updates"))
    }

    func testPolicyRowDeletedWithAccount() throws {
        try store.setInboxNotificationPolicy(.none, accountID: account)
        XCTAssertEqual(try policyRowCount(), 1)

        try store.deleteAccountData(accountID: account)

        XCTAssertEqual(try policyRowCount(), 0)
    }

    // MARK: - Fixtures

    private enum Outcome: Equatable {
        case ready
        case suppressed(String)
        case other(String)
    }

    private func arrive(
        _ id: String, from: String, category: SmartCategory, thread: String? = nil
    ) throws -> MessageID {
        let summary = message(id, from: from, category: category, thread: thread)
        try commit(summary, mailbox: "INBOX", disposition: .candidate(providerArrivalAt: Date().addingTimeInterval(-5)))
        return summary.id
    }

    private func message(_ id: String, from: String, category: SmartCategory, thread: String?) -> MessageSummary {
        MessageSummary(
            id: MessageID(id), threadID: thread.map { ThreadID($0) }, from: EmailAddress(from),
            subject: "Subject", preview: "Preview", smartCategory: category
        )
    }

    private func commit(_ message: MessageSummary, mailbox: String, disposition: IncomingNotificationDisposition) throws {
        uid += 1
        _ = try store.commitIncomingMessage(
            message,
            metadata: IncomingMessageSearchMetadata(to: [], cc: [], bcc: [], attachments: [], messageIdentifiers: []),
            accountID: account,
            mailboxPath: mailbox,
            uidValidity: 7,
            uid: uid,
            notificationDisposition: disposition
        )
    }

    private func resolve(_ ids: [MessageID], suppressed: Set<MessageID> = []) throws {
        try store.resolveMacNewMailEvents(accountID: account, messageIDs: ids, suppressedIDs: suppressed, now: Date())
    }

    private func outcome(_ id: MessageID) throws -> Outcome {
        let row = try XCTUnwrap(try store.databasePool.read { database in
            try Row.fetchOne(
                database,
                sql: "SELECT state, terminal_reason FROM mac_new_mail_events WHERE account_id = ? AND message_id = ?",
                arguments: [account.rawValue, id.rawValue]
            )
        })
        let state: String = row["state"]
        switch state {
        case "ready": return .ready
        case "suppressed": return .suppressed(row["terminal_reason"] ?? "")
        default: return .other(state)
        }
    }

    /// The core's stored policies (P6-u3).
    private func policyRowCount() throws -> Int {
        try store.definitions([.notificationPolicies]).notificationPolicies?.count ?? 0
    }
}
