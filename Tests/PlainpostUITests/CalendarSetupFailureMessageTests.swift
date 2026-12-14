import XCTest
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
@testable import PlainpostUI

/// The iPhone report: Connect Google Calendar ended with "Calendar setup failed. Try connecting
/// again." The Node now says why a setup failed, and Settings says what to do about it.
@MainActor
final class CalendarSetupFailureMessageTests: XCTestCase {
    private static let failedGoogle = NodeCalendarConnection(id: "10000000-0000-4000-8000-000000000001", generation: 1, kind: .google, sendingMailbox: "", attendeeAddress: "", delivery: .google, enabled: false)

    func testAFailedSetupIsAnErrorThatSaysWhatWentWrong() async throws {
        let service = FailingSetupService(result: .init(connection: Self.failedGoogle, operationID: "op", state: .failed, code: .accessNotGranted))
        let model = CalendarSettingsModel(service: service)
        await model.load()
        model.endpoint = "dav.example.test"; model.username = "me"; model.password = "pw"; model.sendingMailboxID = "mail"; model.attendeeAddress = "me@example.test"
        await service.setResult(.init(connection: .init(id: "10000000-0000-4000-8000-000000000002", generation: 1, kind: .caldav, sendingMailbox: "mail", attendeeAddress: "me@example.test", delivery: .email, enabled: false), operationID: "op", state: .failed, code: .accessDenied))
        await model.connectCalDAV()
        let error = try XCTUnwrap(model.errorMessage)
        XCTAssertTrue(error.contains("user name and password"), error)
        XCTAssertNil(model.statusMessage, "a failure is an error, not a status")
        XCTAssertEqual(model.confirmedSetups, 0)
        XCTAssertFalse(model.isBusy)
        XCTAssertNil(model.connectingKind)
    }

    func testEveryFailureCodeHasItsOwnActionableMessage() {
        let codes: [NodeCalendarConnectionCode] = [.none, .calendarLimit, .calendarMetadataLimit, .accessNotGranted, .authorizationRejected, .clientRejected, .apiDisabled, .accessDenied, .unreachable, .addressNotAllowed, .noCalendars, .providerError, .originApprovalRequired]
        for kind in [NodeCalendarProviderKind.google, .caldav] {
            for code in codes {
                let message = CalendarSettingsModel.setupFailureMessage(kind: kind, code: code, wording: .selfHost)
                XCTAssertFalse(message.localizedCaseInsensitiveContains("setup failed"), "\(kind)/\(code): \(message)")
                XCTAssertFalse(message.contains("Sync Node"), "\(kind)/\(code): \(message)")
                XCTAssertFalse(message.contains("authorization code"), "\(kind)/\(code): \(message)")
            }
        }
        XCTAssertTrue(CalendarSettingsModel.setupFailureMessage(kind: .google, code: .accessNotGranted).contains("allow both calendar permissions"))
        XCTAssertTrue(CalendarSettingsModel.setupFailureMessage(kind: .google, code: .apiDisabled, wording: .selfHost).contains("Google Calendar API"))
        XCTAssertTrue(CalendarSettingsModel.setupFailureMessage(kind: .google, code: .clientRejected, wording: .selfHost).contains("client ID and secret"))
        XCTAssertTrue(CalendarSettingsModel.setupFailureMessage(kind: .caldav, code: .noCalendars).contains("No calendars were found"))
        XCTAssertTrue(CalendarSettingsModel.setupFailureMessage(kind: .caldav, code: .addressNotAllowed, wording: .selfHost).contains("private network"))
    }

    /// Google's own causes reach Plainpost Sync's checklist as they are; ones naming the server don't.
    func testHostedChecklistPassesGoogleCausesThrough() {
        let unticked = CalendarSettingsModel.setupFailureMessage(kind: .google, code: .accessNotGranted, wording: .hosted)
        XCTAssertEqual(PlainpostSyncCalendarMessage.hosted(errorMessage: unticked, connected: false), .failed(unticked))
        let client = CalendarSettingsModel.setupFailureMessage(kind: .google, code: .clientRejected, wording: .hosted)
        XCTAssertEqual(PlainpostSyncCalendarMessage.hosted(errorMessage: client, connected: false), .failed(PlainpostSyncCopy.couldntConnectAccount))
    }

    func testARequestTheNodeRefusedIsNotCalledARefresh() {
        XCTAssertFalse(CalendarSettingsModel.requestMessage(NodeCalendarError.unavailable).contains("refresh"))
        XCTAssertTrue(CalendarSettingsModel.requestMessage(NodeCalendarError.unavailable, wording: .selfHost).contains("Couldn’t reach your own server"))
    }

    func testABareServerNameMeansHTTPS() {
        let model = CalendarSettingsModel(service: FailingSetupService(result: .init(connection: Self.failedGoogle, operationID: "op", state: .failed)))
        model.endpoint = " caldav.example.test "
        XCTAssertEqual(model.normalizedEndpoint, "https://caldav.example.test")
        model.username = "me"; model.password = "pw"; model.sendingMailboxID = "mail"; model.attendeeAddress = "me@example.test"
        XCTAssertTrue(model.canConnectCalDAV)
        model.endpoint = "http://caldav.example.test"
        XCTAssertFalse(model.canConnectCalDAV, "plain HTTP is never sent")
    }
}

private actor FailingSetupService: CalendarServing {
    var result: NodeCalendarConnectionResult
    init(result: NodeCalendarConnectionResult) { self.result = result }
    func setResult(_ next: NodeCalendarConnectionResult) { result = next }
    func capabilities() async throws -> NodeCalendarCapabilities { .init(version: 1, providers: [.google, .caldav], enabled: true, google: .init(clientID: "desktop-client")) }
    func connections() async throws -> [NodeCalendarConnection] { [] }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot { .init(events: [], window: request.window, coverage: "complete", refreshedAt: request.window.start, failures: [:], nextCursor: "") }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { result }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}
