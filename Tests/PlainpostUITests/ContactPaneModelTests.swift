import Foundation
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI
import PlainpostNodeSeeding

/// The Contact pane (spec §4.1): the sender's card, their last five conversations and six
/// newest attachments, and Mute sender and Unsubscribe as they apply.
@MainActor
final class ContactPaneModelTests: XCTestCase {
    private let a = AccountID("acc_a")
    private let b = AccountID("acc_b")
    private var uid = 0

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("contact-pane")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts([a, b].map {
            Account(id: $0, displayName: $0.rawValue, email: EmailAddress("\($0.rawValue)@example.com"),
                    imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        })
        for account in [a, b] {
            _ = try store.replaceMailSource(
                AccountMailSource(accountID: account, kind: .direct, mode: nil, nodeID: nil, logicalMailboxID: nil,
                                  providerIdentity: nil, generation: 1),
                expectedGeneration: 0
            )
        }
        return store
    }

    private func commit(
        _ store: SQLiteMailStore, _ id: String, thread: String?, from: String = "ada@example.com",
        account: AccountID? = nil, at: Double, attachments: [String] = []
    ) throws {
        uid += 1
        let payloads = attachments.enumerated().map { index, name in
            IncomingMessageAttachmentPayload(partPath: "\(index + 2)", filename: name, mimeType: "application/pdf",
                                             data: Data(name.utf8))
        }
        _ = try store.commitIncomingMessage(
            MessageSummary(id: MessageID(id), threadID: thread.map { ThreadID($0) }, from: EmailAddress(from),
                           subject: id, preview: "", smartCategory: .personal, labels: [], isSeen: true,
                           mailboxPath: "INBOX", isDeleted: false, body: "", sentAt: Date(timeIntervalSince1970: at)),
            metadata: IncomingMessageSearchMetadata(
                to: [], cc: [], bcc: [],
                attachments: payloads.map { .init(filename: $0.filename, mimeType: $0.mimeType) }, messageIdentifiers: []
            ),
            attachments: payloads,
            accountID: account ?? a, mailboxPath: "INBOX", uidValidity: 1, uid: uid, notificationEligible: false
        )
    }

    func testRecentConversationsAreFiveNewestOnePerConversation() async throws {
        let store = try makeStore()
        try commit(store, "t1-old", thread: "t1", at: 1)
        try commit(store, "t1-new", thread: "t1", from: "Ada@Example.com", at: 10)
        for index in 2...6 { try commit(store, "t\(index)", thread: "t\(index)", at: Double(index)) }
        try commit(store, "bob", thread: "t7", from: "bob@example.com", at: 20)
        try commit(store, "in-b", thread: "t8", account: b, at: 9)

        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
        let meter = BridgeMeter.install(on: store)
        meter.reset()
        let every = try await repository.contactActivity(address: "ada@example.com")
        XCTAssertEqual(every.conversations.map(\.id), ["t1-new", "in-b", "t6", "t5", "t4"])
        // #32: one page of the core's `MailboxRows` (the pane never loads more); a row speaks for its message.
        XCTAssertEqual(meter.calls["MailboxRows"], 1)
        XCTAssertNil(meter.calls["MailboxPage"])
        XCTAssertTrue(every.conversations.allSatisfy { $0.threadMessageCount == 1 })
        // The drawer's account scope limits them.
        let scoped = try await repository.contactActivity(address: "ada@example.com", accountID: b)
        XCTAssertEqual(scoped.conversations.map(\.id), ["in-b"])
        let missing = try await repository.contactActivity(address: "ada@example.com", accountID: AccountID("nobody"))
        XCTAssertEqual(missing, .empty)
    }

    func testReaderListsANodeMirrorMessagesAttachments() async throws {
        let store = try makeStore()
        try commit(store, "mirror", thread: "m", account: b, at: 10, attachments: ["m.pdf"])
        let direct = try store.mailSource(accountID: b)
        _ = try store.replaceMailSource(
            direct.nodeBacked(nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea", logicalMailboxID: String(repeating: "A", count: 43),
                providerIdentity: "acc_b@example.com"),
            expectedGeneration: direct.generation
        )
        let source = CoreInboxProjectionSource(store: store)
        let message = try XCTUnwrap(try store.messageSummaries(ids: [MessageID("mirror")]).first)
        XCTAssertEqual(try source.attachments(for: message).map(\.filename), ["m.pdf"])
    }

