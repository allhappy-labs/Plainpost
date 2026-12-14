import Foundation
import PlainpostCore

// MARK: - Extension points other features fill in (shared contract §8)

/// A template as the Quick Reply submenu lists it.
public struct MailTemplateSummary: Equatable, Identifiable, Sendable {
    public let id: String
    public let name: String

    public init(id: String, name: String) {
        self.id = id
        self.name = name
    }
}

/// What other features plug into the message menu. An entry whose closure is nil is hidden.
/// The templates plan sets `templates` and `quickReply`; the rules plan `blockRuleID`, `block`
/// and `unblock`.
@MainActor
public struct MessageMenuExtensions {
    public var templates: () -> [MailTemplateSummary] = { [] }
    public var quickReply: ((_ messageID: String, _ templateID: String) -> Void)? = nil
    public var blockRuleID: (_ sender: String, _ accountID: AccountID) -> String? = { _, _ in nil }
    public var block: ((_ target: BlockTarget, _ messageID: String) -> Void)? = nil
    public var unblock: ((_ ruleID: String) -> Void)? = nil

    public init() {}
}

// MARK: - The menu

/// What one message's "…" menu does. Every action acts on that message.
enum MessageMenuAction: Hashable, Sendable {
    case reply
    case replyAll
    case forward
    /// Draft Reply with AI: a reply to the conversation's newest message sent to the user.
    case draftReplyWithAI
    case quickReply(templateID: String)
    case sendAgain
    case snooze
    case blockSender
    case blockDomain
    case unblock(ruleID: String)
    case markAsSpam
    case markNotSpam
    case showDetails
}

extension MessageMenuAction {
    /// The catalogue command an entry runs (`MailCommandCatalog`); nil for one only the menu has.
    var command: MailCommandID? {
        switch self {
        case .reply: .reply
        case .replyAll: .replyAll
        case .forward: .forward
        case .snooze: .snooze
        case .markAsSpam: .spam
        case .markNotSpam: .notSpam
        case .draftReplyWithAI, .quickReply, .sendAgain, .blockSender, .blockDomain, .unblock, .showDetails: nil
        }
    }
}

/// What the menu needs to know about one message. `MailSession.messageActionContext` builds it.
struct MessageActionContext: Equatable {
    /// Everyone on the message (sender, To, Cc) other than the user, each once.
    var otherRecipientCount = 0
    /// False while the mailbox is read-only (offline lease, cached read-only runtime).
    var allowsMutations = true
    /// The message is filed in its account's Junk folder.
    var isInJunk = false
    /// The account has one Junk folder to move spam to.
    var hasJunkMailbox = false
    /// The account has more than one Junk folder, so none is chosen for it.
    var hasSeveralJunkMailboxes = false
    /// From one of the user's own addresses, or filed in a Sent folder.
    var isOwn = false
    /// Quick Reply's templates, most recently used first; empty hides it.
    var templates: [MailTemplateSummary] = []
    /// A feature can block senders.
    var canBlock = false
    /// The block rule that matches the sender; non-nil shows Unblock.
    var senderBlockRuleID: String?
    /// The sender's domain is a big free-mail provider: no Block Domain.
    var senderDomainIsFreeMail = false
    /// AI can draft replies here, so Draft Reply with AI shows on messages sent to the user.
    var aiReplyAvailable = false
}

/// One menu item, or a submenu when it has `children`.
struct MessageMenuEntry: Equatable, Identifiable {
    /// The menu's sections, in spec D2's order; a divider separates two sections.
    enum Group: Int, Comparable {
        case respond, quickReply, sendAgain, snooze, block, spam, details

        static func < (lhs: Group, rhs: Group) -> Bool { lhs.rawValue < rhs.rawValue }
    }

    /// Stable; also the item's accessibility identifier suffix (`message-menu.<id>`).
    let id: String
    let title: String
    let systemImage: String
    let group: Group
    /// Nil for a submenu.
    var action: MessageMenuAction?
    var children: [MessageMenuEntry] = []
    /// The catalogue command it runs, when it is one (`MessageMenuAction.command`).
    var command: MailCommandID? { action?.command }
    /// Why the entry can't be used right now; nil when it can.
    var disabledReason: String?

    var isEnabled: Bool { disabledReason == nil }
}

/// A message menu's contents: which entries show, in what order, and why any is disabled. It
/// knows nothing about views, so the iPhone and the Mac render the same entries.
enum MessageMenuModel {
    /// Why every changing entry is disabled while the mailbox is read-only.
    static let readOnlyReason = MobileReadOnlyReason.unknownChangesLine

    static let noJunkFolderReason = "This account has no Junk folder"
    static let severalJunkFoldersReason = "This account has more than one Junk folder"

