import Darwin
import XCTest
#if os(macOS)
import AppKit
import SwiftUI
#endif
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
import PlainpostProtocolTypes
@_spi(DesignPreview) @testable import PlainpostUI

@MainActor
final class CalendarSettingsGoogleAvailabilityTests: XCTestCase {
    func testCalendarSettingsShowNoMailboxIDsOrProviderPrefill() throws {
        let source = try String(contentsOfFile: #filePath.replacingOccurrences(
            of: "Tests/PlainpostUITests/CalendarSettingsGoogleAvailabilityTests.swift",
            with: "Sources/PlainpostUI/CalendarSettingsView.swift"))
        XCTAssertFalse(source.contains("purelymail"))
        XCTAssertFalse(source.contains("Sending mailbox: \\("))
        XCTAssertFalse(source.contains("Connected sending mailbox ID"))
    }

    func testCalendarSettingsOffersGoogleOnlyForNodeConfiguredClient() async {
        let configured = CalendarSettingsModel(service: GoogleCapabilityService(google: .init(clientID: "desktop-client.apps.googleusercontent.com")))
        await configured.load()
        XCTAssertEqual(configured.googleSetup, .configured(clientID: "desktop-client.apps.googleusercontent.com"))
        XCTAssertTrue(configured.canConnectGoogle)
        XCTAssertNil(configured.googleSetup.settingsMessage)

        let unconfigured = CalendarSettingsModel(service: GoogleCapabilityService(google: .unconfigured))
        await unconfigured.load()
        XCTAssertEqual(unconfigured.googleSetup, .notConfigured)
        XCTAssertFalse(unconfigured.canConnectGoogle)
        XCTAssertEqual(unconfigured.googleSetup.settingsMessage, "Your server has no Google Calendar client configured.")
        // CalDAV setup is unaffected by Google availability.
        unconfigured.endpoint = "https://dav.example.test"; unconfigured.username = "me"; unconfigured.password = "pw"
        unconfigured.sendingMailboxID = "mail"; unconfigured.attendeeAddress = "me@example.test"
        XCTAssertTrue(unconfigured.canConnectCalDAV)

        let disabled = CalendarSettingsModel(service: GoogleCapabilityService(google: .init(clientID: "desktop-client"), enabled: false))
        await disabled.load()
        XCTAssertFalse(disabled.canConnectGoogle)

        let offline = CalendarSettingsModel(service: GoogleCapabilityService(google: .init(clientID: "desktop-client"), failure: .unavailable))
        await offline.load()
        XCTAssertEqual(offline.googleSetup, .unknown)
        XCTAssertFalse(offline.canConnectGoogle)
    }

    func testCalendarSettingsConnectGoogleSendsNodeClientAndLoopbackRedirect() async throws {
        let service = GoogleCapabilityService(google: .init(clientID: "desktop-client.apps.googleusercontent.com"))
        let opened = OpenedAuthorizationURLs()
        let model = CalendarSettingsModel(service: service) { url in opened.urls.append(url); return true }
        await model.load()
        let connecting = Task { await model.connectGoogle() }
        var authorizationURL: URL?
        for _ in 0..<300 where authorizationURL == nil {
            authorizationURL = opened.urls.first
            if authorizationURL == nil { try await Task.sleep(nanoseconds: 10_000_000) }
        }
        let url = try XCTUnwrap(authorizationURL)
        let items = Dictionary(uniqueKeysWithValues: try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems).map { ($0.name, $0.value ?? "") })
        XCTAssertEqual(items["client_id"], "desktop-client.apps.googleusercontent.com")
        let redirect = try XCTUnwrap(items["redirect_uri"])
        let port = UInt16(try XCTUnwrap(URLComponents(string: redirect)?.port))
        XCTAssertEqual(redirect, "http://127.0.0.1:\(port)/oauth/calendar/google")
        let state = try XCTUnwrap(items["state"])
        _ = try await Task.detached { try RawLoopbackGet.send(port: port, target: "/oauth/calendar/google?state=\(state)&code=node-exchanged-code") }.value
        await connecting.value
        let captured = await service.lastCommand
        let command = try XCTUnwrap(captured)
        XCTAssertEqual(command.kind, .google)
        let google = try XCTUnwrap(command.configuration.google)
        XCTAssertEqual(google.clientID, "desktop-client.apps.googleusercontent.com")
        XCTAssertEqual(google.redirectURI, redirect)
        XCTAssertEqual(google.authorizationCode, "node-exchanged-code")
        XCTAssertGreaterThanOrEqual(google.codeVerifier.count, 43)
    }

    func testCalendarSettingsStopCancelsPendingGoogleAuthorization() async throws {
        let service = GoogleCapabilityService(google: .init(clientID: "desktop-client"))
        let opened = OpenedAuthorizationURLs()
        let model = CalendarSettingsModel(service: service) { url in opened.urls.append(url); return true }
        await model.load()
        let connecting = Task { await model.connectGoogle() }
        for _ in 0..<300 where opened.urls.isEmpty { try await Task.sleep(nanoseconds: 10_000_000) }
        let url = try XCTUnwrap(opened.urls.first)
        let redirect = try XCTUnwrap(URLComponents(url: url, resolvingAgainstBaseURL: false)?.queryItems?.first { $0.name == "redirect_uri" }?.value)
        let port = UInt16(try XCTUnwrap(URLComponents(string: redirect)?.port))
        model.stop()
        await connecting.value
        XCTAssertFalse(model.isBusy)
        let captured = await service.lastCommand
        XCTAssertNil(captured)
        var closed = false
        for _ in 0..<200 where !closed {
            closed = !RawLoopbackGet.canConnect(port: port)
            if !closed { try await Task.sleep(nanoseconds: 10_000_000) }
        }
        XCTAssertTrue(closed, "settings close left the loopback port open")
    }
}

