#if os(macOS)
import Foundation
import PlainpostCore

/// One account ⌘K can switch to.
struct CommandAccount: Equatable {
    var scope: MailAccountScope
    var name: String
}

/// Mute for the one conversation ⌘K acts on.
struct CommandMuteState: Equatable {
    /// The conversation has a root Message-ID, so it can be muted.
    var canMute: Bool
    /// It is muted: the command unmutes.
    var isMuted: Bool
    /// Its sender, for Mute sender; nil offers none (the user's own address).
    var sender: String?
    var senderIsMuted: Bool
}

/// What ⌘K can act on right now, which decides the commands it lists.
struct CommandContext: Equatable {
    /// A conversation is open in the reader.
    var hasConversation: Bool
    /// How many conversations the list's keys act on: the selection, else the focused row (1).
    var selectionCount: Int
    /// The accounts in drawer order.
    var accounts: [CommandAccount]
    var smartInboxEnabled: Bool
    /// A mail action or a send can be undone.
    var canUndo: Bool = false
    /// Mute and Mute sender, when one conversation is the target; nil otherwise.
    var mute: CommandMuteState?
    /// Unsubscribe is offered for the one conversation ⌘K acts on.
    var offersUnsubscribe = false
    /// The Inbox split tabs, Important first.
    var splitTabs: [InboxSplitTab] = []
    /// The sender of the one conversation ⌘K acts on; nil for none, several, or the user's own.
    var focusedSender: String?
    /// Where that sender is pinned, if anywhere.
    var senderOverride: SenderSplitTarget?
    /// Splits are in use (a store-backed session with Smart Inbox on): the split commands show.
    var showsSplits = false
    /// Get Me To Zero… shows (a store-backed session, with or without Smart Inbox).
    var offersGetMeToZero = false
    /// A calendar can take a new event, so New Event shows.
    var hasWritableCalendar = false
    /// AI is on: the summary and Ask commands show.
    var aiAvailable = false
    /// The Smart Inbox labels, for Go to <label>.
    var labels: [CommandLabel] = []
}

/// A label ⌘K can go to.
struct CommandLabel: Equatable {
    var id: String
    var title: String
}

/// What running a ⌘K command does. Key actions go through the same code as the single keys.
enum CommandAction: Equatable {
    case key(MailKeyCommand)
    case account(MailAccountScope)
    case addAccount, settings, approvals, aiIndex, smartInbox, search
    /// Refresh Mail (⌘R): Sync Now.
    case refreshMail
    /// Mute sender, or Unmute sender when they are muted.
    case muteSender
    /// Unsubscribe from the conversation's sender (⌘U).
    case unsubscribe
    /// Move to Important / Move to Split › <name>: pins the conversation's sender.
    case moveSender(SenderSplitTarget)
    /// Go to <split>: the Inbox, on that tab.
    case goToSplit(InboxSplitID)
    case newSplit, splitSettings
    /// Get Me To Zero…: its sheet.
    case getMeToZero
    /// New Event: Calendar, with the form at the next half hour.
    case newEvent
    case goToCalendar, calendarSettings
    /// New Ask Chat: the right panel on Ask, in a new chat.
    case newAskChat
    /// Go to <label>: its conversations.
    case goToLabel(String)
}

enum CommandRegistry {
    /// What G L types into ⌘K: it finds every Go to <label>.
    static let labelPickerQuery = "Go to label"

    /// Why G L has nowhere to go; nil when it opens ⌘K.
    static func labelPickerNotice(aiOff: Bool, hasLabels: Bool) -> String? {
        if aiOff { return "Turn on AI to use Auto Labels." }
        return hasLabels ? nil : "No Auto Labels yet. Add one in Settings › Rules & Labels."
    }

