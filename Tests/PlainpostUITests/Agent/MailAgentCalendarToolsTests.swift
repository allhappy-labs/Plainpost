import ParleyCore
import PlainpostAgent
import PlainpostCore
@testable import PlainpostUI
import XCTest

@MainActor
final class MailAgentCalendarToolsTests: XCTestCase {
    private func tool(_ name: String, _ backend: FakeMailAgentBackend) throws -> any AgentTool {
        try XCTUnwrap(MailAgentWriteTools.make(backend: backend).first { $0.descriptor.name == name })
    }

    func testEventAsksWithTheDateThenAdds() async throws {
        let backend = FakeMailAgentBackend()
        let add = try tool("add_calendar_event", backend)
        let args: AgentJSON = ["title": "ZurichJS meetup", "start": "2026-10-15T18:30:00+02:00", "location": "Zurich"]
        let card = await add.confirmation(for: args, context: AgentToolContext(knownIDs: [], scope: nil))
        XCTAssertEqual(card?.approveTitle, "Add")
        XCTAssertTrue(card?.title.contains("ZurichJS meetup") ?? false)
        _ = try await add.run(args, context: AgentToolContext(knownIDs: [], scope: nil))
        XCTAssertEqual(backend.events.first?.title, "ZurichJS meetup")
        XCTAssertEqual(backend.events.first?.start, ISO8601DateFormatter().date(from: "2026-10-15T18:30:00+02:00"))
    }

    func testApprovalTitleNamesCalendar() async throws {
        let backend = FakeMailAgentBackend()
        let add = try tool("add_calendar_event", backend)
        let args: AgentJSON = ["title": "ZurichJS meetup", "start": "2026-10-15T18:30:00+02:00"]
        let context = AgentToolContext(knownIDs: [], scope: nil)
        let apple = await add.confirmation(for: args, context: context)
        XCTAssertEqual(apple?.title, "Add “ZurichJS meetup” to Calendar?")
        backend.route = .plainpost(calendarID: "w", name: "Work")
        let named = await add.confirmation(for: args, context: context)
        XCTAssertEqual(named?.title, "Add “ZurichJS meetup” to Work?")
        let output = try await add.run(args, context: context)
        XCTAssertEqual(output.summary, "Added to Work")
    }

    func testARouteChangedAfterApprovalAsksAgainAndLandsNowhereElse() async throws {
        let backend = FakeMailAgentBackend()
        backend.route = .plainpost(calendarID: "w", name: "Work")
        let add = try tool("add_calendar_event", backend)
        let args: AgentJSON = ["title": "Meetup", "start": "2026-10-15T18:30:00+02:00"]
        let context = AgentToolContext(knownIDs: [], scope: nil)
        _ = await add.confirmation(for: args, context: context)
        backend.route = .appleCalendar
        await XCTAssertThrowsErrorAsync(try await add.run(args, context: context))
        XCTAssertEqual(backend.expectedRoutes, [.plainpost(calendarID: "w", name: "Work")], "what was approved")
        XCTAssertEqual(backend.events, [])
    }

    func testNothingIsAddedWithoutAnApprovalEvenIfTheCalendarRecovered() async throws {
        let backend = FakeMailAgentBackend()
        backend.route = .unavailable("Plainpost Sync is still connecting.")
        let add = try tool("add_calendar_event", backend)
        let args: AgentJSON = ["title": "x", "start": "2026-10-15T18:30:00Z"]
        let context = AgentToolContext(knownIDs: [], scope: nil)
        _ = await add.confirmation(for: args, context: context)
        backend.route = .plainpost(calendarID: "w", name: "Work")
        await XCTAssertThrowsErrorAsync(try await add.run(args, context: context))
        XCTAssertEqual(backend.events, [])
    }

    func testNoApprovalCardWhenPlainpostCalendarCantTakeIt() async throws {
        let backend = FakeMailAgentBackend()
        backend.route = .unavailable("Plainpost Sync is still connecting.")
        let add = try tool("add_calendar_event", backend)
        let card = await add.confirmation(for: ["title": "x", "start": "2026-10-15T18:30:00Z"], context: AgentToolContext(knownIDs: [], scope: nil))
        XCTAssertNil(card)
    }

