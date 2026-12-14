import Foundation
import PlainpostAI
import PlainpostCore

/// What a platform does for the menu actions that need its own UI.
@MainActor
struct MessageMenuHost {
    /// Opens Compose: the iPhone sheet, or a Mac composer window.
    let compose: @MainActor (ComposeRequest) -> Void
    /// Shows the Details sheet.
    var showDetails: @MainActor (MessageDetails) -> Void = { _ in }
    /// Quick Reply goes to `compose` too, as Reply does, instead of the session's own path
    /// (which opens a message outside the open conversation in the mailbox first). The Ask
    /// Mail source reader sets it: its reply closes the reader, then opens over the chat.
    var quickReplyComposes = false
}

/// A list row's Mark as Spam or Not Spam: the entry to show, and the mail action it runs
/// (nil while the entry is disabled).
struct SpamRowAction: Equatable {
    let entry: MessageMenuEntry
    let mailAction: InboxMailAction?
}

/// The message menu's session side, shared by the iPhone conversation and the Mac reader:
/// what each message's menu offers, and running an entry on that message.
extension MailSession {
    /// Every address the user sends from, lowercased.
    var menuOwnAddresses: Set<String> {
        Self.ownAddresses(of: accountSetup)
    }

    /// The same set for callers that run before the session exists.
    @MainActor
    static func ownAddresses(of accountSetup: AccountSetupViewModel) -> Set<String> {
        Set(accountSetup.accounts.map { $0.email.rawValue.lowercased() })
    }

    /// The "…" menu for one message of the open conversation. `shownIn` is the mailbox the
    /// platform shows that message from, when it knows it.
    func messageMenuEntries(for message: ThreadMessageModel, shownIn mailboxPath: String?) -> [MessageMenuEntry] {
        MessageMenuModel.entries(for: messageActionContext(for: message, shownIn: mailboxPath))
    }

    /// A message's account, as views ask on every redraw: from `messageFacts`, so the store is
    /// read once per message after each load.
    func menuAccount(forMessageID messageID: String) -> Account? {
        messageFacts.account(messageID) { accountForMessage($0) }
    }

    func messageActionContext(for message: ThreadMessageModel, shownIn mailboxPath: String?) -> MessageActionContext {
        let accountID = menuAccount(forMessageID: message.id)?.id
        let extensions = messageMenuExtensions
        return Self.messageActionContext(
            for: message, ownAddresses: menuOwnAddresses, allowsMutations: allowsMailboxMutations(),
            mailboxRole: menuMailboxRole(of: message.id, shownIn: mailboxPath, accountID: accountID),
            hasJunkMailbox: accountID.map { directory.junkMailboxPath(forAccount: $0) != nil } ?? false,
            hasSeveralJunkMailboxes: accountID.map { directory.junkMailboxCount(forAccount: $0) > 1 } ?? false,
            templates: extensions.quickReply == nil ? [] : extensions.templates(),
            canBlock: extensions.block != nil,
            senderBlockRuleID: extensions.unblock == nil
                ? nil
                : accountID.flatMap { extensions.blockRuleID(MailSenderDisplay.address(message.sender), $0) },
            aiReplyAvailable: conversationAI.draftAvailability(readOnlyReason: nil).isAvailable
        )
    }

