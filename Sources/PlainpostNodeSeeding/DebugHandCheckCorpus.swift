// DEBUG only: what the cutover's hand checks need on top of a debug seed (the Mac's seeded store, the iPhone's
// realistic fixture), one seed both apps call so both check the same mail.
#if DEBUG
import Foundation
import PlainpostCore
import PlainpostDB
import GRDB

/// The hand-check corpus (`PLAINPOST_SEEDED_HAND_CHECKS=1`): more than a page (200) of rows in Sent, Starred, a
/// label and Done; a long conversation whose older messages start folded; and a second Sync Node with accounts of
/// its own. Off by default, so the seeds' counts and the suites that read them hold.
///
/// Not seeded: an item written by a departed member (H9). Both apps name such a principal through
/// `PrincipalAttributionPresenter`, but no view shows an item's writer yet, so there is nothing to look at.
public enum DebugHandCheckCorpus {
    public static let environmentKey = "PLAINPOST_SEEDED_HAND_CHECKS"
    /// Rows per list: past the 200-row first page.
    public static let pageRows = 220
    /// Messages in the long conversation.
    public static let longConversationMessages = 14
    public static let labelID = "hand-check-label"
    public static let labelTitle = "Hand Check"
    /// The label is an Auto Label (a Smart Inbox one): those are the labels the drawer, ⌘K's Go to label and G L
    /// open a list for on both apps, so it is the one a hand check can reach (issue 109).
    public static let labelDescription = "Mail filed for the cutover's hand checks."
    /// The second Sync Node and its two accounts.
    public static let secondNodeID = "5eeded00-0000-4000-8000-000000000002"
    public static let secondNodeAccounts: [(id: AccountID, name: String, email: EmailAddress)] = [
        (AccountID("hand-check-studio"), "Studio", EmailAddress("sam@studio-node.example")),
        (AccountID("hand-check-studio-billing"), "Studio Billing", EmailAddress("billing@studio-node.example")),
    ]