    /// The commands for `context`, in ⌘K's groups: Actions, Go to, Mailbox, Accounts & Settings,
    /// Agent, then Search mail. Titles are in sentence case (a mailbox, split, label or account
    /// keeps its own name); glyphs are single outline SF Symbols, which ⌘K draws at 15 pt regular.
    static func commands(for context: CommandContext) -> [CommandCenterCommand] {
        var list: [CommandCenterCommand] = []
        func add(
            _ id: String, _ title: String, _ category: CommandCenterCategory, _ image: String, _ shortcut: String? = nil,
            keywords: [String] = []
        ) {
            list.append(CommandCenterCommand(
                id: id, title: title, category: category, systemImage: image, keyboardShortcut: shortcut, keywords: keywords
            ))
        }

        if context.hasConversation || context.selectionCount > 0 {
            // A catalogue command (`MailCommandCatalog`), by its contract ID, with ⌘K's words and glyph.
            func addCommand(_ id: MailCommandID) {
                let command = MailCommandCatalog[id]
                list.append(CommandCenterCommand(
                    id: id.rawValue, title: command.commandTitle, category: .actions, systemImage: command.commandImage,
                    keyboardShortcut: command.key?.display, keywords: []
                ))
            }
            addCommand(.archive)
            addCommand(.unarchive)
            // One conversation at a time (⇧M acts on the focused or open one).
            if let mute = context.mute, context.selectionCount <= 1 {
                if mute.canMute { addCommand(mute.isMuted ? .unmute : .mute) }
                if mute.sender != nil {
                    add("action.muteSender", mute.senderIsMuted ? "Unmute sender" : "Mute sender", .actions,
                        mute.senderIsMuted ? "person" : "person.slash")
                }
            }
            if context.offersUnsubscribe, context.selectionCount <= 1 {
                add("action.unsubscribe", "Unsubscribe", .actions, "minus.circle", "⌘U")
            }
            if context.showsSplits, context.selectionCount <= 1, context.focusedSender != nil {
                let moves = SenderSplitMoves(tabs: context.splitTabs, current: context.senderOverride)
                if moves.offersMoveToImportant {
                    add("action.moveToImportant", SenderSplitMoves.moveToImportantTitle, .actions, SenderSplitMoves.moveToImportantSymbol)
                }
                for split in moves.splits {
                    add("action.moveToSplit.\(split.id.rawValue)", "Move to split › \(split.title)",
                        .actions, "rectangle.split.3x1")
                }
            }
            addCommand(.snooze)
            // One conversation. Without a calendar it says what is missing, as B does.
            if context.selectionCount <= 1 {
                add("calendar.newEventFromConversation", "New event from conversation", .actions, "calendar.badge.plus", "B")
            }
            // S and U toggle on their target, as the keys do: each lists its pair's first ID.
            addCommand(.flag)
            addCommand(.markUnread)
            addCommand(.trash)
            addCommand(.spam)
            addCommand(.labelAdd)
            addCommand(.move)
            if context.hasConversation && context.selectionCount <= 1 {
                addCommand(.reply)
                addCommand(.replyAll)
                addCommand(.forward)
                if context.aiAvailable { addCommand(.summary) }
            }
        }

        if context.smartInboxEnabled { add("go_smart_inbox", "Go to Smart Inbox", .goTo, "tray.full", "⌘1") }
        add("go.inbox", "Go to Inbox", .goTo, "tray", "G I")
        add("go.starred", "Go to Starred", .goTo, "star", "G S")
        add("go.drafts", "Go to Drafts", .goTo, "doc.text", "G D")
        add("go.sent", "Go to Sent", .goTo, "paperplane", "G T")
        add("go.done", "Go to Done", .goTo, "checkmark.circle", "G E")
        add("go.reminders", "Go to Reminders", .goTo, "clock", "G H")
        add("go.muted", "Go to Muted", .goTo, "bell.slash", "G M")
        add("go.allInboxes", "Go to All Inboxes", .goTo, "tray.2", "G A")
        add("calendar.goTo", "Go to Calendar", .goTo, "calendar")
        for label in context.labels {
            add("goto.label.\(label.id)", "Go to \(label.title)", .goTo, "tag", keywords: [labelPickerQuery, "label"])
        }
        if context.showsSplits {
            for tab in context.splitTabs {
                add("goto.split.\(tab.id.rawValue)", "Go to \(tab.title)", .goTo, "rectangle.split.3x1", keywords: ["split"])
            }
        }

        add("create_new_draft", "Compose", .mailbox, "square.and.pencil", "C")
        if context.hasWritableCalendar { add("calendar.newEvent", "New event", .mailbox, "calendar.badge.plus") }
        if context.canUndo { add("action.undo", "Undo", .mailbox, "arrow.uturn.backward", "Z") }
        add("action.shortcutList", "Keyboard shortcuts", .mailbox, "keyboard", "?")
        add("refresh_mail", "Refresh mail", .mailbox, "arrow.clockwise", "⌘R", keywords: ["sync", "check", "fetch"])
        if context.showsSplits {
            add("split.new", "New split…", .mailbox, "plus.rectangle.on.rectangle")
            add("split.settings", "Split settings", .mailbox, "gearshape")
        }
        if context.offersGetMeToZero {
            add("split.getMeToZero", "Get me to zero…", .mailbox, "checklist")
        }

        for (index, account) in context.accounts.prefix(9).enumerated() {
            add("account.\(account.scope.rawValue)", "Switch to \(account.name)", .accountsSettings, "person.crop.circle", "⌃\(index + 1)")
        }
        add("account.all", "All accounts", .accountsSettings, "person.2", "⌃0")
        add("add_account", "Add account", .accountsSettings, "person.badge.plus")
        add("open_settings", "Open settings", .accountsSettings, "gearshape", "⌘,")
        add("calendar.settings", "Calendar settings", .accountsSettings, "slider.horizontal.3")

        add("open_approval_queue", ApprovalsCopy.title, .agent, ApprovalsCopy.systemImage)
        add("open_ai_index_status", "AI index status", .agent, "chart.bar")
        if context.aiAvailable { add("ask.newChat", "New Ask chat", .agent, "square.and.pencil", "⇧⌘J") }

        add("search_mail", "Search mail", .search, "magnifyingglass", "/")
        return list
    }

