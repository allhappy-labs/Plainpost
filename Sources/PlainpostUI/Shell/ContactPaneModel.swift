import Foundation
import PlainpostCore

/// A sender as the Contact pane's card shows them: from their Apple Contacts card when there
/// is one, else from the mail alone (a name and the one address).
struct MailContactCard: Equatable {
    let name: String?
    let addresses: [String]
    let organization: String?
    let jobTitle: String?
    let phoneNumbers: [String]

    /// The card for the open message's sender: their Contacts card when it has the address,
    /// else the name and address the mail gives.
    static func card(address: String, displayName: String?, directory: ContactDirectorySnapshot) -> MailContactCard {
        if directory.authorization.permitsReading, let card = directory.card(for: address) { return card }
        return MailContactCard(
            name: displayName, addresses: [MailContact.normalizedEmail(address)],
            organization: nil, jobTitle: nil, phoneNumbers: []
        )
    }

    /// The name to show: the name, else the first address.
    var title: String {
        let trimmed = name?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        return trimmed.isEmpty ? (addresses.first ?? "") : trimmed
    }

    /// "Job title · Company", or whichever of them the card has; nil with neither.
    var role: String? {
        let parts = [jobTitle, organization].compactMap { $0 }
        return parts.isEmpty ? nil : parts.joined(separator: " · ")
    }
}

/// Whose card the Contact pane (Mac) or the contact sheet (iPhone) shows: the focused message's
/// sender, or anyone on a message picked from its header (the name, or the People list), with
/// the message they were picked from.
struct ContactPaneSender: Equatable, Hashable, Identifiable {
    let messageID: String
    let address: String
    let displayName: String?
    /// They sent `messageID`: only their card offers Unsubscribe, which follows that message's
    /// List-Unsubscribe.
    var isMessageSender = true
    /// One of the user's own addresses: no sender actions (Mute, splits, Unsubscribe) apply.
    var isOwn = false

    var id: String { "\(messageID)|\(normalizedAddress)" }

    var normalizedAddress: String { MailContact.normalizedEmail(address) }

    /// Unsubscribe may be offered on their card (the message must still carry a usable link).
    var offersUnsubscribe: Bool { isMessageSender && !isOwn }

    /// The address Mute Sender, Always Important and Move to Split act on; nil for the user's own
    /// addresses.
    var ruleAddress: String? {
        let address = normalizedAddress
        return isOwn || address.isEmpty ? nil : address
    }
}

/// The mail a sender's Contact pane lists: their latest conversations and the attachments they
/// sent, newest first, from this device's mail only.
struct ContactActivity: Equatable, Sendable {
    static let conversationLimit = 5
    static let attachmentLimit = 6
    static let empty = ContactActivity(conversations: [], attachments: [])

    let conversations: [MessageRowModel]
    let attachments: [MailAttachment]

    /// Keeps at most `conversationLimit` conversations and `attachmentLimit` files; the images
    /// a body shows in place aren't files, so they don't count.
    init(conversations: [MessageRowModel], attachments: [MailAttachment]) {
        self.conversations = Array(conversations.prefix(Self.conversationLimit))
        self.attachments = Array(MailAttachment.files(attachments).prefix(Self.attachmentLimit))
    }