    /// The menu's context from what is known about the message. Pure, so every rule is testable.
    static func messageActionContext(
        for message: ThreadMessageModel, ownAddresses: Set<String>, allowsMutations: Bool,
        mailboxRole: MailboxFolder.Role? = nil, hasJunkMailbox: Bool = false, hasSeveralJunkMailboxes: Bool = false, templates: [MailTemplateSummary] = [],
        canBlock: Bool = false, senderBlockRuleID: String? = nil, aiReplyAvailable: Bool = false
    ) -> MessageActionContext {
        var context = MessageActionContext(
            otherRecipientCount: otherRecipientCount(of: message, ownAddresses: ownAddresses),
            allowsMutations: allowsMutations
        )
        context.isInJunk = mailboxRole == .junk
        context.hasJunkMailbox = hasJunkMailbox
        context.hasSeveralJunkMailboxes = hasSeveralJunkMailboxes
        context.aiReplyAvailable = aiReplyAvailable
        // The same rule replies use: one of the user's addresses, or filed in Sent.
        context.isOwn = ReplyAddressPolicy.isOwnMessage(
            sender: EmailAddress(message.sender), ownAddresses: ownAddresses, inSentFolder: mailboxRole == .sent
        )
        context.templates = templates
        context.canBlock = canBlock
        context.senderBlockRuleID = senderBlockRuleID
        context.senderDomainIsFreeMail = FreeMailDomains.contains(senderDomain(of: message.sender))
        return context
    }

    /// The sender's domain, bare and lowercased ("Promo <Deals@Shop.example>" → "shop.example").
    static func senderDomain(of sender: String) -> String {
        let address = MailSenderDisplay.address(sender)
        guard let at = address.lastIndex(of: "@") else { return "" }
        return address[address.index(after: at)...].lowercased()
    }

    /// Every mailbox the message has a copy in, as views ask on every redraw: read once per
    /// message after each load.
    func copyMailboxPaths(of messageID: String) -> [String] {
        messageFacts.copyPaths(messageID) { messageMailboxPaths($0) }
    }

    /// The mailbox a menu action acts in: the one the platform shows the message from, or else
    /// the message's own; another message of the thread may be filed elsewhere.
    func menuMailboxPath(of messageID: String, shownIn mailboxPath: String?) -> String? {
        mailboxPath ?? messageFacts.mailboxPath(messageID) { messageSummary($0)?.mailboxPath }
    }

    private func menuMailboxRole(of messageID: String, shownIn mailboxPath: String?, accountID: AccountID?) -> MailboxFolder.Role? {
        guard let accountID, let path = menuMailboxPath(of: messageID, shownIn: mailboxPath) else { return nil }
        return directory.role(ofPath: path, forAccount: accountID)
    }

    /// The mail action behind Mark as Spam or Not Spam; nil when the account has no Junk
    /// folder to move to, or for any other entry.
    func spamMailAction(_ action: MessageMenuAction, messageID: String) -> InboxMailAction? {
        guard let accountID = menuAccount(forMessageID: messageID)?.id else { return nil }
        switch action {
        case .markAsSpam: return directory.junkMailboxPath(forAccount: accountID).map { .markAsJunk(junkPath: $0) }
        case .markNotSpam: return .markNotJunk(inboxPath: directory.inboxMailboxPath(forAccount: accountID))
        default: return nil
        }
    }

    /// Mark as Spam or Not Spam for a list row, as the message menu decides it.
    func spamRowAction(forMessageID messageID: String, shownIn mailboxPath: String?) -> SpamRowAction {
        let accountID = menuAccount(forMessageID: messageID)?.id
        var context = MessageActionContext(allowsMutations: allowsMailboxMutations())
        context.isInJunk = menuMailboxRole(of: messageID, shownIn: mailboxPath, accountID: accountID) == .junk
        context.hasJunkMailbox = accountID.map { directory.junkMailboxPath(forAccount: $0) != nil } ?? false
        context.hasSeveralJunkMailboxes = accountID.map { directory.junkMailboxCount(forAccount: $0) > 1 } ?? false
        let entry = MessageMenuModel.spamEntry(for: context)
        var mailAction = entry.isEnabled ? entry.action.flatMap { spamMailAction($0, messageID: messageID) } : nil
        if case .markAsJunk? = mailAction, isOwnMail(messageID) { mailAction = nil }
        return SpamRowAction(entry: entry, mailAction: mailAction)
    }