@MainActor private final class OpenedAuthorizationURLs {
    var urls: [URL] = []
}

private actor GoogleCapabilityService: CalendarServing {
    let google: NodeCalendarGoogleAvailability
    let enabled: Bool
    let failure: NodeCalendarError?
    var lastCommand: NodeCalendarConnectionCommand?
    init(google: NodeCalendarGoogleAvailability, enabled: Bool = true, failure: NodeCalendarError? = nil) { self.google = google; self.enabled = enabled; self.failure = failure }
    func capabilities() async throws -> NodeCalendarCapabilities {
        if let failure { throw failure }
        return .init(version: 1, providers: [.google, .caldav], enabled: enabled, google: google)
    }
    func connections() async throws -> [NodeCalendarConnection] { [] }
    func window(_ request: NodeCalendarWindowRequest) async throws -> NodeCalendarWindowSnapshot { .init(events: [], window: request.window, coverage: "complete", refreshedAt: request.window.start, failures: [:], nextCursor: "") }
    func configure(_ command: NodeCalendarConnectionCommand) async throws -> NodeCalendarConnectionResult { lastCommand = command; throw NodeCalendarError.unavailable }
    func disconnect(_ command: NodeCalendarDisconnectCommand) async throws -> NodeCalendarConnectionResult { throw NodeCalendarError.unavailable }
    func event(id: String) async throws -> NodeCalendarEvent { throw NodeCalendarError.unavailable }
    func invitations(messageIDs: [String]) async throws -> [NodeCalendarInvitation] { [] }
    func submit(_ command: NodeCalendarCommand) async throws -> NodeCalendarReceipt { throw NodeCalendarError.unavailable }
    func receipts(operationIDs: [String]) async throws -> [NodeCalendarReceipt] { [] }
}

/// A real loopback HTTP request, as the user's browser would send it.
private enum RawLoopbackGet {
    static func canConnect(port: UInt16) -> Bool {
        let fd = open(port: port)
        if fd >= 0 { close(fd); return true }
        return false
    }

    static func send(port: UInt16, target: String) throws -> String {
        let fd = open(port: port)
        guard fd >= 0 else { throw URLError(.cannotConnectToHost) }
        defer { close(fd) }
        let request = Array("GET \(target) HTTP/1.1\r\nHost: 127.0.0.1:\(port)\r\n\r\n".utf8)
        _ = request.withUnsafeBytes { Darwin.write(fd, $0.baseAddress, request.count) }
        shutdown(fd, SHUT_WR)
        var response = Data(), buffer = [UInt8](repeating: 0, count: 4096)
        while true {
            let count = Darwin.read(fd, &buffer, buffer.count)
            if count <= 0 { break }
            response.append(buffer, count: count)
        }
        return String(decoding: response, as: UTF8.self)
    }

