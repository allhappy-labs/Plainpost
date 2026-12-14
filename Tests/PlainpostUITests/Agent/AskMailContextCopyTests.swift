import Parley
import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// Ask Mail's empty chat follows the screen beside it: the calendar asks about the week, a
/// conversation about itself, a list about the mailbox. One mapping for the Mac and the iPhone.
@MainActor
final class AskMailContextCopyTests: XCTestCase {
    func testTheScreenComesFromTheCalendarFirstThenTheScope() {
        XCTAssertEqual(AskMailScreen.make(isCalendar: true, scopeKind: .conversation), .calendar)
        XCTAssertEqual(AskMailScreen.make(isCalendar: false, scopeKind: .conversation), .conversation)
        XCTAssertEqual(AskMailScreen.make(isCalendar: false, scopeKind: .list), .list)
        XCTAssertEqual(AskMailScreen.make(isCalendar: false, scopeKind: nil), .list)
    }

    func testTheCalendarAsksAboutTheWeek() {
        let copy = AskMailContextCopy.make(.calendar, translationLanguage: "English")
        XCTAssertEqual(copy.placeholder, "Ask about your week…")
        XCTAssertEqual(copy.suggestions.map(\.title).prefix(2), ["What's on Friday?", "When am I free tomorrow?"])
        XCTAssertFalse(copy.question.contains("conversation"))
    }

    func testAConversationOffersItsOwnSuggestions() {
        let copy = AskMailContextCopy.make(.conversation, translationLanguage: "German")
        XCTAssertEqual(copy.placeholder, "Ask about this conversation…")
        XCTAssertEqual(copy.suggestions.map(\.title), ["Summarize this conversation", "Translate to German", "What do they want from me?"])
        XCTAssertEqual(copy.suggestions.first?.id, AskMailContextCopy.summarizeID)
    }

    func testAListOffersMailboxQuestions() {
        let copy = AskMailContextCopy.make(.list, translationLanguage: "English")
        XCTAssertEqual(copy.suggestions.map(\.title), ["What's unread today?", "What needs a reply?", "Summarize this week"])
        XCTAssertFalse(copy.question.contains("conversation"))
    }

    /// Every suggestion has a leading symbol: the rows draw one.
    func testEverySuggestionHasASymbol() {
        for screen in [AskMailScreen.list, .conversation, .calendar] {
            XCTAssertTrue(AskMailContextCopy.make(screen, translationLanguage: "English").suggestions.allSatisfy { $0.systemImage != nil })
        }
    }

    /// The model's empty chat uses the mapping: a list scope gets mailbox questions (not the
    /// conversation ones it used to), and the calendar wins over a scoped conversation.
    func testTheModelFollowsTheScreen() {
        let model = AgentChatModel(title: "Ask Mail", makeModel: { .failure(.notConfigured(.openRouter)) }, store: .temporary(for: self))
        model.setScope(.list(key: "list:Inbox", title: "Inbox", rows: [], totalCount: 0))
        XCTAssertEqual(model.suggestions.map(\.title).first, "What's unread today?")
        model.setScope(AgentScope(key: "c1", title: "Q4 roadmap review", messageIDs: ["m1"]))
        XCTAssertEqual(model.contextCopy.placeholder, "Ask about this conversation…")
        model.isBesideCalendar = true
        XCTAssertEqual(model.screen, .calendar)
        XCTAssertEqual(model.suggestions.map(\.title).first, "What's on Friday?")
    }
}