    /// Node mirror messages carry stored attachments too, but the pane lists only Direct
    /// accounts' own, so six newer mirrored ones must not crowd the Direct attachment out.
    func testNodeMirrorAttachmentsDoNotCrowdOutDirectOnes() async throws {
        let store = try makeStore()
        try commit(store, "direct", thread: "t0", at: 1, attachments: ["direct.pdf"])
        for index in 1...6 { try commit(store, "mirror\(index)", thread: "m\(index)", account: b, at: Double(10 + index), attachments: ["m\(index).pdf"]) }
        let direct = try store.mailSource(accountID: b)
        _ = try store.replaceMailSource(
            direct.nodeBacked(nodeID: "a5be1f45-6473-4d29-bc58-18b63f13b1ea", logicalMailboxID: String(repeating: "A", count: 43),
                providerIdentity: "acc_b@example.com"),
            expectedGeneration: direct.generation
        )

        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
        let activity = try await repository.contactActivity(address: "ada@example.com")
        XCTAssertEqual(activity.attachments.map(\.filename), ["direct.pdf"])
    }

    func testRecentAttachmentsNewestFirstMaxSix() async throws {
        let store = try makeStore()
        try commit(store, "m1", thread: "t1", at: 1, attachments: ["1.pdf", "2.pdf"])
        try commit(store, "m2", thread: "t2", at: 2, attachments: ["3.pdf"])
        try commit(store, "m3", thread: "t3", at: 3)
        try commit(store, "m4", thread: "t4", at: 4, attachments: ["4.pdf", "5.pdf"])
        try commit(store, "m5", thread: "t5", at: 5, attachments: ["6.pdf", "7.pdf"])
        try commit(store, "bob", thread: "t6", from: "bob@example.com", at: 6, attachments: ["bob.pdf"])

        let repository = InboxProjectionRepository(source: CoreInboxProjectionSource(store: store))
        let activity = try await repository.contactActivity(address: "ada@example.com")
        XCTAssertEqual(activity.attachments.map(\.filename), ["6.pdf", "7.pdf", "4.pdf", "5.pdf", "3.pdf", "1.pdf"])

        // A Node account's come from the snapshot, by the same rules: one entry per copy.
        func message(_ id: String, at: Double, files: [String], from: String = "ada@example.com") -> MessageSummary {
            MessageSummary(id: MessageID(id), threadID: ThreadID(id), from: EmailAddress(from), subject: id, preview: "",
                           smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX", isDeleted: false,
                           body: "", sentAt: Date(timeIntervalSince1970: at),
                           attachments: files.map { MailAttachment(id: $0, filename: $0, mimeType: "application/pdf",
                                                                   disposition: "attachment", byteCount: 1, contentDigest: nil) })
        }
        let snapshot = ContactActivity.fromSnapshot([
            message("old", at: 1, files: ["a", "b", "c", "d"]),
            message("new", at: 5, files: ["e", "f", "g"]),
            message("new", at: 5, files: ["e", "f", "g"]),
            message("bob", at: 9, files: ["x"], from: "bob@example.com"),
        ], address: "ADA@example.com")
        XCTAssertEqual(snapshot.attachments.map(\.filename), ["e", "f", "g", "a", "b", "c"])
        XCTAssertEqual(snapshot.conversations.map(\.id), ["new", "old"])
    }

    /// The snapshot follows the store's rule: the user's mail to them counts, a conversation
    /// is its newest message, and a message without a thread is its own conversation.
    func testSnapshotCountsMailTheUserWroteToThemAndLoneMessages() {
        func message(_ id: String, thread: String?, from: String, to: [String] = [], cc: [String] = [],
                     at: Double, deleted: Bool = false) -> MessageSummary {
            MessageSummary(id: MessageID(id), threadID: thread.map { ThreadID($0) }, from: EmailAddress(from), subject: "same",
                           preview: "", smartCategory: .personal, labels: [], isSeen: true, mailboxPath: "INBOX",
                           isDeleted: deleted, body: "", sentAt: Date(timeIntervalSince1970: at),
                           to: to.map { EmailAddress($0) }, cc: cc.map { EmailAddress($0) })
        }
        let activity = ContactActivity.fromSnapshot([
            message("t1-ada", thread: "t1", from: "ada@example.com", at: 1),
            message("t1-reply", thread: "t1", from: "carol@example.com", at: 50),
            message("t2-me", thread: "t2", from: "me@example.com", to: ["Ada <ADA@example.com>"], at: 20),
            message("lone-a", thread: nil, from: "ada@example.com", at: 30),
            message("lone-b", thread: nil, from: "me@example.com", cc: ["ada@example.com"], at: 31),
            message("t3-bob", thread: "t3", from: "bob@example.com", to: ["ada@example.com"], at: 40),
            message("gone", thread: "t4", from: "ada@example.com", at: 60, deleted: true),
        ], address: "ada@example.com", ownAddresses: ["Me@Example.com"])
        XCTAssertEqual(activity.conversations.map(\.id), ["t1-reply", "lone-b", "lone-a", "t2-me"])
    }

