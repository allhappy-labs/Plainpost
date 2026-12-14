import XCTest
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
@testable import PlainpostUI

/// CAL-5: a CalDAV server whose calendars live on another origin (`origin_approval_required`, `approvalOrigin`).
/// Settings asks before the setup goes there, then sends it again under a new operation ID with the same server and
/// sign-in and the origin approved. One model, so this covers the Mac and the iPhone.
@MainActor
final class CalendarOriginApprovalTests: XCTestCase {
    private static let connection = NodeCalendarConnection(
        id: "10000000-0000-4000-8000-000000000002", generation: 1, kind: .caldav, sendingMailbox: "mail",
        attendeeAddress: "me@example.test", delivery: .email, enabled: false)

    private static func asks(_ origin: String?) -> NodeCalendarConnectionResult {
        .init(connection: connection, operationID: "op", state: .failed, code: .originApprovalRequired, approvalOrigin: origin)
    }

    private static let confirmed = NodeCalendarConnectionResult(
        connection: .init(id: connection.id, generation: 2, kind: .caldav, sendingMailbox: "mail", attendeeAddress: "me@example.test", delivery: .email, enabled: true),
        operationID: "op", state: .confirmed)

    private func model(_ service: RecordingSetupService) async -> CalendarSettingsModel {
        let model = CalendarSettingsModel(service: service)
        await model.load()
        model.endpoint = "dav.example.test"; model.username = "me"; model.password = "app-password"
        model.sendingMailboxID = "mail"; model.attendeeAddress = "me@example.test"
        return model
    }

    func testAllowSendsTheSameSetupAgainWithTheOriginUnderANewOperation() async throws {
        let service = RecordingSetupService([Self.asks("https://p42-caldav.example.test"), Self.confirmed])
        let model = await model(service)
        await model.connectCalDAV()

        let approval = try XCTUnwrap(model.originApproval, "the page asks before going to another server")
        XCTAssertEqual(approval.host, "p42-caldav.example.test")
        XCTAssertEqual(approval.message, "Your calendar server keeps your calendars at p42-caldav.example.test. Plainpost will connect there with the same sign-in.")
        XCTAssertNil(model.errorMessage, "a question, not a failure")
        XCTAssertFalse(model.isBusy)
        XCTAssertEqual(model.password, "", "the form never keeps the password")

        await model.approveOrigin(approval)
        let sent = await service.commands
        XCTAssertEqual(sent.count, 2)
        let first = try XCTUnwrap(sent.first?.configuration.caldav), retry = try XCTUnwrap(sent.last?.configuration.caldav)
        XCTAssertNotEqual(sent[0].operationID, sent[1].operationID, "a new operation, not a replay of the refused one")
        XCTAssertEqual(first.approvedRedirectOrigins, [])
        XCTAssertEqual(retry.approvedRedirectOrigins, ["https://p42-caldav.example.test"], "the origin exactly as sent")
        XCTAssertEqual(retry.endpoint, "https://dav.example.test")
        XCTAssertEqual(retry.username, "me")
        XCTAssertEqual(retry.password, "app-password", "the same sign-in")
        XCTAssertEqual(sent[1].sendingMailboxID, "mail")
        XCTAssertEqual(sent[1].attendeeAddress, "me@example.test")
        XCTAssertNil(model.originApproval)
        XCTAssertEqual(model.confirmedSetups, 1)
        XCTAssertEqual(model.statusMessage, "Calendar connected.")
    }

    func testALaterOriginAsksAgainAndKeepsTheOnesAlreadyAllowed() async throws {
        let service = RecordingSetupService([Self.asks("https://a.example.test"), Self.asks("https://b.example.test:8443"), Self.confirmed])
        let model = await model(service)
        await model.connectCalDAV()
        await model.approveOrigin(try XCTUnwrap(model.originApproval))
        let second = try XCTUnwrap(model.originApproval, "the next origin is asked for too")
        XCTAssertEqual(second.host, "b.example.test:8443")
        await model.approveOrigin(second)
        let sent = await service.commands
        XCTAssertEqual(sent.map { $0.configuration.caldav?.approvedRedirectOrigins ?? [] },
                       [[], ["https://a.example.test"], ["https://a.example.test", "https://b.example.test:8443"]])
        XCTAssertEqual(Set(sent.map(\.operationID)).count, 3)
        XCTAssertEqual(model.confirmedSetups, 1)
    }

