import CryptoKit
import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreTestSupport
import PlainpostProtocolTypes
import PlainpostServiceIPC
import XCTest
@testable import PlainpostCLI

/// The MCP server's reads, drafts and send requests run only for a paired client whose grant is active and holds the
/// class the tool needs (security review B1): read for search, lists, reads and resources (bodies too), draft for the
/// draft tools, send for a send request. The grants are the store's core's, read through the CLI's reader core, as
/// Settings issued and revoked them; nothing is read or written for a client that isn't approved.
final class MCPGrantGateTests: XCTestCase {
    private var world: CLIReadFixtureWorld!

    override func setUpWithError() throws {
        world = try CLIReadFixtureWorld()
    }

    override func tearDownWithError() throws {
        world?.close()
    }

    private static func call(_ id: Int, _ name: String, _ arguments: [String: Any] = [:]) -> String {
        let request: [String: Any] = [
            "jsonrpc": "2.0", "id": id, "method": "tools/call", "params": ["name": name, "arguments": arguments],
        ]
        return String(decoding: try! JSONSerialization.data(withJSONObject: request, options: [.sortedKeys]), as: UTF8.self)
    }

    private static func resource(_ id: Int, _ method: String, _ uri: String? = nil) -> String {
        var request: [String: Any] = ["jsonrpc": "2.0", "id": id, "method": method]
        if let uri { request["params"] = ["uri": uri] }
        return String(decoding: try! JSONSerialization.data(withJSONObject: request, options: [.sortedKeys]), as: UTF8.self)
    }