    /// The pane reloads on every mailbox change (new mail from them), and keeps showing what
    /// it read for the same sender and scope meanwhile; another sender shows nothing until read.
    func testPaneReloadsOnMailboxChangesAndKeepsShownMail() {
        let ada = ContactActivityKey(address: "ada@example.com", accountID: nil)
        let bob = ContactActivityKey(address: "bob@example.com", accountID: nil)
        XCTAssertNotEqual(ContactActivityLoad(key: ada, refreshRevision: 1), ContactActivityLoad(key: ada, refreshRevision: 2))
        XCTAssertNotEqual(ContactActivityLoad(key: ada, refreshRevision: 1),
                          ContactActivityLoad(key: ContactActivityKey(address: "ada@example.com", accountID: a), refreshRevision: 1))
        let row = MessageRowModel(id: "r", sender: "ada@example.com", subject: "s", preview: "", category: .personal,
                                  categoryLabel: "", isUnread: false, isPinned: false, dateLabel: "", actions: [])
        let read = ContactActivity(conversations: [row], attachments: [])
        XCTAssertEqual(ContactActivityLoad.shown(for: ada, loaded: (ada, read)), read)
        XCTAssertEqual(ContactActivityLoad.shown(for: bob, loaded: (ada, read)), .empty)
        XCTAssertEqual(ContactActivityLoad.shown(for: nil, loaded: (ada, read)), .empty)
    }

    func testContactsAccessPromptFollowsAuthorization() {
        XCTAssertEqual(ContactPaneModel.contactsAccessPrompt(.notDetermined), .ask)
        XCTAssertEqual(ContactPaneModel.contactsAccessPrompt(.denied), .openSettings)
        XCTAssertEqual(ContactPaneModel.contactsAccessPrompt(.restricted), .openSettings)
        XCTAssertNil(ContactPaneModel.contactsAccessPrompt(.authorized))
        XCTAssertNil(ContactPaneModel.contactsAccessPrompt(.limited))
        XCTAssertNil(ContactPaneModel.contactsAccessPrompt(.unavailable))
        // One single-line link in every state: the denied one only adds an ellipsis.
        XCTAssertEqual(ContactPaneModel.ContactsAccessPrompt.ask.title, "Show details from Contacts")
        XCTAssertEqual(ContactPaneModel.ContactsAccessPrompt.openSettings.title, "Show details from Contacts…")
        XCTAssertTrue(ContactPaneModel.ContactsAccessPrompt.openSettings.help.contains("System Settings"))
        for prompt in [ContactPaneModel.ContactsAccessPrompt.ask, .openSettings] {
            XCTAssertLessThanOrEqual(prompt.title.count, 28, "fits one line of the 300 pt column")
        }
        XCTAssertEqual(ContactPaneModel.contactsSettingsURL.absoluteString,
                       "x-apple.systempreferences:com.apple.preference.security?Privacy_Contacts")
    }

    func testOneAddressNormalizerEverywhere() {
        for raw in [" Ada <ADA@Example.com> ", "ada@example.com", "ADA@EXAMPLE.COM\n"] {
            XCTAssertEqual(EmailAddress.normalized(raw), "ada@example.com")
            XCTAssertEqual(MailContact.normalizedEmail(raw), "ada@example.com")
        }
    }