    func testCancelConnectsNothing() async throws {
        let service = RecordingSetupService([Self.asks("https://p42-caldav.example.test")])
        let model = await model(service)
        await model.connectCalDAV()
        XCTAssertNotNil(model.originApproval)
        model.declineOrigin()
        XCTAssertNil(model.originApproval)
        XCTAssertNil(model.errorMessage)
        let sent = await service.commands
        XCTAssertEqual(sent.count, 1)
        XCTAssertEqual(model.confirmedSetups, 0)
    }

    func testAtMostSixteenOriginsAreApproved() throws {
        func command(_ origins: [String]) -> NodeCalendarConnectionCommand {
            .init(operationID: "op", expectedGeneration: 0, kind: .caldav,
                  configuration: .init(caldav: .init(endpoint: "https://dav.example.test", username: "me", password: "pw", approvedRedirectOrigins: origins)))
        }
        let fifteen = (1...15).map { "https://p\($0).example.test" }
        let last = try XCTUnwrap(CalendarOriginApproval(result: Self.asks("https://p16.example.test"), command: command(fifteen), target: .node))
        XCTAssertEqual(last.approvedCommand().configuration.caldav?.approvedRedirectOrigins.count, 16)
        XCTAssertEqual(CalendarOriginApproval.maximumOrigins, 16)
        XCTAssertNil(CalendarOriginApproval(result: Self.asks("https://p17.example.test"), command: command(fifteen + ["https://p16.example.test"]), target: .node),
                     "a seventeenth origin is not asked for")
    }

    func testAQuestionThatCantBeAskedIsAFailureThatSaysWhy() async throws {
        let plain = NodeCalendarConnectionCommand(operationID: "op", expectedGeneration: 0, kind: .caldav,
            configuration: .init(caldav: .init(endpoint: "https://dav.example.test", username: "me", password: "pw", approvedRedirectOrigins: ["https://a.example.test"])))
        for origin in [nil, "", "http://a2.example.test", "https://user@a3.example.test", "https://a4.example.test/path", "https://a.example.test"] {
            XCTAssertNil(CalendarOriginApproval(result: Self.asks(origin), command: plain, target: .node), origin ?? "nil")
        }
        // An origin asked for twice would loop: the setup fails with its message instead.
        let service = RecordingSetupService([Self.asks("https://a.example.test"), Self.asks("https://a.example.test")])
        let model = await model(service)
        await model.connectCalDAV()
        await model.approveOrigin(try XCTUnwrap(model.originApproval))
        XCTAssertNil(model.originApproval)
        XCTAssertEqual(model.errorMessage, CalendarSettingsModel.originNotAllowedMessage)
        for direct in [false, true] {
            XCTAssertEqual(CalendarSettingsModel.setupFailureMessage(kind: .caldav, code: .originApprovalRequired, wording: .selfHost, direct: direct),
                           CalendarSettingsModel.originNotAllowedMessage)
        }
    }
}

private actor RecordingSetupService: CalendarServing {
    private var results: [NodeCalendarConnectionResult]
    private(set) var commands: [NodeCalendarConnectionCommand] = []
    init(_ results: [NodeCalendarConnectionResult]) { self.results = results }
    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.google, .caldav], enabled: true, google: .init(clientID: "desktop-client")) }
    func connections() async throws -> [NodeCalendarConnection] { [] }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot { .init(events: [], window: request.window, coverage: "complete", refreshedAt: request.window.start, failures: [:], nextCursor: "") }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult {
        commands.append(command)
        return results.removeFirst()
    }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}
