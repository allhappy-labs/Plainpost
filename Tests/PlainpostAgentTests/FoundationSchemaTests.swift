#if canImport(FoundationModels)
import FoundationModels
@testable import PlainpostAgent
import XCTest

final class FoundationSchemaTests: XCTestCase {
    func testEveryReadToolSchemaShapeConverts() throws {
        let descriptor = AgentToolDescriptor(
            name: "search_mail", title: "Searching mail", description: "Search",
            parameters: [
                "type": "object",
                "properties": [
                    "query": ["type": "string", "description": "Search text"],
                    "mode": ["type": "string", "enum": ["messages", "conversations"]],
                    "limit": ["type": "integer"],
                    "account_ids": ["type": "array", "items": ["type": "string"]],
                    "include_body": ["type": "boolean"],
                ],
                "required": ["query"],
            ]
        )
        XCTAssertNoThrow(try FoundationChatModel.generationSchema(for: descriptor))
    }

    /// The data message after the system prompt stays in the on-device prompt when a long
    /// chat's window drops the start of the history.
    func testTheDataMessageSurvivesTheHistoryWindow() {
        let context = "\(AgentConversation.contextOpening)\nsubject: Venue\n</mail_context>"
        let history = (0..<20).map { AgentMessage.user("question \($0)") }
        let prompt = FoundationChatModel.prompt(from: [.system("S"), .user(context)] + history)
        XCTAssertTrue(prompt.hasPrefix("User: \(context)"), prompt)
        XCTAssertFalse(prompt.contains("question 0"))
        XCTAssertTrue(prompt.hasSuffix("User: question 19"))
    }
}
#endif
