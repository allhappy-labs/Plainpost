import Combine
import Foundation
import SwiftUI

/// The conversations the label palette labels: one, or the Mac's selection. The labels on
/// offer are the first one's account's (a selection is one account's, `MailSelectionPlan`).
struct MessageLabelCommandCenterContext: Equatable, Sendable {
    let messageIDs: [String]
    let sender: String
    let subject: String

    init(messageID: String, sender: String, subject: String) {
        self.init(messageIDs: [messageID], sender: sender, subject: subject)
    }

    init(messageIDs: [String], sender: String, subject: String) {
        self.messageIDs = messageIDs
        self.sender = sender
        self.subject = subject
    }

    /// The conversation whose labels the palette lists.
    var messageID: String { messageIDs.first ?? "" }

    /// "Maria Chen · Plan", or "3 conversations".
    var line: String {
        messageIDs.count > 1 ? "\(messageIDs.count) conversations" : "\(sender) · \(subject)"
    }
}

struct MessageLabelCommand: Equatable, Identifiable, Sendable {
    enum Kind: Equatable, Sendable {
        case add
        case remove
        case ruleOwned(ruleNames: [String])
    }

    let labelID: String
    let labelTitle: String
    let kind: Kind
    let ownershipHelp: String?

    var id: String { labelID }

    var isActionable: Bool {
        if case .ruleOwned = kind {
            false
        } else {
            true
        }
    }

    var title: String {
        switch kind {
        case .add:
            "Add “\(labelTitle)”"
        case .remove:
            "Remove “\(labelTitle)”"
        case .ruleOwned(let ruleNames):
            "Applied by rule: \(ruleNames.joined(separator: ", "))"
        }
    }

    func accessibilitySelectionValue(highlighted: Bool) -> String? {
        guard isActionable else { return nil }
        return highlighted ? "Selected" : "Not selected"
    }
}

struct MessageLabelCommandPresentation: Equatable, Sendable {
    let assigned: [MessageLabelCommand]
    let available: [MessageLabelCommand]
    let effectiveLabelCount: Int

    var actionableCommands: [MessageLabelCommand] {
        (assigned + available).filter(\.isActionable)
    }
}

@MainActor
final class MessageLabelCommandCenterViewModel: ObservableObject {
    @Published private(set) var context: MessageLabelCommandCenterContext?
    @Published var query = ""
    @Published private(set) var selectedLabelID: String?

    var isPresented: Bool { context != nil }
    /// The palette's last label change and the actions that made it: closing leaves its Undo
    /// in the toast stack, as the iPhone's label sheet does.
    private var lastChange: (change: MailLabelChange, labels: MessageLabelActions)?

    func record(_ change: MailLabelChange, labels: MessageLabelActions) {
        lastChange = (change, labels)
    }

    static func labelActionTitle(hasEffectiveLabels: Bool) -> String {
        hasEffectiveLabels ? "Add or remove labels" : "Add a label"
    }

    func open(context: MessageLabelCommandCenterContext) {
        self.context = context
        query = ""
        selectedLabelID = nil
        lastChange = nil
    }

    func close() {
        if let lastChange { MailLabelUndo.offer(lastChange.change, labels: lastChange.labels) }
        lastChange = nil
        context = nil
        query = ""
        selectedLabelID = nil
    }

    /// The palette's commands for `items`. Over several conversations (`onEvery` set) a label
    /// reads assigned when every one has it, as the iPhone's sheet shows it, and Return toggles
    /// it on every one; rule ownership is one conversation's detail and isn't shown.
    func presentation(
        items: [MessageLabelMenuItem], onEvery: ((String) -> Bool)? = nil
    ) -> MessageLabelCommandPresentation {
        let normalizedQuery = query.trimmingCharacters(in: .whitespacesAndNewlines)
        let visibleItems = normalizedQuery.isEmpty
            ? items
            : items.filter {
                $0.title.localizedCaseInsensitiveContains(normalizedQuery)
            }
        let commands = visibleItems.map { item in
            guard let onEvery else { return Self.command(for: item) }
            return MessageLabelCommand(
                labelID: item.id, labelTitle: item.title, kind: onEvery(item.id) ? .remove : .add, ownershipHelp: nil
            )
        }
        return MessageLabelCommandPresentation(
            assigned: commands
                .filter { $0.kind != .add }
                .sorted(by: Self.commandOrdering),
            available: commands
                .filter { $0.kind == .add }
                .sorted(by: Self.commandOrdering),
            effectiveLabelCount: onEvery.map { onEvery in items.filter { onEvery($0.id) }.count }
                ?? items.filter(\.isEffective).count
        )
    }

