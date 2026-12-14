import Foundation
import GRDB
import XCTest
import PlainpostCore
import PlainpostCoreBridge
import PlainpostCoreNodeStore
import PlainpostCoreTestSupport
import PlainpostDB
import PlainpostServiceIPC
import PlainpostTestSupport
@testable import PlainpostCLI

/// P5-cli (R4-follow 2): the CLI's read commands and their MCP tools read the installed store, through a reader core
/// on its core file, never a fixture. The store is a fixture account's, seeded into a real writer core's file; the
/// "service" is the listener's admission for a `.cli` client in front of that writer core (`CLICoreChannel`), so a
/// draft for the account `account list` reports is saved end to end.
final class PlainpostCLICoreReadTests: XCTestCase {
    private var world: CLIReadFixtureWorld!
    private var channel: CLICoreChannel!
    private var databasePath: String { world.databaseURL.path }

    override func setUpWithError() throws {
        world = try CLIReadFixtureWorld()
        channel = CLICoreChannel(core: world.writer)
        CoreServiceClient.installAppWriter(channel: channel, coreDirectory: world.coreDirectory)
    }

    override func tearDownWithError() throws {
        if let world { CoreServiceClient.uninstallAppWriter(coreDirectory: world.coreDirectory) }
        world?.close()
    }

    private func cli(_ output: CLIRouteOutput, mcp lines: [String] = []) -> PlainpostCLI {
        let input = CLIRouteLines(lines)
        let databasePath = databasePath
        return PlainpostCLI(
            serviceClient: CLIRouteUnusedServiceClient(), stdout: output.write, stderr: output.write,
            mcpReadLine: input.next,
            mailStoreOpener: PlainpostCLIMailStoreOpener { path in
                XCTAssertEqual(path, databasePath)
                let store = try SQLiteMailStore(path: path)
                try store.migrate(splitsStore: false)
                return store
            }, mcpApproval: MCPTestApproval()
        )
    }

    /// Runs a command; its whole JSON reply.
    private func run(_ arguments: [String], path: String? = nil) async throws -> [String: Any] {
        let output = CLIRouteOutput()
        _ = try await cli(output).run(arguments + ["--db-path", path ?? databasePath, "--json"])
        let line = try XCTUnwrap(output.lines.last, "no output")
        return try XCTUnwrap(JSONSerialization.jsonObject(with: Data(line.utf8)) as? [String: Any], line)
    }

    private func value<T>(_ arguments: [String], _ key: String, as _: T.Type) async throws -> T {
        let reply = try await data(arguments)
        return try XCTUnwrap(reply[key] as? T, "\(arguments): \(reply)")
    }

    private func data(_ arguments: [String]) async throws -> [String: Any] {
        let reply = try await run(arguments)
        XCTAssertEqual(reply["ok"] as? Bool, true, "\(arguments): \(reply)")
        return try XCTUnwrap(reply["data"] as? [String: Any], "\(arguments): \(reply)")
    }

    /// One MCP session's replies, in order.
    private func mcp(_ requests: [String], path: String? = nil) async throws -> [[String: Any]] {
        let output = CLIRouteOutput()
        _ = try await cli(output, mcp: requests).run(["mcp", "serve", "--db-path", path ?? databasePath])
        XCTAssertEqual(output.lines.count, requests.count, output.lines.joined())
        return try output.lines.map { try XCTUnwrap(JSONSerialization.jsonObject(with: Data($0.utf8)) as? [String: Any]) }
    }

    private static func call(_ id: Int, _ tool: String, _ arguments: [String: Any] = [:]) -> String {
        let request: [String: Any] = [
            "jsonrpc": "2.0", "id": id, "method": "tools/call", "params": ["name": tool, "arguments": arguments],
        ]
        return String(decoding: try! JSONSerialization.data(withJSONObject: request), as: UTF8.self)
    }

    private static func structured(_ reply: [String: Any]) throws -> [String: Any] {
        let result = try XCTUnwrap(reply["result"] as? [String: Any], "\(reply)")
        return try XCTUnwrap(result["structuredContent"] as? [String: Any], "\(reply)")
    }

    private static func same(_ lhs: [String: Any], _ rhs: [String: Any]) -> Bool {
        NSDictionary(dictionary: lhs).isEqual(to: rhs)
    }

    // MARK: The gate

