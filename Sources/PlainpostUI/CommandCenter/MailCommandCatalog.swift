import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// A mail command's stable ID, the same on every surface that offers it (agent-actions design 3.4, slice 9): the
/// contract action ID (mail-actions-v1, `mail.archive`) for a change the core performs, the design's ID for one that
/// isn't in the contract yet (`mail.snooze`, `mail.mute`: slice 11; `mail.erase`: D8 keeps it provider first), and
/// `ui.*` for one the shell runs (a reply opens Compose).
struct MailCommandID: RawRepresentable, Hashable, Sendable, ExpressibleByStringLiteral, CustomStringConvertible {
    let rawValue: String
    init(rawValue: String) { self.rawValue = rawValue }
    init(stringLiteral value: String) { rawValue = value }
    var description: String { rawValue }
}

extension MailCommandID {
    static let markRead: MailCommandID = "mail.mark_read"
    static let markUnread: MailCommandID = "mail.mark_unread"
    static let flag: MailCommandID = "mail.flag"
    static let unflag: MailCommandID = "mail.unflag"
    static let archive: MailCommandID = "mail.archive"
    static let unarchive: MailCommandID = "mail.unarchive"
    static let move: MailCommandID = "mail.move"
    static let trash: MailCommandID = "mail.trash"
    static let spam: MailCommandID = "mail.spam"
    static let notSpam: MailCommandID = "mail.not_spam"
    static let labelAdd: MailCommandID = "mail.label_add"
    static let labelRemove: MailCommandID = "mail.label_remove"
    // Named by the design, not in the contract yet: the shell runs them.
    static let snooze: MailCommandID = "mail.snooze"
    static let mute: MailCommandID = "mail.mute"
    static let unmute: MailCommandID = "mail.unmute"
    static let erase: MailCommandID = "mail.erase"
    static let summary: MailCommandID = "read.summary"
    // The shell's.
    static let reply: MailCommandID = "ui.compose_reply"
    static let replyAll: MailCommandID = "ui.compose_reply_all"
    static let forward: MailCommandID = "ui.compose_forward"
}

/// A key on the Mac that runs a command, as the keymap reads it and the keycaps show it.
enum MailCommandKey: Equatable, Sendable {
    /// A letter, with or without Shift.
    case letter(Character, shift: Bool = false)
    /// A character typed with or without Shift on any layout (#, !).
    case symbol(Character)
    /// A key the keymap reads by itself (↩: Reply all in the reader).
    case special(String)

    var display: String {
        switch self {
        case let .letter(character, shift): (shift ? "⇧" : "") + String(character).uppercased()
        case let .symbol(character): String(character)
        case let .special(text): text
        }
    }
}

/// One command of the catalogue: its words and glyph on each surface, its Mac key, and the contract entry when the
/// core performs it.
struct MailCommand: Equatable, Sendable {
    let id: MailCommandID
    /// Its name on a swipe, the bar and the iPhone's Command, as it resolved ("Mark Unread", "Not done").
    let title: String
    /// Its name in Customize Actions, where it stands for its pair ("Move" for Move to…). Defaults to `title`.
    let shortTitle: String
    /// Its name in ⌘K, in sentence case ("Mark done").
    let commandTitle: String
    /// Its name in a message's menu ("Mark as Spam"). Defaults to `title`.
    let menuTitle: String
    let systemImage: String
    /// ⌘K's outline glyph where it differs ("checkmark.circle"). Defaults to `systemImage`.
    let commandImage: String
    /// A message menu's glyph where it differs. Defaults to `systemImage`.
    let menuImage: String
    let key: MailCommandKey?
    let isDestructive: Bool

    init(
        _ id: MailCommandID, _ title: String, image: String, key: MailCommandKey? = nil, shortTitle: String? = nil,
        command: String? = nil, menu: String? = nil, commandImage: String? = nil, menuImage: String? = nil,
        destructive: Bool = false
    ) {
        self.id = id
        self.title = title
        self.shortTitle = shortTitle ?? title
        self.commandTitle = command ?? title
        self.menuTitle = menu ?? title
        self.systemImage = image
        self.commandImage = commandImage ?? image
        self.menuImage = menuImage ?? image
        self.key = key
        self.isDestructive = destructive
    }

    /// The contract entry the core performs this by (mail-actions-v1's generated catalogue); nil for a command the
    /// shell runs.
    var contract: MailActionsV1.ActionCatalogEntry? { MailCommandCatalog.contract[id] }
}