    /// The same, from a Sync Node snapshot's messages (any order, one entry per copy), by the
    /// store's rule: the conversations where `address` wrote, or the user (`ownAddresses`)
    /// wrote to them in To or Cc, each as its newest live message, newest first; and the
    /// attachments of their own messages. Large snapshots: call it off the main actor.
    nonisolated static func fromSnapshot(
        _ messages: [MessageSummary], address: String, ownAddresses: Set<String> = []
    ) -> ContactActivity {
        let person = EmailAddress.normalized(address)
        let own = Set(ownAddresses.map(EmailAddress.normalized)).subtracting([person])
        func key(_ message: MessageSummary) -> String {
            StarredMailbox.listGroupKey(threadID: message.threadID, messageID: message.id, subject: message.subject)
        }
        var seenMessages = Set<MessageID>()
        let live = messages
            .filter { !$0.isDeleted }
            .sorted { lhs, rhs in
                let (l, r) = (lhs.sentAt ?? .distantPast, rhs.sentAt ?? .distantPast)
                return l == r ? lhs.id.rawValue > rhs.id.rawValue : l > r
            }
            .filter { seenMessages.insert($0.id).inserted }
        let fromThem = live.filter { EmailAddress.normalized($0.from.rawValue) == person }
        let toThem = live.filter { message in
            own.contains(EmailAddress.normalized(message.from.rawValue))
                && (message.to + message.cc).contains { EmailAddress.normalized($0.rawValue) == person }
        }
        let involved = Set((fromThem + toThem).map(key))
        var seenConversations = Set<String>()
        let conversations = live
            .filter { involved.contains(key($0)) && seenConversations.insert(key($0)).inserted }
            .prefix(conversationLimit)
            .map(MessageRowModel.init(message:))
        return ContactActivity(conversations: Array(conversations), attachments: fromThem.flatMap(\.attachments))
    }
}

/// What a Contact pane's `ContactActivity` was read for: the sender's address, in an account
/// scope (nil for all accounts).
struct ContactActivityKey: Equatable {
    let address: String
    let accountID: AccountID?
}

/// When the Contact pane reads its mail: for another sender or scope, and again on every
/// mailbox change (`MailboxRefreshBus.revision`, what Done, Muted and Starred reload on). The
/// mail read for the same sender and scope stays shown while it reloads.
struct ContactActivityLoad: Equatable {
    let key: ContactActivityKey
    let refreshRevision: Int

    /// The mail to show for `key`: what was last read for it, else none yet.
    static func shown(for key: ContactActivityKey?, loaded: (key: ContactActivityKey, activity: ContactActivity)?) -> ContactActivity {
        guard let key, let loaded, loaded.key == key else { return .empty }
        return loaded.activity
    }
}

/// The Contact pane for the open conversation's sender: their card, recent conversations and
/// attachments, and the sender actions on offer.
struct ContactPaneModel: Equatable {
    let card: MailContactCard
    /// At most five, newest first, one per conversation.
    let recentConversations: [MessageRowModel]
    /// At most six, newest first.
    let recentAttachments: [MailAttachment]
    let senderMuted: Bool
    let canUnsubscribe: Bool
    /// Where the sender is pinned (Always Important, or a split); nil leaves them to the
    /// classifier.
    let senderOverride: SenderSplitTarget?
    /// The tabs "Move to split…" offers, Important first; empty when splits aren't in use.
    let splitChoices: [InboxSplitTab]

    init(
        card: MailContactCard, activity: ContactActivity, senderMuted: Bool, canUnsubscribe: Bool,
        senderOverride: SenderSplitTarget? = nil, splitChoices: [InboxSplitTab] = [],
        openConversationMessageIDs: Set<String> = [], isOwn: Bool = false
    ) {
        self.isOwn = isOwn
        self.card = card
        // The conversation open beside the pane is already on screen: the list is their others.
        self.recentConversations = activity.conversations.filter { !openConversationMessageIDs.contains($0.id) }
        self.recentAttachments = activity.attachments
        self.senderMuted = senderMuted
        self.canUnsubscribe = canUnsubscribe
        self.senderOverride = senderOverride
        // All shows every split's mail: no sender is pinned there.
        self.splitChoices = splitChoices.filter { $0.id != .all }
    }

    /// One of the user's own addresses: no website link to their own domain.
    let isOwn: Bool

    /// The "Always Important" toggle's state.
    var isAlwaysImportant: Bool { senderOverride == .important }