    private static func open(port: UInt16) -> Int32 {
        let fd = socket(AF_INET, SOCK_STREAM, 0)
        guard fd >= 0 else { return -1 }
        var timeout = timeval(tv_sec: 5, tv_usec: 0)
        setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &timeout, socklen_t(MemoryLayout<timeval>.size))
        var noSigPipe: Int32 = 1
        setsockopt(fd, SOL_SOCKET, SO_NOSIGPIPE, &noSigPipe, socklen_t(MemoryLayout<Int32>.size))
        var address = sockaddr_in()
        address.sin_family = sa_family_t(AF_INET)
        address.sin_port = port.bigEndian
        address.sin_addr.s_addr = inet_addr("127.0.0.1")
        let result = withUnsafePointer(to: &address) { $0.withMemoryRebound(to: sockaddr.self, capacity: 1) { Darwin.connect(fd, $0, socklen_t(MemoryLayout<sockaddr_in>.size)) } }
        if result != 0 { close(fd); return -1 }
        return fd
    }
}

/// Settings › Calendars for a Direct account (P7-u2, decisions 1 and 5), one model for both apps: its own CalDAV server,
/// user name and password, never the mail password; nothing of the Node's (Google client, sending mailbox, address).
@MainActor
final class CalendarSettingsDirectTests: XCTestCase {
    private typealias Core = CalendarAccessRouteTests.Core

    private func calendar(_ core: Core) async throws -> CoreMergedCalendar {
        let service = CoreCalendarService(transport: .init(call: { core.answer($0) }, submit: { core.answer($0) }))
        let merged = try await service.mergedOverAllAccounts()
        return try XCTUnwrap(merged)
    }

    func testADirectAccountsCalDAVAsksOnlyItsServerUserNameAndPassword() async throws {
        let core = Core([("d1", "direct", nil)])
        let model = CalendarSettingsModel(service: try await calendar(core), accountNames: ["d1": "me@example.com"])
        await model.load()
        XCTAssertEqual(model.directAccounts, [CalendarDirectAccount(id: "d1", title: "me@example.com")])
        XCTAssertFalse(model.hasNodeAccount)
        XCTAssertFalse(model.canConnectGoogle, "Google on a Direct account comes with Allow calendar access (P7-g2)")
        XCTAssertEqual(model.caldavTarget, .direct(accountID: "d1"))
        model.beginCalDAV(.direct(accountID: "d1"))
        XCTAssertEqual(model.password, "", "the form never starts with a password")
        model.endpoint = "dav.example.com"; model.username = "me"
        XCTAssertFalse(model.canConnectCalDAV, "a password is required")
        model.password = "calendar-only"
        XCTAssertTrue(model.canConnectCalDAV, "no mailbox or invitation address for a Direct account")
        await model.connectCalDAV()
        XCTAssertEqual(model.password, "", "the password leaves the form once sent")
        XCTAssertNil(model.errorMessage)
        XCTAssertEqual(model.confirmedSetups, 1)
        let configures = core.requests.compactMap { if case .calendarConfigure(let c) = $0 { c } else { nil } }
        XCTAssertEqual(configures.count, 1)
        XCTAssertEqual(configures.first?.accountID, "d1")
        guard case .caldav(let caldav) = configures.first?.command else { return XCTFail("a Direct CalDAV setup") }
        XCTAssertEqual(caldav.caldav.endpoint, "https://dav.example.com")
        XCTAssertEqual(caldav.caldav.username, "me")
        XCTAssertEqual(caldav.caldav.password, "calendar-only")
        XCTAssertEqual(model.connections.map(\.id), ["conn-d1"])
        XCTAssertEqual(model.target(of: model.connections[0]), .direct(accountID: "d1"))
    }

    /// With the Node's account too: Node setups keep their form; the Direct account's goes to the Direct account; a
    /// Node without Calendar no longer hides the Direct account's section.
    func testBothAccountsKeepTheirOwnSetups() async throws {
        let core = Core([("n1", "node_backed", "node"), ("d1", "direct", nil)])
        core.setNodeEnabled(false)
        let model = CalendarSettingsModel(service: try await calendar(core))
        await model.load()
        XCTAssertTrue(model.hasNodeAccount)
        XCTAssertEqual(model.directAccounts.map(\.id), ["d1"])
        XCTAssertFalse(model.replacesPageWithAvailability, "the Direct account's calendar stays reachable")
        XCTAssertEqual(model.caldavTarget, .node)
        model.beginCalDAV(.node)
        model.endpoint = "dav.example.com"; model.username = "me"; model.password = "pw"
        XCTAssertFalse(model.canConnectCalDAV, "the Node's CalDAV still needs its invitation address, and a Node offering Calendar")
        model.beginCalDAV(.direct(accountID: "d1"))
        XCTAssertEqual(model.endpoint, "", "another target's form doesn't carry over")
        XCTAssertEqual(model.password, "")
    }

