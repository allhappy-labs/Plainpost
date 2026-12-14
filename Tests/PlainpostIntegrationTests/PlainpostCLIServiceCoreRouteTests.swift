import Foundation
import GRDB
import XCTest
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostCoreTestSupport
import PlainpostDB
import PlainpostProtocolTypes
import PlainpostServiceIPC
@testable import PlainpostCLI

/// R4-F4: `plainpost draft …`, `send …` and their MCP tools reach Plainpost Service's writer core as core-api-v1
/// envelopes over the CLI's core channel, installed as the `plainpost` executable installs it
/// (`CoreServiceClient.installAppWriter`), and report only what the core then holds. The "service" is the
/// listener's admission for a `.cli` client (`PlainpostClientValidator`, `PlainpostCoreRequestPolicy`) in front of a
/// real writer core in a temp dir; only XPC is missing.
final class PlainpostCLIServiceCoreRouteTests: XCTestCase {
    private var root: URL!
    private var core: PlainpostCore!
    private var channel: CLICoreChannel!
    private var store: SQLiteMailStore!
    private var directory: URL { root.appendingPathComponent("Core", isDirectory: true) }
    private var databasePath: String { root.appendingPathComponent("Plainpost.sqlite").path }

    private let account = Account(
        id: AccountID("acc_cli_core"), displayName: "CLI", email: EmailAddress("cli@example.test"),
        imapHost: "imap.example.test", smtpHost: "smtp.example.test"
    )

