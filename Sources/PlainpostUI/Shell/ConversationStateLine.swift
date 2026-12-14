import PlainpostCore
import SwiftUI

/// What an open conversation is, as chips under its subject on both apps: when its reminder
/// comes back, Done or the folder it's filed in (never the Inbox, which is the usual place),
/// its labels and Muted. The bar holds what can be done; this line says what is.
struct ConversationStateFacts: Equatable, Sendable {
    struct Folder: Equatable, Sendable {
        let name: String
        let role: MailboxFolder.Role
    }

    /// "Tomorrow, 9:00": when the reminder brings it back; nil without one.
    var reminderText: String?
    var isDone = false
    /// Where it's filed when that isn't the Inbox or Done.
    var folder: Folder?
    var labels: [String] = []
    var isMuted = false
}

/// One chip of the state line.
enum ConversationStateChip: Equatable, Identifiable, Sendable {
    case reminder(String)
    case done
    case folder(ConversationStateFacts.Folder)
    case label(String)
    /// Labels past `maximumLabels`: "+2".
    case moreLabels(Int)
    case muted

    /// Past three labels the rest are counted ("+2"); the header has room for one more than a row.
    static let maximumLabels = 3

    static func chips(_ facts: ConversationStateFacts) -> [ConversationStateChip] {
        var chips: [ConversationStateChip] = []
        if let reminder = facts.reminderText { chips.append(.reminder(reminder)) }
        if facts.isDone {
            chips.append(.done)
        } else if let folder = facts.folder, folder.role != .inbox, folder.role != .archive {
            chips.append(.folder(folder))
        }
        chips += facts.labels.prefix(maximumLabels).map(ConversationStateChip.label)
        if facts.labels.count > maximumLabels { chips.append(.moreLabels(facts.labels.count - maximumLabels)) }
        if facts.isMuted { chips.append(.muted) }
        return chips
    }

    var id: String {
        switch self {
        case .reminder: "reminder"
        case .done: "done"
        case .folder: "folder"
        case .label(let title): "label.\(title)"
        case .moreLabels: "labels.more"
        case .muted: "muted"
        }
    }

    var text: String {
        switch self {
        case .reminder(let when): when
        case .done: "Done"
        case .folder(let folder): folder.name
        case .label(let title): MailRowLabelChips.chipTitle(title)
        case .moreLabels(let count): "+\(count)"
        case .muted: "Muted"
        }
    }

    var systemImage: String? {
        switch self {
        case .reminder: "clock"
        case .done: "checkmark"
        case .folder(let folder): MailboxFolder.systemImage(for: folder.role)
        case .label, .moreLabels: nil
        case .muted: "bell.slash"
        }
    }

    /// What VoiceOver reads, and the Mac's tooltip says on top of what a click does.
    var accessibilityLabel: String {
        switch self {
        case .reminder(let when): "Reminder, comes back \(when)"
        case .done: "Done"
        case .folder(let folder): "In \(folder.name)"
        case .label(let title): "Label \(title)"
        case .moreLabels(let count): "\(count) more \(count == 1 ? "label" : "labels")"
        case .muted: "Muted"
        }
    }

    /// The ✕ undoes the state itself: the reminder goes, the conversation is unmuted.
    var isRemovable: Bool {
        switch self {
        case .reminder, .muted: true
        case .done, .folder, .label, .moreLabels: false
        }
    }

    /// What clicking (tapping) the chip does, as its tooltip and VoiceOver hint say it.
    var hint: String {
        switch self {
        case .reminder: "Change when it comes back"
        case .done, .folder: "Move to another folder"
        case .label, .moreLabels: "Change labels"
        case .muted: "Unmute"
        }
    }
}

/// What the chips do, which each app's shell supplies: the iPhone's sheets, the Mac's palettes.
struct ConversationStateActions {
    var changeReminder: () -> Void = {}
    var removeReminder: () -> Void = {}
    var move: () -> Void = {}
    var labels: () -> Void = {}
    var unmute: () -> Void = {}

    @MainActor
    func open(_ chip: ConversationStateChip) {
        switch chip {
        case .reminder: changeReminder()
        case .done, .folder: move()
        case .label, .moreLabels: labels()
        case .muted: unmute()
        }
    }

    @MainActor
    func remove(_ chip: ConversationStateChip) {
        switch chip {
        case .reminder: removeReminder()
        case .muted: unmute()
        case .done, .folder, .label, .moreLabels: break
        }
    }
}

extension MailSession {
    /// The open conversation's state, but its reminder (which `SnoozedMailModel` has):
    /// Done from where its copies are, else the folder it's filed in, its labels (the list
    /// row's, which combine the thread's; else the message's own) and its thread mute.
    func conversationStateFacts(messageID: String, shownIn: String?, labelTitles: [String]?) -> ConversationStateFacts {
        var facts = ConversationStateFacts()
        facts.isDone = NotDone.isDone(copyRoles: copyRoles(ofMessage: messageID, shownIn: shownIn))
        if let account = menuAccount(forMessageID: messageID)?.id,
           let path = menuMailboxPath(of: messageID, shownIn: shownIn) {
            let folder = directory.sections.first { $0.id == account }?.folders.first {
                $0.path.caseInsensitiveCompare(path) == .orderedSame
            }
            let role = folder?.role ?? directory.role(ofPath: path, forAccount: account) ?? .other
            facts.folder = .init(name: folder?.name ?? MailboxDisplayName.name(for: path), role: role)
        }
        facts.labels = labelTitles ?? MessageRowModel.shownLabels(messageSummary(messageID)?.labels ?? [])
        facts.isMuted = threadMuteRule(forMessageID: messageID) != nil
        return facts
    }