    #if os(macOS)
    /// The Mac's Settings › Calendars (the iPhone's is `MobileMailUITests.testDirectCalDAVFormAsksOnlyItsOwnSignIn`):
    /// the Direct account's own section, no Google of the Node's, and a CalDAV page without the Node's invitation
    /// fields.
    func testTheMacShowsTheDirectAccountsOwnSetup() async throws {
        let core = Core([("d1", "direct", nil)])
        let model = CalendarSettingsModel(service: try await calendar(core), accountNames: ["d1": "me@example.com"])
        let page = AcceptanceHost(NavigationStack { CalendarSettingsView(model: model) }, size: NSSize(width: 640, height: 720))
        defer { page.close() }
        let shown = await page.waitFor { $0.contains { HostedAX.identifier($0) == "calendar.direct.caldav.add.d1" } }
        XCTAssertTrue(shown, page.axDump().joined(separator: "\n"))
        XCTAssertNil(page.element(identifier: "calendar.google.connect"))
        XCTAssertNil(page.element(identifier: "calendar.caldav.add"))
        XCTAssertTrue(page.allTexts().contains { $0.contains("me@example.com") }, page.allTexts().joined(separator: "|"))
        XCTAssertTrue(page.allTexts().contains(CalendarSettingsCopy.addCalendarHeader), page.allTexts().joined(separator: "|"))

        let form = AcceptanceHost(
            NavigationStack { CalendarCalDAVPage(model: model, target: .direct(accountID: "d1")) }, size: NSSize(width: 640, height: 720))
        defer { form.close() }
        let fields = await form.waitFor { $0.contains { HostedAX.identifier($0) == "calendar.caldav.server" } }
        XCTAssertTrue(fields, form.axDump().joined(separator: "\n"))
        XCTAssertNotNil(form.element(identifier: "calendar.caldav.password"))
        XCTAssertNil(form.element(identifier: "calendar.caldav.email"), "invitations go out as the account")
        XCTAssertNil(form.element(identifier: "calendar.caldav.noMail"))
        XCTAssertEqual(model.password, "")
    }
    /// Several Direct accounts share one "Add a calendar" section, a row each named by its address, rather than a
    /// section per account.
    func testSeveralDirectAccountsShareOneAddACalendarSection() async throws {
        let core = Core([("d1", "direct", nil), ("d2", "direct", nil)])
        let model = CalendarSettingsModel(service: try await calendar(core), accountNames: ["d1": "me@example.com", "d2": "work@example.com"])
        let page = AcceptanceHost(NavigationStack { CalendarSettingsView(model: model) }, size: NSSize(width: 640, height: 720))
        defer { page.close() }
        let shown = await page.waitFor { $0.contains { HostedAX.identifier($0) == "calendar.direct.caldav.add.d2" } }
        XCTAssertTrue(shown, page.axDump().joined(separator: "\n"))
        XCTAssertNotNil(page.element(identifier: "calendar.direct.caldav.add.d1"))
        let texts = page.allTexts()
        XCTAssertEqual(texts.filter { $0 == CalendarSettingsCopy.addCalendarHeader }.count, 1, texts.joined(separator: "|"))
        XCTAssertFalse(texts.contains { $0.hasPrefix("Add a calendar for") }, texts.joined(separator: "|"))
        XCTAssertTrue(texts.contains { $0.contains("work@example.com") }, texts.joined(separator: "|"))
    }
    #endif


    /// A Direct account's failures are this device's, not the Node's: nothing names Plainpost Sync or a server log.
    func testADirectAccountsFailuresNeverNameTheNode() {
        let codes: [NodeCalendarConnectionCode] = [.none, .accessDenied, .unreachable, .addressNotAllowed, .noCalendars, .providerError]
        for wording in [NodeWording.selfHost, .hosted] {
            for code in codes {
                let message = CalendarSettingsModel.setupFailureMessage(kind: .caldav, code: code, wording: wording, direct: true)
                for word in ["Sync", "server’s log", "log says", wording.yourName] {
                    XCTAssertFalse(message.contains(word), "\(code): \(message)")
                }
            }
        }
        XCTAssertTrue(CalendarSettingsModel.setupFailureMessage(kind: .caldav, code: .accessDenied, direct: true).contains("not your mail password"))
        XCTAssertFalse(CalendarSettingsModel.requestMessage(NodeCalendarError.unavailable, direct: true).contains("Sync"))
    }
}
