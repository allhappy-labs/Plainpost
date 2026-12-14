import Parley
import PlainpostAgent

/// What Ask Mail's empty chat says, and offers, for the screen it sits beside: the question
/// above the suggestions, the composer's placeholder and the starter suggestions. One mapping
/// for the Mac's panel and the iPhone's sheet, so both say the same thing on the same screen.
enum AskMailScreen: Equatable, Sendable {
    /// A mail list (Smart Inbox, a folder, a label): mailbox-level questions.
    case list
    /// An open conversation: its chip shows in the composer and the questions are about it.
    case conversation
    /// The calendar: questions about the week. No conversation chip, even if one is selected
    /// in the mail behind it.
    case calendar

    /// The screen from what the host knows: the calendar wins; otherwise the chat's scope.
    static func make(isCalendar: Bool, scopeKind: AgentScope.Kind?) -> AskMailScreen {
        if isCalendar { return .calendar }
        return scopeKind == .conversation ? .conversation : .list
    }
}

struct AskMailContextCopy: Equatable {
    /// The line under the sparkle while the chat is empty.
    let question: String
    /// The composer's placeholder.
    let placeholder: String
    /// The starter suggestions, top to bottom.
    let suggestions: [ParleySuggestion]

    /// The summarize suggestion's ID: the reader's I key and its summary line select it.
    static let summarizeID = "summarize"
    static let translateID = "translate"

    static func make(_ screen: AskMailScreen, translationLanguage: String) -> AskMailContextCopy {
        switch screen {
        case .conversation:
            AskMailContextCopy(
                question: "What do you want to know about this conversation?",
                placeholder: "Ask about this conversation…",
                suggestions: [
                    ParleySuggestion(id: summarizeID, title: "Summarize this conversation", systemImage: "sparkles", isPrimary: true),
                    ParleySuggestion(id: translateID, title: "Translate to \(translationLanguage)", systemImage: "character.bubble"),
                    ParleySuggestion(id: "ask-want", title: "What do they want from me?", systemImage: "questionmark.bubble")
                ]
            )
        case .calendar:
            AskMailContextCopy(
                question: "What do you want to know about your week?",
                placeholder: "Ask about your week…",
                suggestions: [
                    ParleySuggestion(id: "calendar-friday", title: "What's on Friday?", systemImage: "calendar"),
                    ParleySuggestion(id: "calendar-free", title: "When am I free tomorrow?", systemImage: "clock"),
                    ParleySuggestion(id: "calendar-invites", title: "Which invitations need an answer?", systemImage: "envelope.open")
                ]
            )
        case .list:
            AskMailContextCopy(
                question: "What can I help you with today?",
                placeholder: "Find, write, schedule, or ask anything…",
                suggestions: [
                    ParleySuggestion(id: "unread", title: "What's unread today?", systemImage: "envelope.badge"),
                    ParleySuggestion(id: "reply", title: "What needs a reply?", systemImage: "arrowshape.turn.up.left"),
                    ParleySuggestion(id: "week", title: "Summarize this week", systemImage: "text.alignleft")
                ]
            )
        }
    }
}