    func testBadDateIsRefusedWithoutAdding() async throws {
        let backend = FakeMailAgentBackend()
        await XCTAssertThrowsErrorAsync(try await self.tool("add_calendar_event", backend).run(["title": "x", "start": "next tuesday"],
                                                                                              context: AgentToolContext(knownIDs: [], scope: nil))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "invalid_arguments")
        }
        XCTAssertTrue(backend.events.isEmpty)
    }

    func testEventKeepsEndLocationAndNotes() async throws {
        let backend = FakeMailAgentBackend()
        let add = try tool("add_calendar_event", backend)
        let args: AgentJSON = ["title": "Dinner", "start": "2026-10-15T18:30:00Z", "end": "2026-10-15T20:00:00.500Z", "location": "Home", "notes": "Bring wine"]
        _ = await add.confirmation(for: args, context: AgentToolContext(knownIDs: [], scope: nil))
        _ = try await add.run(args, context: AgentToolContext(knownIDs: [], scope: nil))
        let event = try XCTUnwrap(backend.events.first)
        XCTAssertEqual(event.end?.timeIntervalSince(event.start), 5_400.5)
        XCTAssertEqual(event.location, "Home")
        XCTAssertEqual(event.notes, "Bring wine")
    }

    func testAnEndBeforeTheStartIsRefused() async throws {
        let backend = FakeMailAgentBackend()
        await XCTAssertThrowsErrorAsync(try await self.tool("add_calendar_event", backend).run(
            ["title": "x", "start": "2026-10-15T18:30:00Z", "end": "2026-10-15T17:00:00Z"],
            context: AgentToolContext(knownIDs: [], scope: nil))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "invalid_arguments")
        }
        XCTAssertTrue(backend.events.isEmpty)
    }

    func testADoomedEventAsksNothing() async throws {
        let add = try tool("add_calendar_event", FakeMailAgentBackend())
        let context = AgentToolContext(knownIDs: [], scope: nil)
        let backwards = await add.confirmation(for: ["title": "x", "start": "2026-10-15T18:30:00Z", "end": "2026-10-15T17:00:00Z"],
                                               context: context)
        XCTAssertNil(backwards, "an end before the start fails in run, without a card to approve")
        let unreadable = await add.confirmation(for: ["title": "x", "start": "next tuesday"], context: context)
        XCTAssertNil(unreadable)
        let badEnd = await add.confirmation(for: ["title": "x", "start": "2026-10-15T18:30:00Z", "end": "later"], context: context)
        XCTAssertNil(badEnd)
    }

    func testTheCardShowsTheEndTimeWhenGiven() async throws {
        let add = try tool("add_calendar_event", FakeMailAgentBackend())
        let end = try XCTUnwrap(ISO8601DateFormatter().date(from: "2026-10-15T20:00:00Z"))
        let card = await add.confirmation(for: ["title": "x", "start": "2026-10-15T18:30:00Z", "end": "2026-10-15T20:00:00Z"],
                                          context: AgentToolContext(knownIDs: [], scope: nil))
        XCTAssertTrue(card?.detail.contains(end.formatted(date: .omitted, time: .shortened)) ?? false, card?.detail ?? "")
    }

    func testReminderAsksThenAddsWithItsDueDate() async throws {
        let backend = FakeMailAgentBackend()
        let add = try tool("add_reminder", backend)
        let args: AgentJSON = ["title": "Pay invoice", "due": "2026-10-20T09:00:00+02:00", "notes": "INV-42"]
        let card = await add.confirmation(for: args, context: AgentToolContext(knownIDs: [], scope: nil))
        XCTAssertEqual(card?.approveTitle, "Add")
        XCTAssertTrue(card?.title.contains("Pay invoice") ?? false)
        _ = try await add.run(args, context: AgentToolContext(knownIDs: [], scope: nil))
        XCTAssertEqual(backend.reminders, [AskMailReminderItem(
            title: "Pay invoice", due: try XCTUnwrap(ISO8601DateFormatter().date(from: "2026-10-20T09:00:00+02:00")), notes: "INV-42")])
    }

    func testReminderWithoutADueDateIsRefused() async throws {
        let backend = FakeMailAgentBackend()
        await XCTAssertThrowsErrorAsync(try await self.tool("add_reminder", backend).run(["title": "Pay invoice"],
                                                                                        context: AgentToolContext(knownIDs: [], scope: nil))) {
            XCTAssertEqual(($0 as? AgentToolError)?.code, "invalid_arguments")
        }
        XCTAssertTrue(backend.reminders.isEmpty)
    }
}