    func testActionsReflectMuteAndUnsubscribeState() {
        let card = MailContactCard(name: "Ada", addresses: ["ada@example.com"], organization: nil, jobTitle: nil, phoneNumbers: [])
        let plain = ContactPaneModel(card: card, activity: .empty, senderMuted: false, canUnsubscribe: false)
        XCTAssertEqual(plain.muteSenderTitle, "Mute sender")
        XCTAssertFalse(plain.canUnsubscribe)
        XCTAssertEqual(plain.address, "ada@example.com")
        let muted = ContactPaneModel(card: card, activity: .empty, senderMuted: true, canUnsubscribe: true)
        XCTAssertEqual(muted.muteSenderTitle, "Unmute sender")
        XCTAssertTrue(muted.canUnsubscribe)

        // The pane's buttons follow: Unsubscribe only when it's offered.
        XCTAssertEqual(ContactPanelCard.actionTitles(for: plain, canMuteSender: true), ["Mute sender"])
        XCTAssertEqual(ContactPanelCard.actionTitles(for: muted, canMuteSender: true), ["Unmute sender", "Unsubscribe"])
        XCTAssertEqual(ContactPanelCard.actionTitles(for: muted, canMuteSender: false), ["Unsubscribe"])
        // Mute is an action with its glyph, the Mac column's and the iPhone sheet's alike.
        XCTAssertEqual(plain.muteSenderSymbol, "bell.slash")
        XCTAssertEqual(muted.muteSenderSymbol, "bell")
    }

    /// r6 panel: the column's avatar was a 56 pt saturated disc, the loudest thing on screen. It
    /// is 40 pt, a light tint of the sender's hue with the letter in the hue.
    func testTheContactAvatarIsAFortyPointTint() {
        XCTAssertEqual(ContactPanelCard.avatarSize, 40)
        XCTAssertLessThan(MailSenderAvatar.Style.tintFillOpacityLight, 0.25)
        XCTAssertLessThan(MailSenderAvatar.Style.tintFillOpacityDark, 0.35)
    }

    private let splitTabs = [
        InboxSplitTab(id: .important, title: "Important", unreadCount: 0),
        InboxSplitTab(id: InboxSplitID("notifications"), title: "Notifications", unreadCount: 0),
        InboxSplitTab(id: InboxSplitID("newsletters"), title: "Newsletters", unreadCount: 0),
    ]

    private func pane(override: SenderSplitTarget?) -> ContactPaneModel {
        let card = MailContactCard(name: "Shop", addresses: ["news@shop.com"], organization: nil, jobTitle: nil, phoneNumbers: [])
        return ContactPaneModel(
            card: card, activity: .empty, senderMuted: false, canUnsubscribe: false,
            senderOverride: override, splitChoices: splitTabs
        )
    }

    func testContactToggleOffClearsOverride() async throws {
        let store = try makeStore()
        let splits = InboxSplitsModel(store: store)
        await splits.load(accountFilter: .all)
        try splits.setOverride(.important, for: "news@shop.com")
        await splits.settled()
        let pinned = pane(override: splits.override(for: "news@shop.com"))
        XCTAssertTrue(pinned.isAlwaysImportant)

        try splits.setOverride(pinned.target(alwaysImportant: false), for: pinned.address)
        await splits.settled()

        XCTAssertNil(splits.override(for: "news@shop.com"))
        XCTAssertNil(try store.senderSplitOverride(address: "news@shop.com"))
        XCTAssertFalse(pane(override: nil).isAlwaysImportant)
        XCTAssertEqual(pane(override: nil).target(alwaysImportant: true), .important)
        XCTAssertEqual(
            pane(override: .split(InboxSplitID("newsletters"))).target(alwaysImportant: false),
            .split(InboxSplitID("newsletters")), "turning off a toggle that is off keeps the split pin"
        )
    }

    func testContactMenuChecksCurrentTarget() {
        let automatic = pane(override: nil).moveToSplitChoices
        XCTAssertEqual(automatic.map(\.title), ["Automatic", "Important", "Notifications", "Newsletters"])
        XCTAssertEqual(automatic.filter(\.isChecked).map(\.title), ["Automatic"])
        XCTAssertNil(automatic[0].target, "Automatic clears the pin")

        let pinned = pane(override: .split(InboxSplitID("newsletters"))).moveToSplitChoices
        XCTAssertEqual(pinned.filter(\.isChecked).map(\.title), ["Newsletters"])
        XCTAssertEqual(pinned.last?.target, .split(InboxSplitID("newsletters")))
        XCTAssertEqual(pane(override: .important).moveToSplitChoices.filter(\.isChecked).map(\.title), ["Important"])
    }

    /// The split menu's button names where the sender goes now.
    func testSplitMenuTitleNamesTheCurrentTarget() {
        XCTAssertEqual(pane(override: nil).currentSplitTitle, "Automatic")
        XCTAssertEqual(pane(override: .split(InboxSplitID("newsletters"))).currentSplitTitle, "Newsletters")
        XCTAssertEqual(pane(override: .important).currentSplitTitle, "Important")
    }