    func testAccountListGivesTheRealAccountAndADraftForItIsSavedEndToEnd() async throws {
        let accounts = try await value(["account", "list"], "accounts", as: [[String: Any]].self)
        XCTAssertEqual(accounts.map { $0["id"] as? String }, [CLIReadFixtureWorld.accountID.rawValue])
        XCTAssertEqual(accounts.first?["email"] as? String, CLIReadFixtureWorld.email)
        let accountID = try XCTUnwrap(accounts.first?["id"] as? String)

        let body = world.root.appendingPathComponent("body.txt")
        try "Noon it is.".write(to: body, atomically: true, encoding: .utf8)
        let draft = try await data([
            "draft", "create", "--account", accountID, "--to", "alice@example.test", "--subject", "Lunch",
            "--body-file", body.path,
        ])
        let draftID = try XCTUnwrap(draft["draft_id"] as? String)
        XCTAssertEqual(channel.kinds, ["SaveDraft"])
        var configuration = Configuration()
        configuration.readonly = true
        let payload = try await DatabaseQueue(path: world.coreFile.path, configuration: configuration).read {
            try String.fetchOne($0, sql: "SELECT payload_json FROM drafts WHERE id = ?", arguments: [draftID])
        }
        let saved = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(try XCTUnwrap(payload).utf8)) as? [String: Any])
        XCTAssertEqual(saved["subject"] as? String, "Lunch")
        XCTAssertTrue("\(saved)".contains(accountID), "\(saved)")
    }

    func testReadCommandsReadTheStoreThroughTheCore() async throws {
        let mailboxes = try await value(["mailbox", "list"], "mailboxes", as: [[String: Any]].self)
        XCTAssertEqual(mailboxes.map { $0["path"] as? String }, ["INBOX"])
        XCTAssertEqual(mailboxes.first?["account_id"] as? String, CLIReadFixtureWorld.accountID.rawValue)
        let other = try await value(["mailbox", "list", "--account", "acc_other"], "mailboxes", as: [Any].self)
        XCTAssertTrue(other.isEmpty)

        let headers = try await value(["mail", "read", CLIReadFixtureWorld.firstMessageID.rawValue], "message", as: [String: Any].self)
        XCTAssertEqual(headers["subject"] as? String, CLIReadFixtureWorld.subject)
        XCTAssertEqual((headers["headers"] as? [String: Any])?["from"] as? String, "alice@example.test")
        XCTAssertNil(headers["body"])
        let body = try await value(["mail", "read", CLIReadFixtureWorld.firstMessageID.rawValue, "--include", "body"], "message", as: [String: Any].self)
        XCTAssertEqual(body["body"] as? String, CLIReadFixtureWorld.body)
        // The person at the terminal reads the attachments' list (an MCP client doesn't, agent-actions slice 7).
        let attachments = try await value(["mail", "read", CLIReadFixtureWorld.firstMessageID.rawValue, "--include", "attachments"], "message", as: [String: Any].self)
        XCTAssertEqual((attachments["attachments"] as? [Any])?.count, 0)

        let thread = try await value(["mail", "thread", world.threadID.rawValue], "thread", as: [String: Any].self)
        XCTAssertEqual(thread["message_ids"] as? [String], [CLIReadFixtureWorld.firstMessageID.rawValue, CLIReadFixtureWorld.replyMessageID.rawValue])
        XCTAssertEqual(thread["subject"] as? String, CLIReadFixtureWorld.subject)

        let all = try await data(["smart-inbox", "show"])
        XCTAssertEqual(
            (all["messages"] as? [[String: Any]])?.map { $0["id"] as? String },
            [CLIReadFixtureWorld.newsletterID, CLIReadFixtureWorld.replyMessageID, CLIReadFixtureWorld.firstMessageID].map(\.rawValue),
            "newest first"
        )
        let newsletters = try await data(["smart-inbox", "show", "--category", "newsletter", "--limit", "5"])
        XCTAssertEqual((newsletters["messages"] as? [[String: Any]])?.map { $0["id"] as? String }, [CLIReadFixtureWorld.newsletterID.rawValue])
        XCTAssertEqual(newsletters["category"] as? String, "newsletter")
        let limited = try await data(["smart-inbox", "show", "--limit", "1"])
        XCTAssertEqual((limited["messages"] as? [Any])?.count, 1)
        XCTAssertEqual(limited["total"] as? Int, 3)

        let labels = try await value(["label", "list"], "labels", as: [[String: Any]].self)
        // The account's own label beside the built-in ones every store has.
        let travel = try XCTUnwrap(labels.first { $0["id"] as? String == CLIReadFixtureWorld.labelID }, "\(labels)")
        XCTAssertEqual(travel["title"] as? String, "Travel")
        XCTAssertEqual(travel["account_id"] as? String, CLIReadFixtureWorld.accountID.rawValue)
        XCTAssertTrue(labels.contains { ($0["id"] as? String)?.hasPrefix("builtin.") == true })
        let elsewhere = try await value(["label", "list", "--account", "acc_other"], "labels", as: [[String: Any]].self)
        XCTAssertFalse(elsewhere.contains { $0["id"] as? String == CLIReadFixtureWorld.labelID }, "another account's labels")

        // What isn't there is reported as such.
        for (arguments, code) in [
            (["mail", "read", "msg_missing"], "MESSAGE_NOT_FOUND"),
            (["mail", "thread", "thr_missing"], "THREAD_NOT_FOUND"),
            (["smart-inbox", "show", "--category", "nonsense"], "VALIDATION_FAILED"),
            (["smart-inbox", "show", "--limit", "0"], "VALIDATION_FAILED"),
        ] {
            let reply = try await run(arguments)
            XCTAssertEqual(reply["ok"] as? Bool, false, "\(arguments)")
            XCTAssertEqual((reply["error"] as? [String: Any])?["code"] as? String, code, "\(arguments): \(reply)")
        }
    }

    func testMCPReadToolsMirrorTheCommands() async throws {
        let message = CLIReadFixtureWorld.firstMessageID.rawValue
        let thread = world.threadID.rawValue
        let pairs: [(command: [String], tool: String, arguments: [String: Any])] = [
            (["account", "list"], "email.list_accounts", [:]),
            (["mailbox", "list"], "email.list_mailboxes", [:]),
            (["mailbox", "list", "--account", CLIReadFixtureWorld.accountID.rawValue], "email.list_mailboxes",
             ["account_id": CLIReadFixtureWorld.accountID.rawValue]),
            (["mail", "read", message], "email.read", ["message_id": message]),
            (["mail", "read", message, "--include", "body"], "email.read", ["message_id": message, "include": "body"]),
            (["mail", "thread", thread], "email.read_thread", ["thread_id": thread]),
            (["smart-inbox", "show"], "email.smart_inbox", [:]),
            (["smart-inbox", "show", "--category", "personal", "--limit", "1"], "email.smart_inbox",
             ["category": "personal", "limit": 1]),
            (["label", "list"], "email.list_labels", [:]),
        ]
        let replies = try await mcp(pairs.enumerated().map { Self.call($0.offset + 1, $0.element.tool, $0.element.arguments) })
        for (pair, reply) in zip(pairs, replies) {
            let command = try await data(pair.command)
            let tool = try Self.structured(reply)
            XCTAssertTrue(Self.same(command, tool), "\(pair.command) vs \(pair.tool): \(command) / \(tool)")
        }

        // An attachment list is the person's at the terminal, never an MCP client's (agent-actions slice 7).
        let attachments = try await mcp([Self.call(1, "email.read", ["message_id": message, "include": "attachments"])])
        let refusal = try XCTUnwrap(attachments[0]["error"] as? [String: Any], "\(attachments)")
        XCTAssertEqual((refusal["data"] as? [String: Any])?["code"] as? String, "PERMISSION_DENIED")
        XCTAssertEqual(refusal["message"] as? String, "Actor is not allowed to read attachments.")
        let command = try await value(["mail", "read", message, "--include", "attachments"], "message", as: [String: Any].self)
        XCTAssertEqual((command["attachments"] as? [Any])?.count, 0)

        let missing = try await mcp([
            Self.call(1, "email.read", ["message_id": "msg_missing"]),
            Self.call(2, "email.read_thread", ["thread_id": "thr_missing"]),
            Self.call(3, "email.read", [:]),
        ])
        XCTAssertEqual(((missing[0]["error"] as? [String: Any])?["data"] as? [String: Any])?["code"] as? String, "MESSAGE_NOT_FOUND")
        XCTAssertEqual(((missing[1]["error"] as? [String: Any])?["data"] as? [String: Any])?["code"] as? String, "THREAD_NOT_FOUND")
        XCTAssertEqual((missing[2]["error"] as? [String: Any])?["code"] as? Int, -32602)
    }

    func testMCPResourcesReadTheStore() async throws {
        let message = CLIReadFixtureWorld.firstMessageID.rawValue
        let replies = try await mcp([
            #"{"jsonrpc":"2.0","id":1,"method":"resources/list","params":{}}"#,
            #"{"jsonrpc":"2.0","id":2,"method":"resources/read","params":{"uri":"email://message/\#(message)"}}"#,
            #"{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"email://thread/\#(world.threadID.rawValue)"}}"#,
            #"{"jsonrpc":"2.0","id":4,"method":"resources/read","params":{"uri":"email://smart-inbox"}}"#,
            #"{"jsonrpc":"2.0","id":5,"method":"resources/read","params":{"uri":"email://message/msg_missing"}}"#,
            #"{"jsonrpc":"2.0","id":6,"method":"resources/read","params":{"uri":"email://draft/drf_missing"}}"#,
        ])
        let resources = try XCTUnwrap((replies[0]["result"] as? [String: Any])?["resources"] as? [[String: Any]])
        let uris = Set(resources.compactMap { $0["uri"] as? String })
        XCTAssertTrue(uris.isSuperset(of: ["email://smart-inbox", "email://message/\(message)", "email://thread/\(world.threadID.rawValue)"]), "\(uris)")
        XCTAssertFalse(uris.contains { $0.contains("drf_reply_1") || $0.contains("srq_drf_reply_1") }, "no fixture resources")
        XCTAssertEqual(try Self.structured(replies[1])["body"] as? String, CLIReadFixtureWorld.body)
        XCTAssertEqual((try Self.structured(replies[2])["thread"] as? [String: Any])?["id"] as? String, world.threadID.rawValue)
        XCTAssertEqual(((try Self.structured(replies[3])["smart_inbox"] as? [String: Any])?["messages"] as? [Any])?.count, 3)
        XCTAssertEqual((replies[4]["error"] as? [String: Any])?["code"] as? Int, -32002)
        XCTAssertEqual((replies[5]["error"] as? [String: Any])?["code"] as? Int, -32002)
    }

    /// No installed store, or a database with no core file beside it: every read command and tool refuses, and
    /// nothing is created.
    func testReadsRefuseWithoutAStoreOrACoreFile() async throws {
        let empty = SQLiteTestFiles.directory("cli-read-none")
        defer { try? FileManager.default.removeItem(at: empty) }
        let noStore = empty.appendingPathComponent("Plainpost.sqlite").path
        // A database with no core file beside it (`Core/core-mail.sqlite`): an app DB the service never set up.
        let bare = SQLiteTestFiles.directory("cli-read-bare")
        defer { try? FileManager.default.removeItem(at: bare) }
        let bareDatabase = bare.appendingPathComponent("Plainpost.sqlite").path
        try await DatabaseQueue(path: bareDatabase).write { try $0.execute(sql: "CREATE TABLE accounts (id TEXT PRIMARY KEY)") }

        let commands: [[String]] = [
            ["account", "list"], ["mailbox", "list"], ["mail", "read", "m"], ["mail", "thread", "t"],
            ["smart-inbox", "show"], ["label", "list"],
        ]
        let tools = ["email.list_accounts", "email.list_mailboxes", "email.read", "email.read_thread", "email.smart_inbox",
                     "email.list_labels"]
        for path in [noStore, bareDatabase] {
            for command in commands {
                let reply = try await run(command, path: path)
                XCTAssertEqual(reply["ok"] as? Bool, false, "\(command)")
                XCTAssertEqual((reply["error"] as? [String: Any])?["code"] as? String, "MAIL_UNAVAILABLE", "\(command): \(reply)")
            }
            let replies = try await mcp(tools.enumerated().map {
                Self.call($0.offset + 1, $0.element, ["message_id": "m", "thread_id": "t"])
            } + [#"{"jsonrpc":"2.0","id":9,"method":"resources/list"}"#], path: path)
            for reply in replies {
                let error = try XCTUnwrap(reply["error"] as? [String: Any], "\(reply)")
                XCTAssertEqual(error["code"] as? Int, -32003)
                XCTAssertEqual((error["data"] as? [String: Any])?["code"] as? String, "MAIL_UNAVAILABLE", "\(reply)")
            }
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: noStore), "a read creates no store")
        XCTAssertFalse(FileManager.default.fileExists(atPath: bare.appendingPathComponent("Core").path), "nor a core file")
        XCTAssertEqual(channel.kinds, [], "a read asks the service for nothing")
    }
}
