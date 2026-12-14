import Foundation
import PlainpostCore

/// What the selection bar (`MailSelectionBar`, one view on both apps; on the Mac each action
/// has its key) can do. `MailSelectionPlan` says which apply.
enum MailSelectionAction: String, CaseIterable, Identifiable, Sendable {
    case done, notDone, remindMe, star, label, move, trash
    var id: String { rawValue }

    /// The catalogue command it runs (`MailCommandCatalog`); Star is its pair's first, Unstar when every row is starred.
    var command: MailCommandID {
        switch self {
        case .done: .archive
        case .notDone: .unarchive
        case .remindMe: .snooze
        case .star: .flag
        case .label: .labelAdd
        case .move: .move
        case .trash: .trash
        }
    }

    var title: String {
        #if os(macOS)
        // The Mac's bar is one line of titles and keys.
        if self == .remindMe { return "Remind" }
        #endif
        return MailCommandCatalog[command].shortTitle
    }

    var systemImage: String {
        #if os(macOS)
        // The Mac's bar draws ⌘K's outline Done.
        if self == .done { return MailCommandCatalog[command].commandImage }
        #endif
        return MailCommandCatalog[command].systemImage
    }

    /// The action's key on the Mac (`MailKeyCommand`), shown in its keycap.
    var keys: String { MailCommandCatalog[command].key?.display ?? "" }
}

/// What the selection bar does with the chosen rows, each row resolved as its own swipe would be
/// (`MailTriageAction.resolve`). Bulk actions never ask, so nothing here erases mail for good.
struct MailSelectionPlan: Sendable {
    struct Row: Equatable, Sendable {
        let id: String
        let accountID: AccountID?
        let context: MailActionContext
    }

    /// The list's own folder role: Done and archive folders offer Not done, Trash offers no Trash.
    let listRole: MailboxFolder.Role?
    let rows: [Row]

    /// Rows Done applies to: those not already Done.
    var doneIDs: [String] {
        rows.filter { $0.context.folderRole != .archive }.map(\.id)
    }

    /// Rows Not done brings back to their Inbox: the rows of a Done or archive list this device
    /// can change, each resolved as its swipe would be.
    var notDoneIDs: [String] {
        guard listRole == .archive else { return [] }
        return rows.filter { MailTriageAction.done.resolve(in: $0.context) != nil }.map(\.id)
    }

    /// Trash, one batch per resolved action, in list order. A row whose Trash would erase it (it's
    /// in Trash already) or isn't offered drops out.
    var trashBatches: [(action: InboxMailAction, ids: [String])] {
        guard listRole != .trash else { return [] }
        var batches: [(action: InboxMailAction, ids: [String])] = []
        for row in rows {
            guard let mail = MailTriageAction.trash.resolve(in: row.context)?.mail, mail != .deletePermanently else { continue }
            if let index = batches.firstIndex(where: { $0.action == mail }) {
                batches[index].ids.append(row.id)
            } else {
                batches.append((mail, [row.id]))
            }
        }
        return batches
    }

    /// Every chosen conversation is starred, so Star takes the stars off (Unstar).
    var allStarred: Bool { !rows.isEmpty && rows.allSatisfy(\.context.isFlagged) }

    /// An action's title on both apps' bars: Star reads Unstar when it takes the stars off.
    func title(for action: MailSelectionAction) -> String {
        action == .star && allStarred ? MailCommandCatalog[.unflag].title : action.title
    }

    func systemImage(for action: MailSelectionAction) -> String {
        action == .star && allStarred ? MailCommandCatalog[.unflag].systemImage : action.systemImage
    }

    /// The command `action` runs on the chosen rows: Unstar when every one is starred.
    func command(for action: MailSelectionAction) -> MailCommandID {
        action == .star && allStarred ? .unflag : action.command
    }

    /// What Star does to the chosen conversations: unflag when all are starred, else flag.
    var starAction: InboxMailAction { allStarred ? .unflag : .flag }

    /// The bar's buttons, on both apps. Labels and folders are per account, so Label and Move
    /// need one account.
    var actions: [MailSelectionAction] {
        let oneAccount = Set(rows.map(\.accountID)).count <= 1
        return MailSelectionAction.allCases.filter { action in
            switch action {
            // With nothing chosen the buttons stay where they are, disabled by the bar.
            case .done: listRole != .archive && (rows.isEmpty || !doneIDs.isEmpty)
            case .notDone: listRole == .archive
            case .remindMe, .star: true
            case .label, .move: oneAccount
            case .trash: listRole != .trash && (rows.isEmpty || !trashBatches.isEmpty)
            }
        }
    }
}