    /// The user's own mail, which is never spam: sent from one of their addresses, or with a
    /// copy in their account's Sent.
    func isOwnMail(_ messageID: String) -> Bool {
        if let from = messageSummary(messageID)?.from.rawValue.lowercased(),
           menuOwnAddresses.contains(where: { $0.lowercased() == from }) { return true }
        guard let accountID = menuAccount(forMessageID: messageID)?.id else { return false }
        return copyMailboxPaths(of: messageID).contains { directory.role(ofPath: $0, forAccount: accountID) == .sent }
    }

    /// Everyone on the message (sender, To, Cc) other than the user, each address once.
    static func otherRecipientCount(of message: ThreadMessageModel, ownAddresses: Set<String>) -> Int {
        var others = Set<String>()
        for raw in [message.sender] + message.to + message.cc {
            let address = MailSenderDisplay.address(raw).lowercased()
            guard !address.isEmpty, !ownAddresses.contains(address) else { continue }
            others.insert(address)
        }
        return others.count
    }

    /// Reply All is offered only when it reaches someone Reply wouldn't: more than one other
    /// person on the message. Bcc doesn't count, since Reply All never addresses it.
    func offersReplyAll(toMessageID messageID: String?, in thread: ThreadDetailModel?) -> Bool {
        guard let message = thread?.messages.first(where: { $0.id == messageID }) else { return false }
        return Self.otherRecipientCount(of: message, ownAddresses: menuOwnAddresses) > 1
    }

    /// The user's own message: from one of their addresses, or filed in a Sent folder.
    func isOwnMessage(_ message: ThreadMessageModel, shownIn mailboxPath: String? = nil) -> Bool {
        let accountID = menuAccount(forMessageID: message.id)?.id
        return ReplyAddressPolicy.isOwnMessage(
            sender: EmailAddress(message.sender), ownAddresses: menuOwnAddresses,
            inSentFolder: menuMailboxRole(of: message.id, shownIn: mailboxPath, accountID: accountID) == .sent
        )
    }

    /// Details for one message: the reader's fields plus what the store keeps. Bcc only
    /// for the user's own messages.
    func messageDetails(for message: ThreadMessageModel) -> MessageDetails {
        MessageDetails.make(message: message, summary: messageSummary(message.id), isOwn: isOwnMessage(message))
    }

    /// Runs a menu entry on its own message: a reply answers that message, not the newest.
    func performMenuAction(
        _ action: MessageMenuAction, on message: ThreadMessageModel, shownIn mailboxPath: String?, host: MessageMenuHost
    ) {
        // The platforms disable changing entries while read-only; refuse here too, as Reply from a
        // list row does. Details only reads.
        guard action == .showDetails || allowsMailboxMutations() else { return }
        switch action {
        case .reply: host.compose(.reply(messageID: message.id))
        case .replyAll: host.compose(.replyAll(messageID: message.id))
        case .forward: host.compose(.forward(messageID: message.id))
        case .draftReplyWithAI: host.compose(.replyDraftingWithAI(messageID: message.id))
        case .sendAgain: host.compose(.sendAgain(messageID: message.id))
        case .quickReply(let templateID):
            if host.quickReplyComposes {
                host.compose(.quickReply(messageID: message.id, templateID: templateID))
            } else {
                messageMenuExtensions.quickReply?(message.id, templateID)
            }
        case .snooze:
            requestRemindMe([MessageID(message.id)], anchors: [.conversationHeader, .row(message.id)])
        case .blockSender:
            messageMenuExtensions.block?(.sender(MailSenderDisplay.address(message.sender)), message.id)
        case .blockDomain:
            messageMenuExtensions.block?(.domain(Self.senderDomain(of: message.sender)), message.id)
        case .unblock(let ruleID):
            messageMenuExtensions.unblock?(ruleID)
        case .markAsSpam, .markNotSpam:
            guard let mailAction = spamMailAction(action, messageID: message.id),
                  action != .markAsSpam || !isOwnMail(message.id) else { return }
            actions.perform(mailAction, messageID: message.id, shownIn: menuMailboxPath(of: message.id, shownIn: mailboxPath))
        case .showDetails: host.showDetails(messageDetails(for: message))
        }
    }
}
