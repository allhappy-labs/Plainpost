import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// What the tool handed the chat, call by call.
actor ReceivedFollowUps {
    private(set) var lists: [[String]] = []
    func add(_ list: [String]) { lists.append(list) }
}

@MainActor
final class MailAgentFollowUpsTests: XCTestCase {
    func testKeepsUpToThreeTrimmedPrompts() {
        XCTAssertEqual(MailAgentFollowUps.validated(["  Archive these ", "Summarize the first", "Reply to Anna", "Mark all read"],
                                                    lastUserMessage: nil),
                       ["Archive these", "Summarize the first", "Reply to Anna"])
    }

    func testDropsPromptsOutsideTheLengthLimits() {
        let longest = String(repeating: "a", count: 48)
        XCTAssertEqual(MailAgentFollowUps.validated(["ok", "Yes", longest, longest + "a", "   "], lastUserMessage: nil),
                       ["Yes", longest])
    }

    func testDropsPromptsWithLineBreaks() {
        XCTAssertEqual(MailAgentFollowUps.validated(["Archive\nthese", "Reply to Anna"], lastUserMessage: nil), ["Reply to Anna"])
    }

    func testDropsDuplicatesAndTheUsersOwnQuestion() {
        XCTAssertEqual(MailAgentFollowUps.validated(["What’s unread today", "Archive these", "archive these.", "Reply to Anna"],
                                                    lastUserMessage: "What's unread today?"),
                       ["Archive these", "Reply to Anna"])
    }

    func testNormalizingIgnoresCaseApostrophesAndPunctuation() {
        XCTAssertEqual(MailAgentFollowUps.normalized("What’s  unread, today?"), "whats unread today")
        XCTAssertEqual(MailAgentFollowUps.normalized("what's unread today"), "whats unread today")
    }

    func testTheToolHandsOverTheValidPromptsAndChangesNothing() async throws {
        let received = ReceivedFollowUps()
        let tool = MailAgentFollowUps.tool { await received.add($0) }
        XCTAssertEqual(tool.descriptor.name, "suggest_followups")
        XCTAssertFalse(tool.descriptor.showsStep)
        XCTAssertFalse(tool.descriptor.readsUntrusted)
        let context = AgentToolContext(knownIDs: [], scope: nil)
        let confirmation = await tool.confirmation(for: ["prompts": ["Archive these"]], context: context)
        XCTAssertNil(confirmation)
        let output = try await tool.run(["prompts": ["Archive these", "ok", "Reply to Anna"]], context: context)
        XCTAssertEqual(output.content["shown"]?.int, 2)
        XCTAssertTrue(output.blocks.isEmpty)
        XCTAssertNil(output.undo)
        XCTAssertTrue(output.introducedIDs.isEmpty)
        let lists = await received.lists
        XCTAssertEqual(lists, [["Archive these", "Reply to Anna"]])
    }

    /// Bad input shows no chips: an earlier call's prompts are replaced by none.
    func testBadArgumentsClearThePromptsAndTellTheModel() async {
        let received = ReceivedFollowUps()
        let tool = MailAgentFollowUps.tool { await received.add($0) }
        do {
            _ = try await tool.run(["prompts": "Archive these"], context: AgentToolContext(knownIDs: [], scope: nil))
            XCTFail("expected invalid_arguments")
        } catch let error as AgentToolError {
            XCTAssertEqual(error.code, "invalid_arguments")
        } catch {
            XCTFail("\(error)")
        }
        let lists = await received.lists
        XCTAssertEqual(lists, [[]])
    }

    func testThePromptAsksForFollowUpsAfterAnAnswer() {
        let prompt = MailAgentPrompt.system(accounts: [], scope: nil, now: Date(timeIntervalSince1970: 1_791_590_400),
                                            timeZone: TimeZone(identifier: "Europe/Zurich")!)
        XCTAssertTrue(prompt.contains("End every answer with one suggest_followups call"), prompt)
        XCTAssertTrue(prompt.contains("as the user would say it"), prompt)
        XCTAssertTrue(prompt.contains("Skip it only when your answer reports an error"), prompt)
        XCTAssertTrue(prompt.contains("Never end your reply with a list of options"), prompt)
    }
}