/// One thing a selection-bar action does to the chosen rows.
enum MailSelectionStep: Equatable {
    /// One batch with its toast and Undo. Not done names the Inbox its rows go back to.
    case batch(InboxMailAction, ids: [String], folderName: String? = nil, isNotDone: Bool = false)
    case remindMe([String])
    /// Opens the label sheet or palette over these conversations, every one of them.
    case label([String])
    /// Opens the folder picker over these conversations.
    case move([String])
}

extension MailSelectionPlan {
    /// What `action` does to the chosen rows, on both apps' bars and the Mac's keys: each row
    /// resolved as its own swipe would be. Not done takes each account's rows back to that
    /// account's Inbox (`inboxPath`), one batch per account in list order.
    func steps(for action: MailSelectionAction, inboxPath: (AccountID) -> String) -> [MailSelectionStep] {
        let ids = rows.map(\.id)
        guard !ids.isEmpty else { return [] }
        switch action {
        case .done:
            let done = doneIDs
            return done.isEmpty ? [] : [.batch(.archive, ids: done)]
        case .notDone:
            let notDone = Set(notDoneIDs)
            var accounts: [AccountID] = []
            var byAccount: [AccountID: [String]] = [:]
            for row in rows where notDone.contains(row.id) {
                guard let account = row.accountID else { continue }
                if byAccount[account] == nil { accounts.append(account) }
                byAccount[account, default: []].append(row.id)
            }
            return accounts.map { account in
                .batch(.move(to: inboxPath(account)), ids: byAccount[account] ?? [], folderName: "Inbox", isNotDone: true)
            }
        case .remindMe: return [.remindMe(ids)]
        case .star: return [.batch(starAction, ids: ids)]
        case .label: return [.label(ids)]
        case .move: return [.move(ids)]
        case .trash: return trashBatches.map { .batch($0.action, ids: $0.ids) }
        }
    }
}

/// Runs a selection-bar action, the same on both apps: the plan's steps
/// (`MailSelectionPlan.steps(for:inboxPath:)`) through the shell's own hooks, which add only
/// what differs per shell (the Mac's focus moving on, the iPhone's sheets).
@MainActor
struct MailSelectionExecutor {
    /// One batch: the action, its rows, the folder a move names, and whether it's a Not done.
    var batch: (_ action: InboxMailAction, _ ids: [String], _ folderName: String?, _ isNotDone: Bool) -> Void
    var remindMe: ([String]) -> Void
    var label: ([String]) -> Void
    var move: ([String]) -> Void
    /// An account's Inbox path, where Not done takes its rows back.
    var inboxPath: (AccountID) -> String

    func perform(_ action: MailSelectionAction, on plan: MailSelectionPlan) {
        for step in plan.steps(for: action, inboxPath: inboxPath) {
            switch step {
            case let .batch(mail, ids, folderName, isNotDone): batch(mail, ids, folderName, isNotDone)
            case let .remindMe(ids): remindMe(ids)
            case let .label(ids): label(ids)
            case let .move(ids): move(ids)
            }
        }
    }
}

/// A label tap over several conversations.
enum MailLabelBatch {
    /// Taps wait until every chosen conversation's labels have loaded, so what a tap changes (and
    /// what Undo puts back) is known for each.
    static func isReady(_ contents: [MessageLabelMenuContent]) -> Bool {
        contents.allSatisfy { content in
            switch content {
            case .empty, .items: true
            case .loading, .loadFailed: false
            }
        }
    }

    /// Whether a tap over `messageIDs` must wait: some conversation's labels haven't loaded,
    /// or one is mid-change. Both apps' label pickers (the Mac palette, the iPhone sheet).
    @MainActor
    static func isBusy(_ labels: MessageLabelActions, messageIDs: [String]) -> Bool {
        !isReady(messageIDs.map(labels.menuContent(for:))) || messageIDs.contains(where: labels.isPending(messageID:))
    }

    /// Whether every one of `messageIDs` has the label: how both pickers read a label as on
    /// over several conversations.
    @MainActor
    static func isOnEvery(_ labelID: String, _ labels: MessageLabelActions, messageIDs: [String]) -> Bool {
        messageIDs.allSatisfy { labels.isEffectivelySelected(labelID, on: $0) }
    }
}
