import Foundation
import ParleyCore
import PlainpostAI
import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// Ask Mail's real prompt and tools against the real OpenRouter model, over a made-up mailbox
/// of 120 unread messages. Off by default: run with
/// `PLAINPOST_OPENROUTER_LIVE_FILE=~/.config/plainpost-dev/openrouter.json` (a JSON file with
/// `apiKey` and `modelID`, never printed) and `--filter AskMailLiveTests`.
@MainActor
final class AskMailLiveTests: XCTestCase {
    private func configuration() throws -> RemoteAIConfiguration {
        guard let path = ProcessInfo.processInfo.environment["PLAINPOST_OPENROUTER_LIVE_FILE"] else {
            throw XCTSkip("set PLAINPOST_OPENROUTER_LIVE_FILE to run against the real model")
        }
        struct File: Decodable { let apiKey: String; let modelID: String }
        let file = try JSONDecoder().decode(File.self, from: Data(contentsOf: URL(fileURLWithPath: (path as NSString).expandingTildeInPath)))
        return RemoteAIConfiguration(apiKey: file.apiKey, modelID: file.modelID)
    }

    /// 40 newsletters, 25 notices of events long past, 15 promotions and 40 messages from people
    /// and work, all unread, newest first.
    private func mailbox() -> FakeMailAgentBackend {
        let backend = FakeMailAgentBackend()
        let now = Date()
        var all: [MessageSummary] = []
        func add(_ sender: String, _ address: String, _ subject: String, daysAgo: Int) {
            let id = MessageID("msg_\(all.count)")
            all.append(MessageSummary(id: id, threadID: nil, from: EmailAddress(address), fromDisplayName: sender, subject: subject,
                                      preview: "", smartCategory: .personal, labels: [], isSeen: false, mailboxPath: "INBOX",
                                      isDeleted: false, body: "\(subject).", bodyHTML: nil,
                                      sentAt: now.addingTimeInterval(-Double(daysAgo) * 86_400)))
        }
        let letters = [("JavaScript Weekly", "jsw@peterc.org"), ("Node Weekly", "node@cooperpress.com"), ("Refactoring", "luca@refactoring.fm"),
                       ("Frontend Focus", "frontend@cooperpress.com")]
        for i in 0..<40 { let l = letters[i % 4]; add(l.0, l.1, "Issue #\(800 - i): this week in \(l.0)", daysAgo: i * 3 + 1) }
        let events = ["React Conf Day 2 is starting now! Join the livestream", "Last day for the €99 ticket", "Day 2 wrap up",
                      "We're about to begin! Join the stream", "Webinar tomorrow: Scaling Postgres", "Reminder: meetup tonight at 7pm"]
        for i in 0..<25 { add("Events Team", "events@conf-\(i % 5).dev", events[i % events.count] + " (\(2025 - i % 2))", daysAgo: 120 + i * 9) }
        for i in 0..<15 { add("Shop", "deals@shop.example", "Weekend sale: \(20 + i)% off ends Sunday", daysAgo: 60 + i * 11) }
        let people = [("Anna Kowalska", "anna@acme.com", "Contract draft for review"), ("GitHub", "notifications@github.com", "Review requested on PR #\\(n)"),
                      ("Stripe", "receipts@stripe.com", "Your receipt from Vercel"), ("Marek", "marek@acme.com", "Lunch on Friday?")]
        for i in 0..<40 { let p = people[i % 4]; add(p.0, p.1, p.2.replacingOccurrences(of: "\\(n)", with: "\(300 + i)"), daysAgo: i * 2) }
        all.sort { ($0.sentAt ?? .distantPast) > ($1.sentAt ?? .distantPast) }
        for message in all { backend.messages[message.id] = message }
        backend.searchHits = all.map(\.id)
        return backend
    }

    actor Calls {
        var names: [String] = []; var shown: [Int] = []; var followUps: [String] = []; var failed: String?
        func add(_ event: ParleyEvent) {
            switch event {
            case let .toolStarted(call): names.append(call.name)
            case let .failed(error): failed = error.title
            case let .block(block):
                if let list = try? JSONDecoder().decode(MailMessagesBlock.self, from: block.payload), list.numbered != true { shown.append(list.rows.count) }
            default: break
            }
        }
        func setFollowUps(_ prompts: [String]) { followUps = prompts }
    }

    func testACleanupQuestionShowsTheStaleMailAndOffersNextSteps() async throws {
        let configuration = try configuration()
        let backend = mailbox()
        let calls = Calls()
        let followUps = MailAgentFollowUps.tool { prompts in await calls.setFollowUps(prompts) }
        let tools = MailAgentReadTools.make(backend: backend) + MailAgentWriteTools.make(backend: backend, reviewsInList: true) + [followUps]
        let conversation = AgentConversation(
            model: OpenRouterChatModel(configuration: configuration), tools: tools,
            systemPrompt: MailAgentPrompt.builder(accounts: [], scope: nil, now: Date(), timeZone: .current, reviewsInList: true),
            scope: nil, citations: MailAgentCitations.make(backend: backend)
        )
        await conversation.send("what unread emails can you suggest to clean up?", emit: { await calls.add($0) }, confirm: { _ in false })
        let names = await calls.names, shown = await calls.shown, offered = await calls.followUps, failed = await calls.failed
        print("LIVE tools:", names.joined(separator: ","), "| shown:", shown, "| follow-ups:", offered, "| failed:", failed ?? "-")
        XCTAssertNil(failed)
        XCTAssertEqual(names.filter { $0 == "search_mail" }.isEmpty, false)
        XCTAssertGreaterThanOrEqual(shown.max() ?? 0, 20, "expected most of the 40 stale event and sale messages shown at once")
        XCTAssertFalse(offered.isEmpty, "expected next steps offered")
    }
}