/// The mail commands every surface offers, keyed by their contract ID (agent-actions slice 9): ⌘K and the iPhone's
/// Command list them, the Mac's keymap maps its keys to them, and the swipes, the conversation bar, the selection bar
/// and the message menu resolve to them. Each change the core performs is one entry of mail-actions-v1's catalogue;
/// a toggle (Star, Mark Read, Done) names its pair's first ID where it lists one command for both.
enum MailCommandCatalog {
    static let commands: [MailCommand] = [
        MailCommand(.archive, "Done", image: "checkmark", key: .letter("e"), command: "Mark done", commandImage: "checkmark.circle"),
        MailCommand(.unarchive, MailTriageAction.notDoneTitle, image: "tray.and.arrow.down", key: .letter("e", shift: true),
                    command: "Mark not done", commandImage: "arrow.uturn.backward.circle"),
        MailCommand(.snooze, "Remind Me", image: "clock", key: .letter("h"), command: "Remind me…", menu: "Remind Me…"),
        MailCommand(.flag, "Star", image: "star", key: .letter("s")),
        MailCommand(.unflag, "Unstar", image: "star.slash", key: .letter("s")),
        MailCommand(.markUnread, "Mark Unread", image: "envelope.badge", key: .letter("u"), command: "Mark read or unread",
                    commandImage: "envelope.open"),
        MailCommand(.markRead, "Mark Read", image: "envelope.open", key: .letter("u")),
        MailCommand(.trash, "Trash", image: "trash", key: .symbol("#"), command: "Move to Trash", destructive: true),
        MailCommand(.erase, "Delete Permanently", image: "trash", destructive: true),
        MailCommand(.spam, "Spam", image: "xmark.bin", key: .symbol("!"), command: "Mark as spam", menu: "Mark as Spam"),
        MailCommand(.notSpam, "Not Spam", image: "xmark.bin", key: .symbol("!"), command: "Not spam", menuImage: "tray.and.arrow.up"),
        MailCommand(.labelAdd, "Label", image: "tag", key: .letter("l")),
        MailCommand(.labelRemove, "Remove Label", image: "tag.slash"),
        MailCommand(.move, "Move to…", image: "folder", key: .letter("v"), shortTitle: "Move", command: "Move to folder"),
        MailCommand(.mute, "Mute", image: "bell.slash", key: .letter("m", shift: true)),
        MailCommand(.unmute, "Unmute", image: "bell", key: .letter("m", shift: true)),
        MailCommand(.reply, "Reply", image: "arrowshape.turn.up.left", key: .letter("r")),
        MailCommand(.replyAll, "Reply All", image: "arrowshape.turn.up.left.2", key: .special("↩"), command: "Reply all"),
        MailCommand(.forward, "Forward", image: "arrowshape.turn.up.right", key: .letter("f")),
        MailCommand(.summary, "Summary", image: "sparkles", key: .letter("i")),
    ]

    /// IDs the catalogue names ahead of the contract: their slice adds the contract entry (snooze, mute: 11; a
    /// summary read: ReadAction's first read), or D8 keeps them provider first (erase).
    static let pendingContractIDs: Set<MailCommandID> = [.snooze, .mute, .unmute, .erase, .summary]

    private static let byID: [MailCommandID: MailCommand] = Dictionary(uniqueKeysWithValues: commands.map { ($0.id, $0) })

    fileprivate static let contract: [MailCommandID: MailActionsV1.ActionCatalogEntry] = Dictionary(
        uniqueKeysWithValues: MailActionsV1.catalog.map { (MailCommandID(rawValue: $0.id), $0) }
    )

    /// The command with this ID. Every ID a surface uses is in the catalogue (`MailCommandCatalogTests`).
    static subscript(_ id: MailCommandID) -> MailCommand {
        guard let command = byID[id] else { preconditionFailure("\(id) is not in MailCommandCatalog") }
        return command
    }

    static func command(_ id: MailCommandID) -> MailCommand? { byID[id] }
}

extension InboxMailAction {
    /// The catalogue command this mail action is (`mail.trash` for a delete; `mail.erase` for a permanent one).
    var command: MailCommandID {
        switch self {
        case .markRead: .markRead
        case .markUnread: .markUnread
        case .archive: .archive
        case .delete: .trash
        case .deletePermanently: .erase
        case .flag: .flag
        case .unflag: .unflag
        case .move: .move
        case .markAsJunk: .spam
        case .markNotJunk: .notSpam
        }
    }
}