    func reconcileSelection(in presentation: MessageLabelCommandPresentation) {
        let commands = presentation.actionableCommands
        if let selectedLabelID,
           commands.contains(where: { $0.labelID == selectedLabelID }) {
            return
        }
        selectedLabelID = commands.first?.labelID
    }

    func moveSelection(
        _ direction: MailboxRowMoveDirection,
        in presentation: MessageLabelCommandPresentation
    ) {
        let ids = presentation.actionableCommands.map(\.labelID)
        selectedLabelID = MailboxRowKeyboardNavigation.nextID(
            current: selectedLabelID,
            direction: direction,
            orderedIDs: ids
        )
    }

    private static func command(for item: MessageLabelMenuItem) -> MessageLabelCommand {
        let kind: MessageLabelCommand.Kind
        if item.hasUserOrSmartInboxOwnership {
            kind = .remove
        } else if item.isEffective {
            kind = .ruleOwned(ruleNames: item.ruleOwnershipNames)
        } else {
            kind = .add
        }
        return MessageLabelCommand(
            labelID: item.id,
            labelTitle: item.title,
            kind: kind,
            ownershipHelp: item.ownershipHelp
        )
    }

    private static func commandOrdering(
        _ lhs: MessageLabelCommand,
        _ rhs: MessageLabelCommand
    ) -> Bool {
        let comparison = lhs.labelTitle.localizedCaseInsensitiveCompare(rhs.labelTitle)
        return comparison == .orderedSame
            ? lhs.labelID < rhs.labelID
            : comparison == .orderedAscending
    }
}

enum MailboxCommandSurfaceTransition: Equatable, Sendable {
    case opacityOnly
    case scaleAndOpacity

    static func resolve(reduceMotion: Bool) -> Self {
        reduceMotion ? .opacityOnly : .scaleAndOpacity
    }

    var swiftUITransition: AnyTransition {
        switch self {
        case .opacityOnly:
            .opacity
        case .scaleAndOpacity:
            .scale(scale: 0.98).combined(with: .opacity)
        }
    }
}

@MainActor
final class MailboxCommandSurfaceLifecycle: ObservableObject {
    let globalCommandCenter: CommandCenterViewModel
    let labelCommandCenter: MessageLabelCommandCenterViewModel
    let quickActionFocus: MailboxRowQuickActionFocusCoordinator
    private var sourceMessageID: String?

    init(
        globalCommandCenter: CommandCenterViewModel,
        labelCommandCenter: MessageLabelCommandCenterViewModel,
        quickActionFocus: MailboxRowQuickActionFocusCoordinator
    ) {
        self.globalCommandCenter = globalCommandCenter
        self.labelCommandCenter = labelCommandCenter
        self.quickActionFocus = quickActionFocus
    }

    var isPresented: Bool {
        globalCommandCenter.isPresented || labelCommandCenter.isPresented
    }

    func openLabels(for row: MessageRowModel) {
        openLabels(for: [row])
    }

    /// The palette over `rows`, the Mac's selection: the first one's labels, and focus back to
    /// it on close.
    func openLabels(for rows: [MessageRowModel]) {
        guard let row = rows.first else { return }
        objectWillChange.send()
        globalCommandCenter.close()
        sourceMessageID = row.id
        labelCommandCenter.open(
            context: MessageLabelCommandCenterContext(
                messageIDs: rows.map(\.id),
                sender: row.senderDisplayName ?? row.sender,
                subject: row.subject
            )
        )
    }

    func closeLabels(restoringFocus: Bool) {
        objectWillChange.send()
        let sourceMessageID = sourceMessageID
        labelCommandCenter.close()
        self.sourceMessageID = nil
        if restoringFocus, let sourceMessageID {
            quickActionFocus.requestLabelFocus(for: sourceMessageID)
        }
    }

    func openGlobalCommandCenter(query: String? = nil) {
        objectWillChange.send()
        closeLabels(restoringFocus: false)
        if let query {
            globalCommandCenter.open(query: query)
        } else {
            globalCommandCenter.open()
        }
    }

    func invalidateMailboxSource() {
        guard labelCommandCenter.isPresented || sourceMessageID != nil else {
            return
        }
        closeLabels(restoringFocus: false)
    }

    func invalidateMailboxSource(availableMessageIDs: Set<String>) {
        guard let sourceMessageID,
              !availableMessageIDs.contains(sourceMessageID)
        else {
            return
        }
        closeLabels(restoringFocus: false)
    }
}