    /// The pin after the toggle: on pins to Important; off clears an Important pin and keeps a
    /// split pin.
    func target(alwaysImportant isOn: Bool) -> SenderSplitTarget? {
        isOn ? .important : (senderOverride == .important ? nil : senderOverride)
    }

    /// One item of "Move to split…": nil target is Automatic (no pin).
    struct SplitChoice: Equatable, Identifiable {
        let target: SenderSplitTarget?
        let title: String
        let isChecked: Bool

        var id: String { target?.splitID.rawValue ?? "automatic" }
    }

    /// "Move to split…": Automatic, then every tab, the current pin checked.
    var moveToSplitChoices: [SplitChoice] {
        [SplitChoice(target: nil, title: "Automatic", isChecked: senderOverride == nil)]
            + splitChoices.map { tab in
                let target = SenderSplitTarget(splitID: tab.id)
                return SplitChoice(target: target, title: tab.title, isChecked: senderOverride == target)
            }
    }

    /// The split menu's button: where the sender goes now ("Automatic" without a pin).
    var currentSplitTitle: String {
        moveToSplitChoices.first(where: \.isChecked)?.title ?? "Automatic"
    }

    /// The sender address the pane is about: the open message's.
    var address: String { card.addresses.first ?? "" }

    /// Mail providers whose domain says nothing about the sender: no website link for them.
    static let personalMailDomains: Set<String> = [
        "gmail.com", "googlemail.com", "icloud.com", "me.com", "mac.com", "outlook.com", "hotmail.com",
        "live.com", "msn.com", "yahoo.com", "ymail.com", "aol.com", "proton.me", "protonmail.com",
        "pm.me", "gmx.com", "gmx.net", "gmx.de", "gmx.ch", "web.de", "fastmail.com", "hey.com",
        "zoho.com", "yandex.com", "mail.com", "bluewin.ch", "purelymail.com",
    ]

    /// The sender's organisation's domain ("northwind.example"), shown as a website link; nil
    /// for a personal mail provider or an address without a domain.
    var websiteDomain: String? {
        guard !isOwn, let at = address.lastIndex(of: "@") else { return nil }
        let domain = address[address.index(after: at)...].lowercased()
        guard domain.contains("."), !Self.personalMailDomains.contains(domain) else { return nil }
        return domain
    }

    /// The website link's address: the domain over https.
    var websiteURL: URL? { websiteDomain.flatMap { URL(string: "https://\($0)") } }

    /// "Mute sender", or "Unmute sender" once they are muted.
    var muteSenderTitle: String { senderMuted ? "Unmute sender" : "Mute sender" }
    /// Its glyph: a slashed bell to mute, a bell to unmute (the Mac column and the iPhone sheet).
    var muteSenderSymbol: String { senderMuted ? "bell" : "bell.slash" }

    /// The Settings page where the user allows Contacts access.
    static let contactsSettingsURL = URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_Contacts")!

    /// What the card offers for Contacts access: to ask for it (never asked yet), or to open
    /// System Settings (denied or restricted); nothing once it is granted or unavailable.
    /// Both read as the same one-line link (the r8 panel saw the copy flip between screens and
    /// the settings sentence wrap to two lines); the ellipsis and the tooltip say the denied one
    /// opens System Settings.
    enum ContactsAccessPrompt: Equatable {
        case ask, openSettings

        var title: String {
            switch self {
            case .ask: "Show details from Contacts"
            case .openSettings: "Show details from Contacts…"
            }
        }

        /// The link's tooltip and VoiceOver hint.
        var help: String {
            switch self {
            case .ask: "Ask for access to Contacts to show this sender's card."
            case .openSettings: "Contacts access is off. Opens System Settings to allow it."
            }
        }
    }

    static func contactsAccessPrompt(_ authorization: ContactDirectoryAuthorization) -> ContactsAccessPrompt? {
        switch authorization {
        case .notDetermined: .ask
        case .denied, .restricted: .openSettings
        case .authorized, .limited, .unavailable: nil
        }
    }
}