    /// When the open conversation's reminder brings it back ("Tomorrow, 9:00"); nil without one.
    func conversationReminderText(messageID: String, in reminders: SnoozedMailModel) -> String? {
        guard let account = menuAccount(forMessageID: messageID)?.id,
              let row = reminders.liveReminder(forMessageID: MessageID(messageID), accountID: account)
                ?? nodeMessageID(MessageID(messageID)).flatMap({ reminders.liveReminder(forMessageID: $0, accountID: account) })
        else { return nil }
        return reminders.reminderTimeText(row)
    }

    /// The open conversation's live reminder, for the chip's ✕.
    func conversationReminder(messageID: String, in reminders: SnoozedMailModel) -> SnoozedRow? {
        guard let account = menuAccount(forMessageID: messageID)?.id else { return nil }
        return reminders.liveReminder(forMessageID: MessageID(messageID), accountID: account)
            ?? nodeMessageID(MessageID(messageID)).flatMap { reminders.liveReminder(forMessageID: $0, accountID: account) }
    }
}

/// The state line, read from the session and redrawn as mutes, folders and reminders change.
/// Nothing at all while the conversation has no state to show.
struct ConversationStateLine: View {
    let session: MailSession
    let messageID: String
    let shownIn: String?
    /// The list row's labels; nil reads the message's own.
    let labelTitles: [String]?
    let actions: ConversationStateActions
    @ObservedObject private var mute: MuteController
    @ObservedObject private var directory: MailboxDirectoryModel

    init(session: MailSession, messageID: String, shownIn: String?, labelTitles: [String]?, actions: ConversationStateActions) {
        self.session = session
        self.messageID = messageID
        self.shownIn = shownIn
        self.labelTitles = labelTitles
        self.actions = actions
        _mute = ObservedObject(wrappedValue: session.mute)
        _directory = ObservedObject(wrappedValue: session.directory)
    }

    var body: some View {
        let facts = session.conversationStateFacts(messageID: messageID, shownIn: shownIn, labelTitles: labelTitles)
        if let reminders = session.snoozedMail {
            WithReminder(session: session, messageID: messageID, reminders: reminders, facts: facts, actions: actions)
        } else {
            ConversationStateChips(chips: ConversationStateChip.chips(facts), actions: actions)
        }
    }

    /// The reminder's chip follows the reminders' listing.
    private struct WithReminder: View {
        let session: MailSession
        let messageID: String
        @ObservedObject var reminders: SnoozedMailModel
        let facts: ConversationStateFacts
        let actions: ConversationStateActions

        var body: some View {
            var facts = facts
            facts.reminderText = session.conversationReminderText(messageID: messageID, in: reminders)
            return ConversationStateChips(chips: ConversationStateChip.chips(facts), actions: actions)
        }
    }
}

/// The chips, wrapping onto a second line when they don't fit.
struct ConversationStateChips: View {
    static let accessibilityIdentifier = "conversation.state"
    let chips: [ConversationStateChip]
    let actions: ConversationStateActions

    var body: some View {
        if !chips.isEmpty {
            FlowLayout(spacing: PlainpostTokens.Spacing.xs, lineSpacing: PlainpostTokens.Spacing.xs, stretchesLast: false) {
                ForEach(chips) { chip in ChipControl(chip: chip, actions: actions) }
            }
            .accessibilityElement(children: .contain)
            .accessibilityIdentifier(Self.accessibilityIdentifier)
        }
    }

    private struct ChipControl: View {
        let chip: ConversationStateChip
        let actions: ConversationStateActions
        @State private var isHovered = false

        var body: some View {
            PlainpostChip(
                text: chip.text,
                style: chip.isRemovable ? .removable : .tag,
                dot: chip.dotTint,
                systemImage: chip.systemImage,
                onRemove: chip.isRemovable ? { actions.remove(chip) } : nil
            )
            .opacity(isHovered ? 0.8 : 1)
            #if os(iOS)
            // The chip stays small; the touch reaches the iPhone's 44 pt.
            .padding(.vertical, Self.touchReach)
            #endif
            .contentShape(Rectangle())
            .onTapGesture { actions.open(chip) }
            .onHover { isHovered = $0 }
            .help("\(chip.accessibilityLabel). \(chip.hint)")
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(chip.accessibilityLabel)
            .accessibilityHint(chip.hint)
            .accessibilityAddTraits(.isButton)
            .accessibilityAction { actions.open(chip) }
            .accessibilityActions {
                if chip.isRemovable {
                    Button(chip == .muted ? "Unmute" : "Remove Reminder") { actions.remove(chip) }
                }
            }
            .accessibilityIdentifier("\(ConversationStateChips.accessibilityIdentifier).\(chip.id)")
            #if os(iOS)
            // The reach goes back to the layout: the line is as tall as the chip, not 44 pt.
            .padding(.vertical, -Self.touchReach)
            #endif
        }

        /// How far the touch reaches above and below the chip: a caption2 chip (about 17 pt)
        /// plus twice this is the iPhone's 44 pt target.
        static let touchReach: CGFloat = 14
    }
}

extension ConversationStateChip {
    /// A label's hue, as the list's chips show it.
    var dotTint: Color? {
        if case .label(let title) = self { return MailLabelTint.color(for: title) }
        return nil
    }
}