    override func setUpWithError() throws {
        root = FileManager.default.temporaryDirectory
            .appendingPathComponent("cli-core-\(UUID().uuidString.prefix(8))", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer))
        store = try SQLiteMailStore(path: databasePath)
        try store.migrate()
        channel = CLICoreChannel(core: core)
        CoreServiceClient.installAppWriter(channel: channel, coreDirectory: directory)
        XCTAssertTrue(store.coreMailWriter is CoreMailStoreWriter)
        // The account as `AddAccount` leaves it (CR-6): its registry row on the service's core, then setup's cache over
        // the channel.
        try CoreTestRegistry.register(account, on: core, imap: .ssl, smtp: .implicitTLS)
        try XCTUnwrap(store.coreMailWriter).cacheAccountSetup(
            accountID: account.id,
            inbox: Mailbox(id: MailboxID("mbx_acc_cli_core_inbox"), accountID: account.id, name: "INBOX", path: "INBOX", specialUse: "\\Inbox"),
            directSource: true)
        channel.reset()
    }

    override func tearDownWithError() throws {
        if let root { CoreServiceClient.uninstallAppWriter(coreDirectory: root.appendingPathComponent("Core", isDirectory: true)) }
        core?.close()
        store = nil
        if let root { try? FileManager.default.removeItem(at: root) }
    }

    private func cli(_ output: CLIRouteOutput, mcp lines: [String] = []) -> PlainpostCLI {
        let input = CLIRouteLines(lines)
        let store = store!
        let databasePath = databasePath
        return PlainpostCLI(
            serviceClient: CLIRouteUnusedServiceClient(), stdout: output.write, stderr: output.write,
            mcpReadLine: input.next,
            mailStoreOpener: PlainpostCLIMailStoreOpener { path in
                XCTAssertEqual(path, databasePath)
                return store
            }, mcpApproval: MCPTestApproval()
        )
    }

    private func coreValue(_ sql: String) throws -> String? {
        var configuration = Configuration()
        configuration.readonly = true
        return try DatabaseQueue(path: directory.appendingPathComponent("core-mail.sqlite").path, configuration: configuration)
            .read { try String.fetchOne($0, sql: sql) }
    }

    private func data(_ output: CLIRouteOutput) throws -> [String: Any] {
        let object = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(try XCTUnwrap(output.lines.last).utf8)) as? [String: Any])
        XCTAssertEqual(object["ok"] as? Bool, true, output.lines.joined())
        return try XCTUnwrap(object["data"] as? [String: Any], output.lines.joined())
    }

    func testCLIDraftAndSendCommandsAreTheServiceCoresCommands() async throws {
        let body = root.appendingPathComponent("body.txt")
        try "Tuesday works.".write(to: body, atomically: true, encoding: .utf8)

        var output = CLIRouteOutput()
        var status = try await cli(output).run([
            "draft", "create", "--account", account.id.rawValue, "--to", "alice@example.test", "--subject", "Follow up",
            "--body-file", body.path, "--db-path", databasePath, "--json",
        ])
        XCTAssertEqual(status, 0, output.lines.joined())
        let draftID = try XCTUnwrap(try data(output)["draft_id"] as? String)
        XCTAssertEqual(channel.kinds, ["SaveDraft"])
        XCTAssertEqual(try coreValue("SELECT json_extract(payload_json, '$.subject') FROM drafts WHERE id = '\(draftID)'"), "Follow up")

        output = CLIRouteOutput()
        status = try await cli(output).run(["draft", "update", draftID, "--subject", "Edited", "--db-path", databasePath, "--json"])
        XCTAssertEqual(status, 0, output.lines.joined())
        XCTAssertEqual(channel.kinds.last, "SaveDraft")
        XCTAssertEqual(try coreValue("SELECT json_extract(payload_json, '$.subject') FROM drafts WHERE id = '\(draftID)'"), "Edited")

        output = CLIRouteOutput()
        status = try await cli(output).run([
            "send", "request", "--draft", draftID, "--agent", "codex", "--reason", "asked", "--db-path", databasePath, "--json",
        ])
        XCTAssertEqual(status, 0, output.lines.joined())
        let requestID = try XCTUnwrap(try data(output)["request_id"] as? String)
        XCTAssertEqual(try data(output)["status"] as? String, "pending")
        XCTAssertEqual(channel.kinds.last, "RequestSend")
        XCTAssertEqual(try coreValue("SELECT json_extract(payload_json, '$.status') FROM send_requests WHERE id = '\(requestID)'"), "pending")

        output = CLIRouteOutput()
        status = try await cli(output).run(["send", "status", requestID, "--db-path", databasePath, "--json"])
        XCTAssertEqual(status, 0, output.lines.joined())
        XCTAssertEqual(try data(output)["status"] as? String, "pending")
        XCTAssertEqual(channel.kinds.count, 3, "a status read sends nothing")

        output = CLIRouteOutput()
        status = try await cli(output).run(["send", "cancel", requestID, "--db-path", databasePath, "--json"])
        XCTAssertEqual(status, 0, output.lines.joined())
        XCTAssertEqual(try data(output)["status"] as? String, "cancelled")
        XCTAssertEqual(channel.kinds.last, "CancelSendRequest")
        XCTAssertEqual(try coreValue("SELECT json_extract(payload_json, '$.status') FROM send_requests WHERE id = '\(requestID)'"), "cancelled")

        // Cancelling again: the core's state isn't pending, so it isn't asked and nothing reads as cancelled now.
        output = CLIRouteOutput()
        status = try await cli(output).run(["send", "cancel", requestID, "--db-path", databasePath, "--json"])
        XCTAssertEqual(status, 1)
        XCTAssertTrue(output.lines.joined().contains(#""code":"SEND_NOT_CANCELLED""#), output.lines.joined())
        XCTAssertEqual(channel.kinds.count, 4)

        output = CLIRouteOutput()
        status = try await cli(output).run(["draft", "delete", draftID, "--db-path", databasePath, "--json"])
        XCTAssertEqual(status, 0, output.lines.joined())
        XCTAssertEqual(channel.kinds.last, "DeleteDraft")
        XCTAssertNil(try coreValue("SELECT id FROM drafts WHERE id = '\(draftID)'"))
        XCTAssertEqual(channel.kinds, ["SaveDraft", "SaveDraft", "RequestSend", "CancelSendRequest", "DeleteDraft"])
    }

    func testMCPDraftAndSendToolsAreTheServiceCoresCommands() async throws {
        let output = CLIRouteOutput()
        _ = try await cli(output, mcp: [
            #"{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"email.request_send","arguments":{"account_id":"acc_cli_core","to":"alice@example.test","subject":"From MCP","body":"Hello"}}}"#,
        ]).run(["mcp", "serve", "--db-path", databasePath])
        let first = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(try XCTUnwrap(output.lines.first).utf8)) as? [String: Any])
        let result = try XCTUnwrap((first["result"] as? [String: Any])?["structuredContent"] as? [String: Any], output.lines.joined())
        let requestID = try XCTUnwrap(result["request_id"] as? String)
        let draftID = try XCTUnwrap(result["draft_id"] as? String)
        XCTAssertTrue(draftID.hasPrefix("drf_mcp_"))
        XCTAssertEqual(result["status"] as? String, "pending")
        XCTAssertEqual(channel.kinds, ["SaveDraft", "RequestSend"])

        let more = CLIRouteOutput()
        _ = try await cli(more, mcp: [
            #"{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"email.cancel_send_request","arguments":{"request_id":"\#(requestID)"}}}"#,
            #"{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"email.update_draft","arguments":{"draft_id":"\#(draftID)","body":"Changed"}}}"#,
            #"{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"email.delete_draft","arguments":{"draft_id":"\#(draftID)"}}}"#,
        ]).run(["mcp", "serve", "--db-path", databasePath])
        XCTAssertEqual(more.lines.count, 3)
        for line in more.lines { XCTAssertFalse(line.contains(#""error""#), line) }
        XCTAssertTrue(more.lines[0].contains(#""status":"cancelled""#), more.lines[0])
        XCTAssertEqual(channel.kinds, ["SaveDraft", "RequestSend", "CancelSendRequest", "SaveDraft", "DeleteDraft"])
        XCTAssertEqual(try coreValue("SELECT json_extract(payload_json, '$.status') FROM send_requests WHERE id = '\(requestID)'"), "cancelled")
        XCTAssertNil(try coreValue("SELECT id FROM drafts WHERE id = '\(draftID)'"))
    }

    func testWithTheServiceUnreachableNothingIsSavedOrReported() async throws {
        channel.failsWith = PlainpostServiceClientError.serviceUnavailable
        let body = root.appendingPathComponent("body.txt")
        try "Hello".write(to: body, atomically: true, encoding: .utf8)
        let output = CLIRouteOutput()
        let status = try await cli(output).run([
            "send", "request", "--account", account.id.rawValue, "--to", "alice@example.test", "--subject", "Down",
            "--body-file", body.path, "--db-path", databasePath, "--json",
        ])
        XCTAssertEqual(status, 1)
        XCTAssertTrue(output.lines.joined().contains(#""code":"SERVICE_UNAVAILABLE""#), output.lines.joined())
        XCTAssertTrue(output.lines.joined().contains("Plainpost Service isn't reachable, so nothing was changed."))
        XCTAssertFalse(output.lines.joined().contains(#""request_id""#))
        XCTAssertEqual(try coreValue("SELECT CAST(COUNT(*) AS TEXT) FROM drafts"), "0")
        XCTAssertEqual(try coreValue("SELECT CAST(COUNT(*) AS TEXT) FROM send_requests"), "0")
    }

    /// The other clients' capabilities don't get the core route: the listener's check the channel applies. The
    /// browser extension's native host has it for its one admission, its signed PerformAction (#48).
    func testOnlyTheAppTheCLIAndTheBrowserHostMaySendCoreRequests() {
        for capability in PlainpostClientCapability.allCases {
            XCTAssertEqual(
                PlainpostClientValidator.permits(.performCoreRequest, for: capability),
                capability == .app || capability == .cli || capability == .browserHost,
                capability.rawValue
            )
        }
    }
}

/// The listener's end of the core channel for a `.cli` client: the capability check, the admit-list, then the
/// writer core's raw round trip.
final class CLICoreChannel: PlainpostCoreRequestChannel, @unchecked Sendable {
    let core: PlainpostCore
    private let lock = NSLock()
    private var recorded: [String] = []
    var failsWith: (any Error)?

    init(core: PlainpostCore) { self.core = core }

    var kinds: [String] { lock.withLock { recorded } }
    func reset() { lock.withLock { recorded = [] } }

    private func admit(_ envelope: Data, submit: Bool) throws {
        if let failsWith { throw failsWith }
        guard PlainpostClientValidator.permits(.performCoreRequest, for: .cli) else {
            throw PlainpostServiceClientError.clientUnauthorized
        }
        let request: CoreAPIV1.Request
        do {
            request = try PlainpostCoreRequestPolicy.admit(envelope, mode: submit ? .submit : .call)
        } catch {
            throw PlainpostServiceClientError.invalidRequest
        }
        let kind = PlainpostCoreRequestPolicy.kind(of: request)
        lock.withLock { recorded.append(kind) }
    }

    func performCoreRequestBlocking(_ envelope: Data) throws -> Data {
        try admit(envelope, submit: false)
        return try core.callRaw(envelope)
    }

    func performCoreRequest(_ envelope: Data, submit: Bool) async throws -> Data {
        try admit(envelope, submit: submit)
        guard submit else { return try core.callRaw(envelope) }
        return try JSONEncoder().encode(try await core.submitRaw(envelope))
    }
}

/// The CLI's XPC client for everything but drafts and send requests: these tests send it nothing.
struct CLIRouteUnusedServiceClient: PlainpostServiceClientProtocol {
    func status() async throws -> PlainpostVaultStatus { throw PlainpostServiceClientError.serviceUnavailable }
    func unlock(reason: String) async throws { throw PlainpostServiceClientError.serviceUnavailable }
    func lock() async throws { throw PlainpostServiceClientError.serviceUnavailable }
    func syncDraftToServer(draftID: String, mailbox: String) async throws -> PlainpostDraftSyncResult {
        throw PlainpostServiceClientError.serviceUnavailable
    }
    func perform(_ operation: PlainpostForegroundOperation) async throws -> PlainpostForegroundOperationResult {
        throw PlainpostServiceClientError.serviceUnavailable
    }
}

final class CLIRouteOutput: @unchecked Sendable {
    private let lock = NSLock()
    private var captured: [String] = []
    var lines: [String] { lock.withLock { captured } }
    func write(_ value: String) { lock.withLock { captured.append(value) } }
}

final class CLIRouteLines: @unchecked Sendable {
    private let lock = NSLock()
    private var remaining: [String]
    init(_ lines: [String]) { remaining = lines }
    func next() -> String? { lock.withLock { remaining.isEmpty ? nil : remaining.removeFirst() } }
}
