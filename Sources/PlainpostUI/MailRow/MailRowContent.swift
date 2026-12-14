import SwiftUI

/// What a mail list row shows, from whatever the list holds: a conversation, a saved draft, a
/// scheduled send, a reminder, an agent's request. The iPhone draws it with `MobileMailRow`, the
/// Mac with `MailContentRow`; the special lists map their items here (`MailRowContent+Lists`).
struct MailRowContent: Equatable {
    /// A word before the subject in the accent colour (or its own): "Draft", "Not Sent".
    struct Marker: Equatable {
        var title: String
        var tint: Color = PlainpostTokens.Palette.accent
        var identifier: String
    }

    /// A line under the subject that says why the row is here, in place of the preview:
    /// a send that failed, a copy the Node hasn't confirmed.
    struct Note: Equatable {
        var text: String
        var systemImage: String
        var tint: Color = .secondary
        var identifier: String?
    }

    /// The bold first line: a sender, or recipients.
    var title: String
    /// The thread's message count; shown past one.
    var count: Int = 1
    var date: String
    var isUnread = false
    var isFlagged = false
    /// When the row's reminder came back (`MailRowReminder.label`), for its quiet bell mark
    /// (`ReminderRowMark`); nil for none.
    var reminder: String?
    var marker: Marker?
    var subject: String
    var preview: String
    var note: Note?
    var labelTitles: [String] = []
    var isWaitingForNode = false
    /// The item's account where several are set up; VoiceOver names it (rows show no account, as the inbox).
    var accountLabel: String?
    /// Small symbols before the date (an approval's lock and paperclip), each read out by its label.
    var icons: [Icon] = []
    /// What VoiceOver adds for a conversation beyond what the row draws: its Smart Inbox
    /// category and signals ("High priority").
    var categoryLabel: String?
    var signalLabels: [String] = []

    struct Icon: Equatable {
        var systemImage: String
        var label: String
    }
}