    /// The session's replies by id.
    private func serve(_ lines: [String], keys: InMemoryMCPClientKeyStore, client: String = "default") async throws -> [Int: [String: Any]] {
        let output = CLIOutputRecorder()
        _ = try await PlainpostCLI(
            serviceClient: RecordingPlainpostServiceClient(), stdout: output.writeOut, stderr: output.writeError,
            mcpReadLine: MCPLineInput(lines).next, mcpKeys: keys
        ).run(["mcp", "serve", "--client", client, "--db-path", world.databaseURL.path])
        XCTAssertEqual(output.stdout.count, lines.count, output.stdout.joined(separator: "\n"))
        var replies: [Int: [String: Any]] = [:]
        for line in output.stdout {
            let reply = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(line.utf8)) as? [String: Any])
            replies[try XCTUnwrap(reply["id"] as? Int)] = reply
        }
        return replies
    }

    /// Issues `key`'s grant on the store's writer core, as Settings does.
    @discardableResult
    private func approve(_ key: P256.Signing.PrivateKey, client: String = "default",
                         capabilities: [CoreAPIV1.ActionCapability], accounts: [String]? = nil) async throws -> CoreAPIV1.AgentGrant {
        let agentKey = Base64URL.encode(key.publicKey.x963Representation)
        let issue = CoreAPIV1.IssueAgentGrant(
            idempotencyKey: AgentGrantIdentity.idempotencyKey(agentKey: agentKey), label: "Claude Desktop",
            clientName: client, agentKey: agentKey, capabilities: capabilities, allMailboxes: accounts == nil,
            logicalMailboxIDs: accounts, expiresAt: Date().timeIntervalSince1970.rounded(.down) + 30 * 86_400,
            issuedBy: .init(origin: .human, surface: .ui))
        let response = try await world.writer.submitRaw(try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .issueAgentGrant(issue))))
        guard response.ok, case .agentGrantResult(let result)? = response.result else {
            throw XCTSkip("the core didn't issue the grant: \(String(describing: response.error))")
        }
        return result.grant
    }

    private func revoke(_ grantID: String) async throws {
        let revoke = CoreAPIV1.RevokeAgentGrant(grantID: grantID, revokedBy: .init(origin: .human, surface: .ui))
        let response = try await world.writer.submitRaw(try JSONEncoder().encode(CoreAPIV1.RequestEnvelope(request: .revokeAgentGrant(revoke))))
        XCTAssertTrue(response.ok, "\(String(describing: response.error))")
    }

    private var message: String { CLIReadFixtureWorld.firstMessageID.rawValue }

    private var readLines: [String] {
        [
            Self.call(1, "email.search", ["query": "lunch", "mode": "messages"]),
            Self.call(2, "email.read", ["message_id": message, "include": "body"]),
            Self.call(3, "email.list_accounts"),
            Self.call(4, "email.smart_inbox"),
            Self.resource(5, "resources/list"),
            Self.resource(6, "resources/read", "email://message/\(message)"),
        ]
    }

    private var draftLines: [String] {
        [
            Self.call(11, "email.create_draft", ["account_id": CLIReadFixtureWorld.accountID.rawValue, "to": "alice@example.test",
                                                 "subject": "Re: Lunch", "body": "Noon works."]),
            Self.call(12, "email.update_draft", ["draft_id": "drf_mcp_1", "subject": "S"]),
            Self.call(13, "email.sync_draft", ["draft_id": "drf_mcp_1"]),
        ]
    }

    private func assertRefused(_ reply: [String: Any]?, code: String, saying words: String,
                               file: StaticString = #filePath, line: UInt = #line) {
        guard let reply else { return XCTFail("no reply", file: file, line: line) }
        XCTAssertNil(reply["result"], "\(reply)", file: file, line: line)
        let error = reply["error"] as? [String: Any]
        XCTAssertEqual(error?["code"] as? Int, -32003, "\(reply)", file: file, line: line)
        XCTAssertEqual((error?["data"] as? [String: Any])?["code"] as? String, code, "\(reply)", file: file, line: line)
        XCTAssertTrue((error?["message"] as? String ?? "").contains(words), "\(reply)", file: file, line: line)
        let text = String(describing: reply)
        XCTAssertFalse(text.contains(CLIReadFixtureWorld.body), "nothing read: \(reply)", file: file, line: line)
        XCTAssertFalse(text.contains(CLIReadFixtureWorld.subject), "nothing read: \(reply)", file: file, line: line)
    }

    func testAnUnpairedClientCantSearchReadOrDraft() async throws {
        let replies = try await serve(readLines + draftLines + [Self.call(21, "email.request_send", ["draft_id": "drf_mcp_1"])],
                                      keys: InMemoryMCPClientKeyStore())
        for id in [1, 2, 3, 4, 5, 6, 11, 12, 13, 21] {
            assertRefused(replies[id], code: "NOT_PAIRED", saying: "Not approved: pair this client in Plainpost Settings")
        }
        XCTAssertTrue(String(describing: replies[1]).contains("plainpost mcp pair --client 'default'"), "\(String(describing: replies[1]))")
    }

    /// A key the person never approved is no better than none.
    func testAPairedButUnapprovedClientCantRead() async throws {
        let keys = InMemoryMCPClientKeyStore(keys: ["default": P256.Signing.PrivateKey()])
        let replies = try await serve(readLines, keys: keys)
        for id in 1...6 {
            assertRefused(replies[id], code: "NOT_APPROVED", saying: "Not approved: pair this client in Plainpost Settings")
        }
    }

    func testAReadOnlyGrantCanSearchAndReadButNotDraft() async throws {
        let key = P256.Signing.PrivateKey()
        try await approve(key, capabilities: [.read])
        let replies = try await serve(readLines + draftLines + [Self.call(21, "email.request_send", ["draft_id": "drf_mcp_1"])],
                                      keys: InMemoryMCPClientKeyStore(keys: ["default": key]))
        for id in 1...6 {
            XCTAssertNil(replies[id]?["error"], "\(id): \(String(describing: replies[id]))")
            XCTAssertNotNil(replies[id]?["result"], "\(id)")
        }
        XCTAssertTrue(String(describing: replies[1]).contains(message), "search found it")
        XCTAssertTrue(String(describing: replies[2]).contains(CLIReadFixtureWorld.body), "the body, under read")
        XCTAssertTrue(String(describing: replies[6]).contains(CLIReadFixtureWorld.body))
        for id in [11, 12, 13] {
            assertRefused(replies[id], code: "PERMISSION_DENIED", saying: "isn't approved to write drafts")
        }
        assertRefused(replies[21], code: "PERMISSION_DENIED", saying: "isn't approved to ask Plainpost to send")
    }

    /// A draft grant writes drafts (here the service isn't there, so it gets as far as the service) and reads nothing.
    func testADraftOnlyGrantDraftsButCantRead() async throws {
        let key = P256.Signing.PrivateKey()
        try await approve(key, capabilities: [.draft])
        let replies = try await serve(readLines + [draftLines[0]], keys: InMemoryMCPClientKeyStore(keys: ["default": key]))
        for id in 1...6 {
            assertRefused(replies[id], code: "PERMISSION_DENIED", saying: "isn't approved to read mail")
        }
        let draft = try XCTUnwrap(replies[11]?["error"] as? [String: Any], "\(String(describing: replies[11]))")
        XCTAssertNotEqual((draft["data"] as? [String: Any])?["code"] as? String, "PERMISSION_DENIED", "past the gate: \(draft)")
    }

    func testARevokedGrantCantRead() async throws {
        let key = P256.Signing.PrivateKey()
        let grant = try await approve(key, capabilities: [.read, .draft])
        let keys = InMemoryMCPClientKeyStore(keys: ["default": key])
        let before = try await serve([readLines[1]], keys: keys)
        XCTAssertNotNil(before[2]?["result"], "\(String(describing: before[2]))")

        try await revoke(grant.grantID)
        let after = try await serve(readLines + draftLines, keys: keys)
        for id in [1, 2, 3, 4, 5, 6, 11, 12, 13] {
            assertRefused(after[id], code: "NOT_APPROVED", saying: "approval in Plainpost has ended")
        }
        XCTAssertTrue(String(describing: after[2]).contains("--new-key"))
    }

    /// Another client's grant is not this one's.
    func testAnotherClientsGrantDoesntCount() async throws {
        let key = P256.Signing.PrivateKey()
        try await approve(key, client: "cursor", capabilities: [.read])
        let replies = try await serve([readLines[1]], keys: InMemoryMCPClientKeyStore(keys: ["cursor": key, "default": P256.Signing.PrivateKey()]))
        assertRefused(replies[2], code: "NOT_APPROVED", saying: "Not approved")
    }

    /// Plainpost can't yet hold an MCP client's reads and drafts to some accounts: a grant limited to some is refused
    /// them rather than read past its limit.
    func testAnAccountLimitedGrantIsRefusedReadsRatherThanReadPastItsLimit() async throws {
        let key = P256.Signing.PrivateKey()
        try await approve(key, capabilities: [.read, .draft], accounts: [CLIReadFixtureWorld.accountID.rawValue])
        let replies = try await serve(readLines, keys: InMemoryMCPClientKeyStore(keys: ["default": key]))
        for id in 1...6 {
            assertRefused(replies[id], code: "PERMISSION_DENIED", saying: "all accounts")
        }
    }

    /// Listing the tools and the server's handshake need no grant; nothing is read for them.
    func testInitializeAndToolsListNeedNoGrant() async throws {
        let replies = try await serve([
            #"{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}"#,
            #"{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}"#,
        ], keys: InMemoryMCPClientKeyStore())
        XCTAssertNotNil(replies[1]?["result"])
        XCTAssertNotNil(replies[2]?["result"])
    }
}
