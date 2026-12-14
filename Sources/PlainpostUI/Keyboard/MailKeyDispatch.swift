import Foundation
import PlainpostCore

/// N and P in the reader: a request to step to the next or previous message of the open
/// conversation. `serial` makes each press a change, so the same direction twice steps twice.
struct ReaderMessageStep: Equatable, Sendable {
    var forward: Bool
    var serial: Int

    /// The message a step from `current` lands on, nil at either end. Without a known message
    /// the steps start from the newest, which the reader opens on.
    static func target(forward: Bool, from current: String?, in messageIDs: [String]) -> String? {
        guard let index = current.flatMap(messageIDs.firstIndex(of:)) ?? messageIDs.indices.last else { return nil }
        let target = forward ? index + 1 : index - 1
        return messageIDs.indices.contains(target) ? messageIDs[target] : nil
    }
}

/// What a single key asks of the mail list: scroll the row it selected into view, or open it
/// (↩). `serial` makes each press a change.
struct MailboxListKeyRequest: Equatable, Sendable {
    var messageID: String
    var opens: Bool
    var serial: Int
}

#if os(macOS)
/// R or F pressed on a list row: the reply or forward to start once the conversation opens.
struct PendingKeyCompose: Equatable {
    /// How long the reply waits for the conversation's thread; a load that fails or lands
    /// later never starts it.
    static let timeout: TimeInterval = 5

    let command: MailKeyCommand
    let messageID: String
    let startedAt: Date
    /// The reader has shown the conversation since.
    private(set) var sawReader = false

    enum Step: Equatable { case wait, compose, drop }

    init(command: MailKeyCommand, messageID: String, startedAt: Date) {
        self.command = command
        self.messageID = messageID
        self.startedAt = startedAt
    }

    /// What to do now: compose once the reader shows the conversation with its thread; wait
    /// while it opens; drop it on the list after the reader, in another conversation, or once
    /// it has waited too long.
    mutating func step(openMessageID: String?, selectedMessageID: String?, threadHasMessage: Bool, now: Date) -> Step {
        guard now.timeIntervalSince(startedAt) <= Self.timeout else { return .drop }
        if let openMessageID {
            guard openMessageID == messageID else { return .drop }
            sawReader = true
            return threadHasMessage ? .compose : .wait
        }
        return !sawReader && selectedMessageID == messageID ? .wait : .drop
    }
}

/// Where the navigation and go-to keys lead, apart from the views that follow them.
enum MailKeyDispatch {
    /// Whether a key opens the Auto Draft shown for its conversation, prefilled: R and ↩ (Reply
    /// All in the reader) do. F forwards as ever.
    static func opensAutoDraft(_ command: MailKeyCommand, messageID: String?, lastMessageID: String?, cardShown: Bool) -> Bool {
        guard cardShown, messageID == lastMessageID else { return false }
        return command == .reply || command == .replyAll
    }

    /// The drawer item a go-to key opens under `scope`: G I the scope's inbox, as the drawer
    /// lists it (Smart Inbox or All Inboxes, else the account's Inbox), G E its Done, G M its Muted. Nil when
    /// the scope has no such mailbox (an account without an archive folder has no Done).
    static func drawerItem(for target: MailGoTarget, scope: MailAccountScope, sections: [MailDrawerSection]) -> MailDrawerItem? {
        let mailboxes = sections.first { $0.id == "mailboxes" }?.rows.map(\.item) ?? []
        switch target {
        case .inbox:
            return MailDrawerModel.inbox(in: sections)
        case .allInboxes:
            // Every account's: an account scope widens to All accounts when it opens.
            return .destination(.allInboxes)
        case .reminders:
            return .destination(.reminders)
        case .labelPicker:
            // ⌘K, on "Go to label" (`CommandRegistry`): no one drawer row.
            return nil
        case .starred:
            return mailboxes.first { if case .starred = $0 { true } else { false } }
        case .done:
            return mailboxes.first { if case .done = $0 { true } else { false } }
        case .muted:
            return mailboxes.first { if case .muted = $0 { true } else { false } }
        case .drafts:
            return mailboxes.first { item in matches(item, destination: .drafts, role: .drafts) }
        case .sent:
            return mailboxes.first { item in matches(item, destination: .sent, role: .sent) }
        }
    }

    /// ⌘K › Go to <split>: the drawer item G I opens under `scope`, and the tab to show
    /// there; Important when `id` is no longer a tab.
    static func splitTarget(
        _ id: InboxSplitID, tabs: [InboxSplitID], scope: MailAccountScope, sections: [MailDrawerSection]
    ) -> (item: MailDrawerItem?, split: InboxSplitID) {
        (drawerItem(for: .inbox, scope: scope, sections: sections), tabs.contains(id) ? id : .important)
    }

    /// The conversation a key acts on: the open one in the reader; in the list the focused
    /// row, while it is listed.
    static func keyMessageID(
        focus: MailKeyFocus, route: MailboxWorkspaceRoute, selectedMessageID: String?, orderedIDs: [String]
    ) -> String? {
        switch focus {
        case .reader:
            if case let .reader(messageID, _) = route { return messageID }
            return nil
        case .list:
            return selectedMessageID.flatMap { orderedIDs.contains($0) ? $0 : nil }
        case .none, .utility, .specialList, .calendar:
            return nil
        }
    }

    /// J/K's and ⌘↑/⌘↓'s row: in the list they move the selection, in the reader they open it.
    /// J and K stop at either end (nil); without a current row on the list they start at the
    /// first. ⌘↑/⌘↓ go to the first or last row, nil when already there.
    /// The one conversation a key for one conversation acts on: the list's selection when it has
    /// exactly one, else its focused row while listed, or the open conversation. Nil for several.
    static func singleConversation(
        focus: MailKeyFocus, selection: [String], selectedMessageID: String?, orderedIDs: [String], keyMessageID: String?
    ) -> String? {
        var ids: [String] = []
        if focus == .list {
            ids = selection
            if ids.isEmpty, let selectedMessageID, orderedIDs.contains(selectedMessageID) { ids = [selectedMessageID] }
        }
        let target = ids.isEmpty ? keyMessageID.map { [$0] } ?? [] : ids
        return target.count == 1 ? target[0] : nil
    }

    static func adjacent(_ command: MailKeyCommand, current: String?, orderedIDs: [String]) -> String? {
        let target: String?
        switch command {
        case .next, .previous:
            guard let index = current.flatMap(orderedIDs.firstIndex(of:)) else { return orderedIDs.first }
            let next = command == .next ? index + 1 : index - 1
            target = orderedIDs.indices.contains(next) ? orderedIDs[next] : nil
        case .top: target = orderedIDs.first
        case .bottom: target = orderedIDs.last
        default: return nil
        }
        return target == current ? nil : target
    }

    private static func matches(_ item: MailDrawerItem, destination: PlainpostDestination, role: MailboxFolder.Role) -> Bool {
        switch item {
        case .destination(let found): found == destination
        case .folder(let folder): folder.role == role
        default: false
        }
    }
}
#endif