    /// What a command ID runs; nil for an unknown ID.
    static func action(forID id: String) -> CommandAction? {
        if id.hasPrefix("account.") {
            return MailAccountScope(rawValue: String(id.dropFirst("account.".count))).map(CommandAction.account)
        }
        if id == "action.moveToImportant" { return .moveSender(.important) }
        if let split = splitID(id, prefix: "action.moveToSplit."), !split.isBuiltIn {
            return .moveSender(.split(split))
        }
        if let split = splitID(id, prefix: "goto.split.") { return .goToSplit(split) }
        if id.hasPrefix("goto.label."), id.count > "goto.label.".count { return .goToLabel(String(id.dropFirst("goto.label.".count))) }
        if id.hasPrefix("go."), let target = MailGoTarget(rawValue: String(id.dropFirst("go.".count))) {
            return .key(.go(target))
        }
        if let key = MailKeyCommand(command: MailCommandID(rawValue: id)) { return .key(key) }
        switch id {
        case "action.muteSender": return .muteSender
        case "action.unsubscribe": return .unsubscribe
        case "ask.newChat": return .newAskChat
        case "action.undo": return .key(.undo)
        case "action.shortcutList": return .key(.shortcutList)
        case "create_new_draft": return .key(.compose)
        case "go_smart_inbox": return .smartInbox
        case "add_account": return .addAccount
        case "open_settings": return .settings
        case "open_approval_queue": return .approvals
        case "open_ai_index_status": return .aiIndex
        case "search_mail": return .search
        case "refresh_mail": return .refreshMail
        case "split.new": return .newSplit
        case "split.settings": return .splitSettings
        case "split.getMeToZero": return .getMeToZero
        case "calendar.newEvent": return .newEvent
        case "calendar.newEventFromConversation": return .key(.newEventFromConversation)
        case "calendar.goTo": return .goToCalendar
        case "calendar.settings": return .calendarSettings
        default: return nil
        }
    }

    /// The split id after `prefix`; nil without one.
    private static func splitID(_ id: String, prefix: String) -> InboxSplitID? {
        guard id.hasPrefix(prefix), id.count > prefix.count else { return nil }
        return InboxSplitID(String(id.dropFirst(prefix.count)))
    }
}
#endif