    /// Mark as Spam outside Junk, Not Spam inside it. Shared with the list rows' menus.
    static func spamEntry(for context: MessageActionContext) -> MessageMenuEntry {
        let changes = context.allowsMutations ? nil : readOnlyReason
        if context.isInJunk {
            return MessageMenuEntry(
                id: "not-spam", title: MailCommandCatalog[.notSpam].menuTitle, systemImage: MailCommandCatalog[.notSpam].menuImage,
                group: .spam, action: .markNotSpam, disabledReason: changes
            )
        }
        return MessageMenuEntry(
            id: "mark-as-spam", title: MailCommandCatalog[.spam].menuTitle, systemImage: MailCommandCatalog[.spam].menuImage,
            group: .spam, action: .markAsSpam,
            disabledReason: changes ?? (
                context.hasJunkMailbox ? nil
                    : context.hasSeveralJunkMailboxes ? severalJunkFoldersReason : noJunkFolderReason
            )
        )
    }

    /// Remind Me…, shared with the list rows' menus: on every account, off only while
    /// read-only. Pressing it is `RemindMeRoute`'s: the picker, a toast or the sheet.
    static func remindEntry(allowsMutations: Bool) -> MessageMenuEntry {
        remindEntry(disabledReason: allowsMutations ? nil : readOnlyReason)
    }

    private static func remindEntry(disabledReason: String?) -> MessageMenuEntry {
        MessageMenuEntry(
            id: "snooze", title: MailCommandCatalog[.snooze].menuTitle, systemImage: MailCommandCatalog[.snooze].menuImage,
            group: .snooze, action: .snooze, disabledReason: disabledReason
        )
    }

    static func entries(for context: MessageActionContext) -> [MessageMenuEntry] {
        let changes = context.allowsMutations ? nil : readOnlyReason
        var entries = [
            MessageMenuEntry(
                id: "reply", title: MailCommandCatalog[.reply].menuTitle, systemImage: MailCommandCatalog[.reply].menuImage,
                group: .respond, action: .reply, disabledReason: changes
            ),
        ]
        if context.otherRecipientCount > 1 {
            entries.append(MessageMenuEntry(
                id: "reply-all", title: MailCommandCatalog[.replyAll].menuTitle, systemImage: MailCommandCatalog[.replyAll].menuImage,
                group: .respond, action: .replyAll, disabledReason: changes
            ))
        }
        entries.append(MessageMenuEntry(
            id: "forward", title: MailCommandCatalog[.forward].menuTitle, systemImage: MailCommandCatalog[.forward].menuImage,
            group: .respond, action: .forward, disabledReason: changes
        ))
        // Hidden, not disabled, when it can't run: no AI, read-only mail, or the user's own message.
        if context.aiReplyAvailable, context.allowsMutations, !context.isOwn {
            entries.append(MessageMenuEntry(
                id: "draft-reply-ai", title: "Draft Reply with AI", systemImage: "wand.and.sparkles",
                group: .respond, action: .draftReplyWithAI, disabledReason: nil
            ))
        }
        if !context.templates.isEmpty {
            entries.append(MessageMenuEntry(
                id: "quick-reply", title: "Quick Reply", systemImage: "text.bubble", group: .quickReply,
                children: context.templates.map {
                    MessageMenuEntry(
                        id: "quick-reply.\($0.id)", title: $0.name, systemImage: "text.bubble",
                        group: .quickReply, action: .quickReply(templateID: $0.id), disabledReason: changes
                    )
                },
                disabledReason: changes
            ))
        }
        if context.isOwn {
            entries.append(MessageMenuEntry(
                id: "send-again", title: "Send Again", systemImage: "paperplane",
                group: .sendAgain, action: .sendAgain, disabledReason: changes
            ))
        }
        entries.append(remindEntry(allowsMutations: context.allowsMutations))
        if !context.isOwn {
            if let ruleID = context.senderBlockRuleID {
                entries.append(MessageMenuEntry(
                    id: "unblock", title: "Unblock", systemImage: "hand.raised.slash",
                    group: .block, action: .unblock(ruleID: ruleID), disabledReason: changes
                ))
            } else if context.canBlock {
                var children = [MessageMenuEntry(
                    id: "block-sender", title: "Block Sender", systemImage: "person.crop.circle.badge.xmark",
                    group: .block, action: .blockSender, disabledReason: changes
                )]
                if !context.senderDomainIsFreeMail {
                    children.append(MessageMenuEntry(
                        id: "block-domain", title: "Block Domain", systemImage: "globe",
                        group: .block, action: .blockDomain, disabledReason: changes
                    ))
                }
                entries.append(MessageMenuEntry(
                    id: "block", title: "Block", systemImage: "hand.raised", group: .block,
                    children: children, disabledReason: changes
                ))
            }
        }
        entries.append(spamEntry(for: context))
        entries.append(MessageMenuEntry(
            id: "details", title: "Details", systemImage: "info.circle", group: .details, action: .showDetails
        ))
        return entries
    }
}