    func testActivityKeepsFiveConversationsAndSixAttachments() {
        let rows = (0..<8).map {
            MessageRowModel(id: "r\($0)", sender: "a", subject: "s", preview: "", category: .personal, categoryLabel: "",
                            isUnread: false, isPinned: false, dateLabel: "", actions: [])
        }
        let files = (0..<9).map {
            MailAttachment(id: "f\($0)", filename: "f\($0)", mimeType: "text/plain", disposition: "attachment",
                           byteCount: 1, contentDigest: nil)
        }
        let activity = ContactActivity(conversations: rows, attachments: files)
        XCTAssertEqual(activity.conversations.map(\.id), ["r0", "r1", "r2", "r3", "r4"])
        XCTAssertEqual(activity.attachments.count, 6)
    }

    /// A body's `cid:` images (SBB's logos, with no filename) aren't files: the pane and the
    /// reader list only the files, so no row reads a bare "Attachment".
    func testActivityLeavesOutTheImagesABodyShowsInPlace() {
        let logo = MailAttachment(id: "logo", filename: "Attachment", mimeType: "image/png", disposition: "inline",
                                  byteCount: 1, contentDigest: nil)
        let photo = MailAttachment(id: "photo", filename: "photo.jpg", mimeType: "image/jpeg",
                                   disposition: "attachment", byteCount: 1, contentDigest: nil)
        let inlinePDF = MailAttachment(id: "ticket", filename: "ticket.pdf", mimeType: "application/pdf",
                                       disposition: "inline", byteCount: 1, contentDigest: nil)
        let activity = ContactActivity(conversations: [], attachments: [logo, photo, logo, inlinePDF])
        XCTAssertEqual(activity.attachments.map(\.id), ["photo", "ticket"])
        XCTAssertEqual(MailAttachment.files([logo, photo]).map(\.id), ["photo"])
    }

    /// A Direct part stored with a Content-ID reads as inline; one without stays a file.
    func testDirectPartWithAContentIDIsInline() {
        let id = DirectIncomingAttachmentID(
            accountID: AccountID("a"), messageID: MessageID("m"), partPath: "2", sourceGeneration: 1
        )
        func metadata(_ contentID: String?) -> SQLiteIncomingAttachmentMetadata {
            SQLiteIncomingAttachmentMetadata(partPath: "2", filename: "Attachment", mimeType: "image/png",
                                             byteCount: 1, sha256: String(repeating: "0", count: 64), contentID: contentID)
        }
        XCTAssertEqual(id.attachment(for: metadata("logo@sbb")).disposition, "inline")
        XCTAssertTrue(id.attachment(for: metadata("logo@sbb")).isBodyImage)
        XCTAssertEqual(id.attachment(for: metadata(nil)).disposition, "attachment")
    }

    /// The open conversation is on screen already: the pane lists the sender's others.
    func testPaneLeavesOutTheOpenConversation() {
        func row(_ id: String) -> MessageRowModel {
            MessageRowModel(id: id, sender: "ada@example.com", subject: id, preview: "", category: .personal,
                            categoryLabel: "", isUnread: false, isPinned: false, dateLabel: "", actions: [])
        }
        let card = MailContactCard(name: "Ada", addresses: ["ada@example.com"], organization: nil, jobTitle: nil, phoneNumbers: [])
        let pane = ContactPaneModel(
            card: card, activity: ContactActivity(conversations: [row("open"), row("older"), row("oldest")], attachments: []),
            senderMuted: false, canUnsubscribe: false, openConversationMessageIDs: ["first", "open"]
        )
        XCTAssertEqual(pane.recentConversations.map(\.id), ["older", "oldest"])
    }

    /// The sender's organisation's site, never a personal mail provider's.
    func testWebsiteIsTheSendersOrganisationDomain() {
        func pane(_ address: String) -> ContactPaneModel {
            ContactPaneModel(
                card: MailContactCard(name: nil, addresses: [address], organization: nil, jobTitle: nil, phoneNumbers: []),
                activity: .empty, senderMuted: false, canUnsubscribe: false
            )
        }
        XCTAssertEqual(pane("priya@Northwind.example").websiteDomain, "northwind.example")
        XCTAssertEqual(pane("priya@northwind.example").websiteURL?.absoluteString, "https://northwind.example")
        XCTAssertNil(pane("someone@gmail.com").websiteDomain)
        XCTAssertNil(pane("someone@icloud.com").websiteDomain)
        XCTAssertNil(pane("localpart").websiteDomain)
    }
}