    private static let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)

    public static func isRequested(_ environment: [String: String] = ProcessInfo.processInfo.environment) -> Bool {
        environment[environmentKey] == "1"
    }

    /// `PLAINPOST_SEEDED_HAND_CHECK_NODE_RULES=1` (#82's hand check, with the corpus): the second Node reads as one
    /// that runs rules (its capabilities read as `mail.v1` and `rules.v1`), so Block moves its accounts' existing mail
    /// through a held request. Without it the Node was never read: Rules & Labels says it is connecting.
    public static let nodeRulesKey = "PLAINPOST_SEEDED_HAND_CHECK_NODE_RULES"

    /// The second Node's capabilities as `nodeRulesKey` asks, on every launch that sets it, written where the core
    /// keeps a Node's last read (`core_store_meta`, read at each route): in the core's file itself when the store has
    /// one (the fixtures' writer cores take no debug requests), else through the seeding attach.
    static func seedSecondNodeCapabilities(
        store: SQLiteMailStore, environment: [String: String] = ProcessInfo.processInfo.environment
    ) throws {
        guard environment[nodeRulesKey] == "1" else { return }
        let features = ["mail.v1", "rules.v1"]
        guard let coreFile = store.coreStorePath else { return try store.seedNodeFeatures(nodeID: secondNodeID, features) }
        let queue = try DatabaseQueue(path: coreFile)
        defer { try? queue.close() }
        try queue.write { database in
            try database.execute(
                sql: "INSERT OR REPLACE INTO core_store_meta (key, value) VALUES (?, ?)",
                arguments: ["client.node-features.\(secondNodeID)", String(decoding: try JSONEncoder().encode(features), as: UTF8.self)]
            )
        }
    }

    /// Whether `store` already holds the corpus: its last step, the second Node's accounts, is there. A relaunch with
    /// the environment key on a store an earlier launch seeded (a kept Mac store, a fixture directory that outlives
    /// its launch) takes the corpus on that launch, once.
    public static func isSeeded(in store: SQLiteMailStore) -> Bool {
        secondNodeAccounts.allSatisfy { entry in store.accounts.contains { $0.id == entry.id } }
    }

    /// `seed`, unless `store` already holds the corpus.
    public static func seedIfNeeded(
        store: SQLiteMailStore, account: Account, now: Date, sentPath: String = "Sent", archivePath: String = "Archive",
        uidBase: Int = 50_000
    ) throws {
        guard !isSeeded(in: store) else { return try seedSecondNodeCapabilities(store: store) }
        try seed(store: store, account: account, now: now, sentPath: sentPath, archivePath: archivePath, uidBase: uidBase)
    }

    /// Seeds `account` (a Direct account with Sent and Archive folders) and the second Node. `uidBase` keeps the
    /// UIDs clear of the seed's own.
    public static func seed(
        store: SQLiteMailStore, account: Account, now: Date, sentPath: String = "Sent", archivePath: String = "Archive",
        uidBase: Int = 50_000
    ) throws {
        try store.saveMailLabel(.validated(
            id: labelID, title: labelTitle, description: labelDescription, isSmartInboxEnabled: true, scope: .allAccounts,
            createdAt: now, updatedAt: now))
        let generation = try store.mailSource(accountID: account.id).generation
        var uid = uidBase
        func commit(_ id: String, from: EmailAddress, name: String, to: EmailAddress, subject: String, body: String,
                    path: String, hoursAgo: Double, seen: Bool = true, thread: ThreadID? = nil) throws -> MessageID {
            uid += 1
            let messageID = MessageID("hand-check-\(account.id.rawValue)-\(id)")
            let rfc = "<hand-check-\(id).\(account.id.rawValue)@seeded.example>"
            _ = try store.commitIncomingMessage(
                MessageSummary(
                    id: messageID, threadID: thread, from: from, fromDisplayName: name, subject: subject, preview: body,
                    smartCategory: .personal, labels: [], isSeen: seen, mailboxPath: path, isDeleted: false, body: body,
                    sentAt: now.addingTimeInterval(-hoursAgo * 3600), rfcMessageID: rfc, to: [to]),
                metadata: IncomingMessageSearchMetadata(to: [to], cc: [], bcc: [], attachments: [], messageIdentifiers: [rfc]),
                accountID: account.id, mailboxPath: path, uidValidity: 1, uid: uid, notificationEligible: false)
            return messageID
        }
        let someone = { (index: Int) in EmailAddress("person\(index)@hand-check.example") }
        for index in 0..<pageRows {
            // Sent: one row per message, each its own conversation.
            _ = try commit("sent-\(index)", from: account.email, name: account.displayName, to: someone(index),
                           subject: "Sent \(index + 1): notes from the week", body: "Sent message \(index + 1).",
                           path: sentPath, hoursAgo: 1 + Double(index) * 3)
            // Done: archived, nowhere else.
            _ = try commit("done-\(index)", from: someone(index), name: "Done Sender \(index + 1)", to: account.email,
                           subject: "Done \(index + 1): handled and archived", body: "Archived message \(index + 1).",
                           path: archivePath, hoursAgo: 2 + Double(index) * 3)
            // Starred, out of the Inbox.
            let starred = try commit("starred-\(index)", from: someone(index), name: "Starred Sender \(index + 1)",
                                     to: account.email, subject: "Starred \(index + 1): keep this one",
                                     body: "Starred message \(index + 1).", path: archivePath, hoursAgo: 2.5 + Double(index) * 3)
            _ = try store.applyConfirmedMailboxAction(
                .flag(true), membership: store.membership(for: starred),
                sourceSnapshot: .direct(generation: generation), actor: actor)
            // The label, out of the Inbox.
            let labelled = try commit("label-\(index)", from: someone(index), name: "Labelled Sender \(index + 1)",
                                      to: account.email, subject: "Labelled \(index + 1): filed under Hand Check",
                                      body: "Labelled message \(index + 1).", path: archivePath, hoursAgo: 1.5 + Double(index) * 3)
            try store.addUserLabel(labelID: labelID, to: labelled, actor: actor)
        }
        try seedLongConversation(store: store, account: account, now: now, sentPath: sentPath, commit: commit)
        try seedSecondNode(store: store, now: now)
    }

    /// A conversation of `longConversationMessages`, alternating with one correspondent, every message read but the
    /// newest: the reader lands on the newest and builds the older ones as it scrolls to them (`ConversationOpenPolicy`).
    private static func seedLongConversation(
        store: SQLiteMailStore, account: Account, now: Date, sentPath: String,
        commit: (String, EmailAddress, String, EmailAddress, String, String, String, Double, Bool, ThreadID?) throws -> MessageID
    ) throws {
        let correspondent = EmailAddress("lena.vogt@hand-check.example")
        let thread = ThreadID("hand-check-\(account.id.rawValue)-thread-long")
        try store.cacheThread(MailThread(
            id: thread, accountID: account.id, subjectNormalized: "the long thread: moving the studio",
            participantEmails: [correspondent, account.email]))
        for index in 0..<longConversationMessages {
            let mine = index % 2 == 1
            _ = try commit(
                "long-\(index)", mine ? account.email : correspondent, mine ? account.displayName : "Lena Vogt",
                mine ? correspondent : account.email, index == 0 ? "The long thread: moving the studio" : "Re: The long thread: moving the studio",
                "Message \(index + 1) of \(longConversationMessages) in the long thread.",
                mine ? sentPath : "INBOX", Double(longConversationMessages - index) * 2,
                index < longConversationMessages - 1, thread)
        }
    }

    /// A second Sync Node with two accounts of its own, mirrored as its Node would write them, a few Inbox
    /// messages each.
    private static func seedSecondNode(store: SQLiteMailStore, now: Date) throws {
        for (offset, entry) in secondNodeAccounts.enumerated() {
            let account = Account(id: entry.id, displayName: entry.name, email: entry.email,
                                  imapHost: "imap.studio-node.example", smtpHost: "smtp.studio-node.example")
            guard !store.accounts.contains(where: { $0.id == account.id }) else { continue }
            try store.cacheAccountSetup(
                account: account,
                inbox: Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id,
                               name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
                source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                              logicalMailboxID: nil, providerIdentity: nil, generation: 1))
            try store.cacheMailboxes([
                Mailbox(id: MailboxID("\(account.id.rawValue)-sent"), accountID: account.id, name: "Sent", path: "Sent", specialUse: "\\Sent"),
                Mailbox(id: MailboxID("\(account.id.rawValue)-archive"), accountID: account.id, name: "Archive", path: "Archive", specialUse: "\\Archive"),
            ])
            let logicalMailboxID = String(repeating: offset == 0 ? "E" : "I", count: 43)
            let direct = try store.mailSource(accountID: account.id)
            let node = try store.replaceMailSource(
                direct.nodeBacked(nodeID: secondNodeID, logicalMailboxID: logicalMailboxID, providerIdentity: account.email.rawValue),
                expectedGeneration: direct.generation)
            guard let scope = NodeMirrorScope(source: node) else { throw PlainpostError.validationFailed("Hand-check Node scope") }
            for index in 0..<4 {
                let rfc = "<hand-check-node2-\(index).\(account.id.rawValue)@seeded.example>"
                let from = EmailAddress("client\(index)@studio-clients.example")
                _ = try store.commitMirroredMessage(
                    MessageSummary(
                        id: MessageID("hand-check-\(account.id.rawValue)-\(index)"), threadID: nil, from: from,
                        fromDisplayName: "Studio Client \(index + 1)", subject: "For \(entry.name): message \(index + 1)",
                        preview: "A message for \(entry.name) from a studio client.", smartCategory: .personal, labels: [],
                        isSeen: index > 0, mailboxPath: "INBOX", isDeleted: false,
                        body: "A message for \(entry.name) from a studio client.",
                        sentAt: now.addingTimeInterval(-Double(index + 1) * 5400), rfcMessageID: rfc, to: [account.email]),
                    metadata: IncomingMessageSearchMetadata(to: [account.email], cc: [], bcc: [], attachments: [], messageIdentifiers: [rfc]),
                    scope: scope, nodeMessageID: "hand-check-node2-\(account.id.rawValue)-\(index)",
                    memberships: [MirroredMembership(
                        key: StableMessageKey(accountID: account.id, mailboxPath: "INBOX", uidValidity: 7, uid: index + 1),
                        flags: index > 0 ? ["seen"] : [])],
                    notification: .establishWatermark)
            }
            try store.saveNodeMirrorAccountBootstrap(NodeMirrorAccountBootstrap(
                accountID: account.id, nodeID: secondNodeID, logicalMailboxID: logicalMailboxID,
                snapshotCursor: "", complete: true))
        }
        try store.recordNodeMirrorPassSucceeded(nodeID: secondNodeID, at: now.addingTimeInterval(-300))
        try seedSecondNodeCapabilities(store: store)
    }
}
#endif
