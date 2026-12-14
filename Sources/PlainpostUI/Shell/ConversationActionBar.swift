import Foundation
import PlainpostCore

/// One control in a conversation's action bar, as both apps draw it: the iPhone's glass capsule
/// and the Mac reader's header.
struct ConversationActionBarItem: Equatable, Identifiable, Sendable {
    let action: MailTriageAction
    /// What it does now: "Done" or "Not done", "Star" or "Unstar", "Mark Read" or "Mark Unread".
    let title: String
    /// The bar's glyph: a starred conversation's star is filled, where its menu entry reads Unstar.
    let systemImage: String
    /// The Mac's key for it ("E", "⇧E", "⌫"); nil for none.
    let keys: String?
    let isEnabled: Bool
    /// A state that's on: the starred star, in the star's yellow on both apps.
    let isActive: Bool
    /// Done, the bar's primary action, drawn louder than the rest (never Not done).
    let isPrimary: Bool
    let isDestructive: Bool

    var id: MailTriageAction { action }

    /// The tooltip, with its key as the Mac's other controls give it: "Done (E)".
    var help: String { keys.map { "\(title) (\($0))" } ?? title }

    /// "conversation.action.done": the Mac header's control.
    var accessibilityIdentifier: String { ConversationActionBar.accessibilityIdentifier(for: action) }
}

/// The conversation's action bar from the saved layout (`MailActionLayout.bar`): each action as it
/// resolves on the open conversation. Pure, so one test covers both apps.
enum ConversationActionBar {
    /// - `isOffered`: drops an action the host can't offer at all (the iPhone's Remind Me before
    ///   the thread loads).
    /// - `isEnabled`: the host's own reason to switch one off (a change still pending).
    static func items(
        _ actions: [MailTriageAction],
        in context: MailActionContext,
        isOffered: (MailTriageAction) -> Bool = { _ in true },
        isEnabled: (MailTriageAction) -> Bool = { _ in true }
    ) -> [ConversationActionBarItem] {
        actions.filter(isOffered).map { action in
            let resolved = action.resolve(in: context)
            let title = resolved?.title ?? action.catalogueTitle
            return ConversationActionBarItem(
                action: action,
                title: title,
                systemImage: barImage(action, resolved: resolved, context: context),
                keys: action.keys(resolvedTitle: title),
                isEnabled: resolved != nil && isEnabled(action),
                isActive: action == .star && context.isFlagged,
                isPrimary: action == .done && title != MailTriageAction.notDoneTitle,
                isDestructive: resolved?.isDestructive ?? false
            )
        }
    }

    /// The bar's glyph: the resolved action's, except the star, which shows the state (filled
    /// while starred) rather than what pressing it does.
    private static func barImage(_ action: MailTriageAction, resolved: MailResolvedAction?, context: MailActionContext) -> String {
        if action == .star { return context.isFlagged ? "star.fill" : "star" }
        return resolved?.systemImage ?? action.catalogueImage
    }

    /// Runs of one group (triage, organise) in the bar's order: each run is one capsule on the
    /// Mac. The default bar gives two, Done … Mark Unread and Star … Move.
    static func groups(_ items: [ConversationActionBarItem]) -> [[ConversationActionBarItem]] {
        var groups: [[ConversationActionBarItem]] = []
        for item in items {
            if let last = groups.last?.last, last.action.group == item.action.group {
                groups[groups.count - 1].append(item)
            } else {
                groups.append([item])
            }
        }
        return groups
    }

    static func accessibilityIdentifier(for action: MailTriageAction) -> String {
        "conversation.action.\(action.rawValue)"
    }

    /// The overflow menu's identifier on the Mac (⋯).
    static let moreIdentifier = "conversation.action.more"
}

/// Where the open conversation sits in the list under it, beside the header's ↑ and ↓: "12 / 48".
/// Nil when it isn't on the list (opened from search) or the list holds only it.
struct ConversationPosition: Equatable, Sendable {
    let index: Int
    let count: Int

    init?(messageID: String, in orderedIDs: [String]) {
        guard orderedIDs.count > 1, let index = orderedIDs.firstIndex(of: messageID) else { return nil }
        self.index = index + 1
        count = orderedIDs.count
    }

    var text: String { "\(index) / \(count)" }
    var accessibilityLabel: String { "Conversation \(index) of \(count)" }
}

extension MailSession {
    /// The open conversation as its bar resolves, the same on both apps: Done (Not done) from
    /// where its copies are; else the folder it's listed or filed in, never the archive (a Gmail
    /// copy in All Mail beside the Inbox isn't Done). `trashOffersDeletePermanently`: the
    /// iPhone's Trash reads Delete Permanently in the Trash; the Mac keeps ⌫'s Trash there.
    func conversationActionContext(
        messageID: String, shownIn: String?, listRole: MailboxFolder.Role?,
        isUnread: Bool, isFlagged: Bool, trashOffersDeletePermanently: Bool
    ) -> MailActionContext {
        let role: MailboxFolder.Role?
        if NotDone.isDone(copyRoles: copyRoles(ofMessage: messageID, shownIn: shownIn)) {
            role = .archive
        } else {
            let filed = listRole ?? triageRole(ofMessage: messageID)
            role = filed == .archive || (filed == .trash && !trashOffersDeletePermanently) ? nil : filed
        }
        return MailActionContext(
            isUnread: isUnread, isFlagged: isFlagged, allowsMutations: allowsMailboxMutations(),
            offersPermanentDelete: offersPermanentDelete, folderRole: role,
            primaryRemoval: removalAction(forMessageID: messageID),
            isMuted: threadMuteRule(forMessageID: messageID) != nil
        )
    }

    /// Whether a bar action can act on this conversation past what its context says: Spam needs
    /// the account's Junk folder (and not the user's own mail), Mute a conversation it can name.
    func conversationActionCanAct(_ action: MailTriageAction, messageID: String, shownIn: String?) -> Bool {
        switch action {
        case .spam: spamRowAction(forMessageID: messageID, shownIn: shownIn).mailAction != nil
        case .mute: threadMuteRule(forMessageID: messageID) != nil || muteThreadTarget(forMessageID: messageID) != nil
        default: true
        }
    }

    /// The state line's ✕ on the reminder: it goes, with the reminders' own toast and Undo.
    func removeConversationReminder(messageID: String) {
        guard let reminders = snoozedMail, let row = conversationReminder(messageID: messageID, in: reminders) else { return }
        Task { await reminders.unsnooze(row) }
    }
}
