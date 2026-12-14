import Foundation
import PlainpostMailClassifier

/// What this iPhone decided about new mail alerts, saved for the notification extension: for each
/// account, its Important / All mail / None and what takes mail out of its Important (the splits'
/// categories and sender pins). The extension sorts a Sync push by the account it came to.
public struct NotificationMailFilterRecord: Codable, Equatable, Sendable {
    public enum Policy: String, Codable, Sendable { case important, all, none }

    /// One account's filter.
    public struct Account: Codable, Equatable, Sendable {
        public var policy: Policy
        /// `SmartCategory` raw values a split takes out of Important (it isn't also shown there).
        public var claimingCategories: Set<String>
        /// Senders pinned to Important (or to a split also shown there), canonical.
        public var pinnedImportant: Set<String>
        /// Senders pinned to a split Important doesn't show, canonical.
        public var pinnedElsewhere: Set<String>

        public init(policy: Policy, claimingCategories: Set<String>, pinnedImportant: Set<String>, pinnedElsewhere: Set<String>) {
            self.policy = policy
            self.claimingCategories = claimingCategories
            self.pinnedImportant = pinnedImportant
            self.pinnedElsewhere = pinnedElsewhere
        }
    }

    /// Sender lists keep their newest entries up to this, so the extension stays within its
    /// memory limit.
    public static let senderLimit = 2_000

    /// Each account's filter, by `NotificationMailFilter.canonical` address.
    public var accounts: [String: Account]

    public init(accounts: [String: Account]) {
        self.accounts = accounts
    }

    /// The same splits and pins for each of these accounts: one runtime's.
    public init(
        policyByAddress: [String: Policy], claimingCategories: Set<String>,
        pinnedImportant: Set<String>, pinnedElsewhere: Set<String>
    ) {
        self.init(accounts: policyByAddress.mapValues {
            Account(policy: $0, claimingCategories: claimingCategories, pinnedImportant: pinnedImportant, pinnedElsewhere: pinnedElsewhere)
        })
    }

    /// Each account's Important / All mail / None.
    public var policyByAddress: [String: Policy] { accounts.mapValues(\.policy) }
}

/// What the notification extension found of the saved filter. An unreadable one (the keychain refused, or the record
/// doesn't decode) alerts every new mail, as none saved does, and the extension logs it: the extension has no other
/// copy to fall back on, and failing closed would silence every new mail, "All mail" accounts' too, until the app
/// saves the filter again (a record that doesn't decode is replaced on the app's next save).
public enum NotificationMailFilterLoad: Equatable, Sendable {
    case none
    case record(NotificationMailFilterRecord)
    case unreadable

    /// The filter to sort by; nil alerts every new mail.
    public var record: NotificationMailFilterRecord? {
        if case .record(let record) = self { record } else { nil }
    }

    /// Reads the saved record's bytes (`load`, nil when none is saved).
    public static func read(_ load: () throws -> Data?) -> NotificationMailFilterLoad {
        let data: Data?
        do { data = try load() } catch { return .unreadable }
        guard let data else { return .none }
        guard let record = try? JSONDecoder().decode(NotificationMailFilterRecord.self, from: data) else { return .unreadable }
        return .record(record)
    }
}

/// Whether a new mail push alerts, decided on the iPhone from what the push carries. Anything
/// it can't decide alerts: no record, an account it doesn't know, a sender only AI or a label
/// would sort, mail the rules can't place.
public enum NotificationMailFilter {
    public struct Facts: Equatable, Sendable {
        public let accountAddress: String
        public let fromAddress: String
        public let subject: String
        public let preview: String
        public let listUnsubscribe: Bool
        public let precedenceBulk: Bool
        public let autoSubmitted: Bool

        public init(
            accountAddress: String, fromAddress: String, subject: String, preview: String,
            listUnsubscribe: Bool, precedenceBulk: Bool = false, autoSubmitted: Bool = false
        ) {
            self.accountAddress = accountAddress
            self.fromAddress = fromAddress
            self.subject = subject
            self.preview = preview
            self.listUnsubscribe = listUnsubscribe
            self.precedenceBulk = precedenceBulk
            self.autoSubmitted = autoSubmitted
        }

        /// A push's facts. The Node keeps no Precedence or Auto-Submitted header, so mail only
        /// those would sort alerts.
        public init(_ content: RichNotificationEnvelope.Content) {
            self.init(
                accountAddress: content.hints.accountAddress ?? "", fromAddress: content.hints.fromAddress ?? "",
                subject: content.subject, preview: content.preview, listUnsubscribe: content.hints.listUnsubscribe
            )
        }
    }

    public static func shouldAlert(_ facts: Facts, record: NotificationMailFilterRecord?) -> Bool {
        // A push without the account's address (a Generic mailbox's) can't be matched: it alerts.
        guard let record, let account = record.accounts[canonical(facts.accountAddress)] else { return true }
        switch account.policy {
        case .none: return false
        case .all: return true
        case .important: break
        }
        let sender = canonical(facts.fromAddress)
        if account.pinnedImportant.contains(sender) { return true }
        if account.pinnedElsewhere.contains(sender) { return false }
        // A conversation the user wrote in is Important ahead of every split; the push doesn't
        // say, so a reply or a forward alerts.
        if isReplyOrForward(facts.subject) { return true }
        let category = SmartCategoryClassifier().classify(CategoryInput(
            from: facts.fromAddress, subject: facts.subject,
            headers: SmartCategoryClassifier.headers(
                listUnsubscribe: facts.listUnsubscribe ? "yes" : nil,
                precedence: facts.precedenceBulk ? "bulk" : nil,
                autoSubmitted: facts.autoSubmitted ? "auto-generated" : nil
            ),
            bodyPreview: facts.preview
        )).category
        // The rules call many real people unknown, which a category split may claim: a missed
        // person is worse than an extra alert, as on the Mac.
        if category == .unknown { return true }
        return !account.claimingCategories.contains(category.rawValue)
    }

    /// "Re:", "Fwd:" and their German, Swedish and Finnish forms, in any case.
    static func isReplyOrForward(_ subject: String) -> Bool {
        let trimmed = subject.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        return ["re:", "fwd:", "fw:", "aw:", "wg:", "sv:", "vs:"].contains { trimmed.hasPrefix($0) }
    }

    /// An address as the filter compares it: the address inside any "Name <…>", lowercased,
    /// and a Gmail address without its dots and +tag, at gmail.com (as the Node compares Gmail
    /// identities).
    public static func canonical(_ value: String) -> String {
        var address = value.trimmingCharacters(in: .whitespacesAndNewlines)
        if let start = address.lastIndex(of: "<"),
           let end = address[address.index(after: start)...].firstIndex(of: ">") {
            address = String(address[address.index(after: start)..<end]).trimmingCharacters(in: .whitespacesAndNewlines)
        }
        address = address.lowercased()
        guard let at = address.lastIndex(of: "@") else { return address }
        let domain = address[address.index(after: at)...]
        guard domain == "gmail.com" || domain == "googlemail.com" else { return address }
        let local = address[..<at].prefix { $0 != "+" }.filter { $0 != "." }
        return local + "@gmail.com"
    }
}
