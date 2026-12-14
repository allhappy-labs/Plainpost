import XCTest
import Darwin
import PlainpostCoreTestSupport
import PlainpostTestSupport
@testable import PlainpostCore

final class CLISurfaceTests: XCTestCase {
    func testCLISourceDoesNotRetainObsoleteAgentAIEnvironmentPolicies() throws {
        let repositoryRoot = URL(fileURLWithPath: FileManager.default.currentDirectoryPath, isDirectory: true)
        let sourceURL = repositoryRoot.appendingPathComponent("Sources/PlainpostCLI/PlainpostCLI.swift")

        XCTAssertTrue(
            FileManager.default.fileExists(atPath: sourceURL.path),
            "Expected CLI source file at \(sourceURL.path)"
        )
        let source = try String(contentsOf: sourceURL, encoding: .utf8)

        XCTAssertFalse(source.contains("PLAINPOST_AGENT_USE_AI_"))
        // The environment's agent permissions are gone (agent-actions slice 7): an MCP client's changes are the
        // grant's the person approves in Plainpost, never a switch in the process's environment.
        XCTAssertFalse(source.contains("PLAINPOST_AGENT_"))
    }

    /// The CLI has no fixture store (P5-cli): its read commands read the installed store through the core, its
    /// drafts, send requests and batches are the service's (`PlainpostCLIRoutingTests` pins the routes).
    func testCLISourcesHaveNoFixtureStore() throws {
        let repositoryRoot = URL(fileURLWithPath: FileManager.default.currentDirectoryPath, isDirectory: true)
        let directory = repositoryRoot.appendingPathComponent("Sources/PlainpostCLI")
        let files = try FileManager.default.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil)
            .filter { $0.pathExtension == "swift" }
        XCTAssertFalse(files.isEmpty)
        for file in files {
            let source = try String(contentsOf: file, encoding: .utf8)
            for fixture in ["InMemoryMailStore", "seededForStage0", "fixtureStore", "PlainpostCLISeed", "drf_reply_1",
                            "SmartInboxBatchService("] {
                XCTAssertFalse(source.contains(fixture), "\(file.lastPathComponent): \(fixture)")
            }
        }
    }

    func testPlainpostCLISurfaceDoesNotExposeUnsafeSendCommands() {
        let surface = PlainpostCLICommandSurface.availableCommands

        XCTAssertTrue(surface.contains("send request"))
        XCTAssertTrue(surface.contains("send status"))
        XCTAssertTrue(surface.contains("smart-inbox batch"))
        XCTAssertFalse(surface.contains { $0.hasPrefix("ai ") })
        XCTAssertFalse(surface.contains("ai provider status"))
        XCTAssertFalse(surface.contains("send now"))
        XCTAssertFalse(surface.contains("send --yes"))
        XCTAssertFalse(surface.contains("approval approve"))
    }

    func testSendRequestHelpIsAvailableFromExecutable() throws {
        let output = try PlainpostCLIProcess.run(["send", "request", "--help"])

        XCTAssertTrue(output.contains("plainpost send request"))
        XCTAssertTrue(output.contains("requires local user approval"))
        XCTAssertFalse(output.contains("send now"))
    }

    func testCLIProcessTimesOutAndReapsAnUnresponsiveChild() throws {
        let startedAt = Date()
        let process = Process()
        process.executableURL = URL(fileURLWithPath: "/bin/sh")
        process.arguments = ["-c", "trap '' TERM; exec /usr/bin/tail -f /dev/null"]
        process.standardOutput = FileHandle.nullDevice
        process.standardError = FileHandle.nullDevice
        try process.run()
        let pid = process.processIdentifier

        XCTAssertThrowsError(
            try PlainpostProcessWaiter.waitForExit(process, timeout: 0.1)
        ) { error in
            XCTAssertTrue(error.localizedDescription.contains("timed out"), "\(error)")
        }
        XCTAssertLessThan(Date().timeIntervalSince(startedAt), 3)
        errno = 0
        XCTAssertEqual(Darwin.kill(pid, 0), -1)
        XCTAssertEqual(errno, ESRCH, "timed-out child still exists or was not reaped")
    }

    func testPlainpostServiceVersionOutputIsExact() throws {
        let result = try PlainpostServiceProcess.run(["--version"])

        XCTAssertEqual(result.status, 0, result.output)
        XCTAssertEqual(result.output, "PlainpostService 0.1.0\n")
    }

    func testPlainpostServiceRejectsHealthAndOtherModesWithEXUsage() throws {
        for arguments in [
            ["--health", "--json"],
            ["serve", "--stdio", "--json"],
            ["account", "list", "--json"],
        ] {
            let result = try PlainpostServiceProcess.run(arguments)

            XCTAssertEqual(
                result.status,
                64,
                "\(arguments): \(result.output)"
            )
            XCTAssertEqual(
                result.output,
                "PlainpostService supports only --xpc-service and --version.\n",
                "\(arguments)"
            )
        }
    }

    /// The executable reads an installed store (a fixture account's, its core file beside it) through a reader
    /// core of its own (`CLIReaderCore`, the hook `plainpost` installs).
    func testReadCommandsReadTheInstalledStoreThroughTheExecutablesReaderCore() throws {
        let world = try CLIReadFixtureWorld()
        defer { world.close() }
        let database = ["--db-path", world.databaseURL.path, "--json"]

        let accounts = try PlainpostCLIProcess.run(["account", "list"] + database)
        XCTAssertTrue(accounts.contains(#""ok":true"#), accounts)
        XCTAssertTrue(accounts.contains(#""id":"\#(CLIReadFixtureWorld.accountID.rawValue)""#), accounts)
        XCTAssertFalse(accounts.contains("me@example.com"), "no fixture account")
        XCTAssertFalse(accounts.localizedCaseInsensitiveContains("secret"))
        XCTAssertFalse(accounts.localizedCaseInsensitiveContains("password"))

        let mailboxes = try PlainpostCLIProcess.run(["mailbox", "list"] + database)
        XCTAssertTrue(mailboxes.contains(#""path":"INBOX""#), mailboxes)

        let read = try PlainpostCLIProcess.run(
            ["mail", "read", CLIReadFixtureWorld.firstMessageID.rawValue, "--include", "body"] + database
        )
        XCTAssertTrue(read.contains(#""body":"\#(CLIReadFixtureWorld.body)""#), read)

        let thread = try PlainpostCLIProcess.run(["mail", "thread", world.threadID.rawValue] + database)
        XCTAssertTrue(thread.contains(CLIReadFixtureWorld.replyMessageID.rawValue), thread)

        let smartInbox = try PlainpostCLIProcess.run(["smart-inbox", "show", "--category", "personal"] + database)
        XCTAssertTrue(smartInbox.contains(#""category":"personal""#), smartInbox)
        XCTAssertTrue(smartInbox.contains(#""subject":"\#(CLIReadFixtureWorld.subject)""#), smartInbox)

        let labels = try PlainpostCLIProcess.run(["label", "list"] + database)
        XCTAssertTrue(labels.contains(#""title":"Travel""#), labels)
    }

    /// Without an installed store the executable's reads refuse and create nothing.
    func testReadCommandsRefuseWithoutAnInstalledStore() throws {
        let support = SQLiteTestFiles.directory("cli-no-store")
        defer { try? FileManager.default.removeItem(at: support) }
        for command in [["account", "list"], ["mailbox", "list"], ["mail", "read", "m"], ["mail", "thread", "t"],
                        ["smart-inbox", "show"], ["label", "list"]] {
            let output = try PlainpostCLIProcess.run(
                command + ["--json"], environment: ["PLAINPOST_APPLICATION_SUPPORT_DIR": support.path]
            )
            XCTAssertTrue(output.contains(#""code":"MAIL_UNAVAILABLE""#), "\(command): \(output)")
        }
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: support.path), [])
    }

    func testMailSearchHelpDocumentsEveryRegisteredField() throws {
        let output = try PlainpostCLIProcess.run(["mail", "search", "--help"])

        XCTAssertTrue(output.contains("plainpost mail search QUERY"), output)
        for field in MailSearchFieldRegistry.all {
            XCTAssertTrue(output.contains("\(field.name):"), field.name)
            for example in field.examples {
                XCTAssertTrue(output.contains(example), example)
            }
        }
        XCTAssertTrue(output.contains("AND, OR, NOT, minus, and parentheses"), output)
        XCTAssertTrue(output.contains("Conversations are returned by default"), output)
        XCTAssertTrue(output.contains("next cursor"), output)
        XCTAssertTrue(output.contains("stale cursor"), output)
        XCTAssertTrue(output.contains("--account ACCOUNT_ID"), output)
        XCTAssertTrue(output.contains("--mailbox MAILBOX_ID"), output)
        XCTAssertTrue(output.contains("--mode conversations|messages"), output)
        XCTAssertTrue(output.contains("--limit 1...100"), output)
        XCTAssertTrue(output.contains("64 unique account IDs"), output)
        XCTAssertTrue(output.contains("256 unique mailbox IDs"), output)
        XCTAssertTrue(output.contains("256 UTF-8 bytes"), output)
    }

    func testMailSearchRejectsExcessAndLongScopesBeforeStartingService() throws {
        let tooManyAccounts = ["mail", "search", "project"] +
            (0 ... MailSearchScopeContract.maximumAccountCount).flatMap {
                ["--account", "account-\($0)"]
            } + ["--json"]
        let longID = String(
            repeating: "x",
            count: MailSearchScopeContract.maximumIdentifierUTF8Length + 1
        )

        for arguments in [
            tooManyAccounts,
            ["mail", "search", "project", "--mailbox", longID, "--json"],
        ] {
            let output = try PlainpostCLIProcess.run(
                arguments,
                environment: ["PLAINPOST_SERVICE_EXECUTABLE": "/missing/PlainpostService"]
            )
            XCTAssertTrue(output.contains(#""code":"VALIDATION_FAILED""#), output)
            XCTAssertFalse(output.contains("SERVICE_UNAVAILABLE"), output)
        }
    }

    func testMailSearchRemainsLocalWhenServiceExecutableIsMissing() throws {
        let applicationSupport = FileManager.default.temporaryDirectory
            .appendingPathComponent(UUID().uuidString, isDirectory: true)
        defer { try? FileManager.default.removeItem(at: applicationSupport) }
        let output = try PlainpostCLIProcess.run(
            ["mail", "search", "alice", "--json"],
            environment: [
                "PLAINPOST_APPLICATION_SUPPORT_DIR": applicationSupport.path,
                "PLAINPOST_SERVICE_EXECUTABLE": "/missing/PlainpostService",
                // A test store: its core file beside it, which the CLI's own reader core searches (P5-S2b).
                "PLAINPOST_TEST_CORE_STORES": "1",
            ]
        )

        XCTAssertTrue(output.contains(#""ok":true"#), output)
        XCTAssertTrue(output.contains(#""hits":[]"#), output)
        XCTAssertFalse(output.contains("msg_alice_1"), output)
        XCTAssertFalse(output.contains("SERVICE_UNAVAILABLE"), output)
    }

    /// Search runs in the core (P5-S2b): a database with no core file beside it (no service ever made one) has no
    /// mail to search, and the CLI says search is unavailable rather than answering from the app DB.
    func testMailSearchWithoutACoreFileIsUnavailable() throws {
        let applicationSupport = FileManager.default.temporaryDirectory
            .appendingPathComponent(UUID().uuidString, isDirectory: true)
        defer { try? FileManager.default.removeItem(at: applicationSupport) }
        let output = try PlainpostCLIProcess.run(
            ["mail", "search", "alice", "--json"],
            environment: [
                "PLAINPOST_APPLICATION_SUPPORT_DIR": applicationSupport.path,
                "PLAINPOST_SERVICE_EXECUTABLE": "/missing/PlainpostService",
                "PLAINPOST_TEST_CORE_STORES": "0",
            ]
        )

        XCTAssertTrue(output.contains(#""code":"SEARCH_UNAVAILABLE""#), output)
        XCTAssertFalse(output.contains("SERVICE_UNAVAILABLE"), output)
    }

    func testMailSearchAcceptsLeadingMinusQuerySyntax() throws {
        // Without its own data directory the CLI searches, and migrates, the person's real
        // database, competing for its write lock with a running service.
        let applicationSupport = FileManager.default.temporaryDirectory
            .appendingPathComponent(UUID().uuidString, isDirectory: true)
        defer { try? FileManager.default.removeItem(at: applicationSupport) }
        let output = try PlainpostCLIProcess.run(
            ["mail", "search", "-from:alice", "--json"],
            environment: [
                "PLAINPOST_APPLICATION_SUPPORT_DIR": applicationSupport.path,
                "PLAINPOST_SERVICE_EXECUTABLE": "/missing/PlainpostService",
                // A test store: its core file beside it, which the CLI's own reader core searches (P5-S2b).
                "PLAINPOST_TEST_CORE_STORES": "1",
            ]
        )

        XCTAssertTrue(output.contains(#""ok":true"#), output)
        XCTAssertFalse(output.contains(#""code":"VALIDATION_FAILED""#), output)
    }

    func testMailSearchRejectsOldQueryFlagAndUnknownOptions() throws {
        for arguments in [
            ["mail", "search", "--query", "alice", "--json"],
            ["mail", "search", "alice", "--unknown", "value", "--json"],
            ["mail", "search", "alice", "extra", "--json"],
            ["mail", "search", "alice", "--mode", "threads", "--json"],
            ["mail", "search", "alice", "--limit", "0", "--json"],
            ["mail", "search", "alice", "--limit", "101", "--json"],
            ["mail", "search", "alice", "--account"],
        ] {
            let output = try PlainpostCLIProcess.run(arguments)

            XCTAssertTrue(output.contains(#""code":"VALIDATION_FAILED""#), output)
        }
    }

    /// The person at the terminal reads a body and its attachments' list; the former `PLAINPOST_AGENT_*` switches in
    /// the environment change nothing (agent-actions slice 7).
    func testMailReadIgnoresTheRetiredAgentEnvironmentSwitches() throws {
        let world = try CLIReadFixtureWorld()
        defer { world.close() }
        let body = try PlainpostCLIProcess.run(
            ["mail", "read", CLIReadFixtureWorld.firstMessageID.rawValue, "--include", "body", "--db-path", world.databaseURL.path, "--json"],
            environment: ["PLAINPOST_AGENT_READ_BODY": "false"]
        )
        XCTAssertTrue(body.contains(#""ok":true"#), body)
        XCTAssertTrue(body.contains(CLIReadFixtureWorld.body), body)

        let attachments = try PlainpostCLIProcess.run(
            ["mail", "read", CLIReadFixtureWorld.firstMessageID.rawValue, "--include", "attachments", "--db-path", world.databaseURL.path, "--json"],
            environment: ["PLAINPOST_AGENT_READ_ATTACHMENTS": "false"]
        )
        XCTAssertTrue(attachments.contains(#""ok":true"#), attachments)
        XCTAssertTrue(attachments.contains(#""attachments""#), attachments)
        XCTAssertFalse(attachments.localizedCaseInsensitiveContains("password"))
    }

    /// The executable's own composition: no fixture store behind a batch or a draft. A batch without an account
    /// and a draft without Plainpost Service fail, reporting nothing done.
    func testBatchAndDraftNeverSucceedWithoutTheService() throws {
        let batch = try PlainpostCLIProcess.run([
            "smart-inbox", "batch",
            "newsletters",
            "--action", "archive-read",
            "--json"
        ])
        XCTAssertTrue(batch.contains(#""ok":false"#), batch)
        XCTAssertTrue(batch.contains(#""code":"VALIDATION_FAILED""#), batch)
        XCTAssertTrue(batch.contains("pass --account ACCOUNT_ID. Nothing was changed."), batch)
        XCTAssertFalse(batch.contains(#""affected_count""#))
        XCTAssertFalse(batch.contains("msg_newsletter_1"))

        let data = try TemporaryDataDirectory()
        defer { data.remove() }
        let bodyFile = try TemporaryBodyFile.write("Following up from the CLI.")
        let draft = try PlainpostCLIProcess.run([
            "draft", "create",
            "--account", "acc_personal",
            "--to", "alice@example.com",
            "--subject", "CLI Follow up",
            "--body-file", bodyFile.path,
            "--json"
        ], environment: data.environment)
        XCTAssertTrue(draft.contains(#""ok":false"#), draft)
        XCTAssertTrue(draft.contains(#""code":"SERVICE_UNAVAILABLE""#), draft)
        XCTAssertTrue(draft.contains("Plainpost Service isn't reachable, so nothing was changed."), draft)
        XCTAssertFalse(draft.contains(#""draft_id""#))
        XCTAssertFalse(data.hasDatabase)
    }

    func testSmartInboxBatchValidatesInputs() throws {
        let unsupportedAction = try PlainpostCLIProcess.run([
            "smart-inbox", "batch",
            "newsletters",
            "--action", "delete-all",
            "--json"
        ])
        XCTAssertTrue(unsupportedAction.contains(#""ok":false"#))
        XCTAssertTrue(unsupportedAction.contains(#""code":"VALIDATION_FAILED""#))
        XCTAssertTrue(unsupportedAction.contains("Unsupported Smart Inbox batch action."))

        let unsupportedCategory = try PlainpostCLIProcess.run([
            "smart-inbox", "batch",
            "pinned",
            "--action", "archive-read",
            "--json"
        ])
        XCTAssertTrue(unsupportedCategory.contains(#""ok":false"#))
        XCTAssertTrue(unsupportedCategory.contains(#""code":"VALIDATION_FAILED""#))
        XCTAssertTrue(unsupportedCategory.contains("Unsupported Smart Inbox category."))
    }

    /// Once the fixture said these succeeded and saved nothing; without the service they now fail.
    func testDraftUpdateAndDeleteFailWithoutTheServiceAndReportNothingSaved() throws {
        let data = try TemporaryDataDirectory()
        defer { data.remove() }
        let update = try PlainpostCLIProcess.run([
            "draft", "update",
            "drf_reply_1",
            "--subject", "Updated availability",
            "--body", "Updated local body.",
            "--json"
        ], environment: data.environment)
        XCTAssertTrue(update.contains(#""ok":false"#), update)
        XCTAssertTrue(update.contains(#""code":"SERVICE_UNAVAILABLE""#), update)
        XCTAssertFalse(update.contains(#""subject":"Updated availability""#))

        let delete = try PlainpostCLIProcess.run(["draft", "delete", "drf_reply_1", "--json"], environment: data.environment)
        XCTAssertTrue(delete.contains(#""ok":false"#), delete)
        XCTAssertTrue(delete.contains(#""code":"SERVICE_UNAVAILABLE""#), delete)
        XCTAssertFalse(delete.contains(#""status":"deleted""#))
        XCTAssertFalse(data.hasDatabase)
        XCTAssertFalse(update.localizedCaseInsensitiveContains("password"))
        XCTAssertFalse(delete.localizedCaseInsensitiveContains("secret"))
    }

    func testLabelAndRecategorizeNeverReportSuccessForTheInMemoryStore() throws {
        // Labels go to the service (none runs here); categories are unsupported. Neither may say ok.
        let add = try PlainpostCLIProcess.run(["label", "add", "msg_alice_1", "label-1", "--json"])
        XCTAssertTrue(add.contains(#""ok":false"#))
        XCTAssertFalse(add.contains(#""labels":"#))

        let recategorize = try PlainpostCLIProcess.run([
            "smart-inbox", "recategorize", "msg_alice_1", "--category", "support", "--json"
        ])
        XCTAssertTrue(recategorize.contains(#""ok":false"#))
        XCTAssertTrue(recategorize.contains(#""code":"UNSUPPORTED""#))
        XCTAssertFalse(recategorize.contains(#""category":"support""#))
    }

    func testFormerAICommandsUseUnsupportedCommandBehavior() throws {
        for command in [
            ["ai", "summarize-thread", "thr_alice_1", "--json"],
            ["ai", "draft-reply", "thr_alice_1", "--tone", "friendly", "--json"],
            ["ai", "semantic-search", "--query", "Tuesday", "--json"],
            ["ai", "ask", "--question", "What needs a reply?", "--json"],
            ["ai", "index", "status", "--json"],
            ["ai", "provider", "status", "--json"]
        ] {
            let output = try PlainpostCLIProcess.run(command)
            XCTAssertTrue(output.contains(#""code":"VALIDATION_FAILED""#))
            XCTAssertTrue(output.contains("Unsupported command."))
        }
    }

    func testMCPSchemaListsSafeToolsOnly() throws {
        let output = try PlainpostCLIProcess.run(["mcp", "serve", "--schema", "--json"])

        let envelope = try XCTUnwrap(
            JSONSerialization.jsonObject(with: Data(output.utf8)) as? [String: Any]
        )
        let data = try XCTUnwrap(envelope["data"] as? [String: Any])
        let tools = try XCTUnwrap(data["tools"] as? [[String: Any]])
        let search = try XCTUnwrap(tools.first { $0["name"] as? String == "email.search" })
        let schema = try XCTUnwrap(search["input_schema"] as? [String: Any])
        let properties = try XCTUnwrap(schema["properties"] as? [String: Any])

        XCTAssertTrue(output.contains(#""ok":true"#))
        XCTAssertTrue(output.contains(#""name":"email.search""#))
        XCTAssertFalse(output.contains("email.ai."))
        XCTAssertTrue(output.contains(#""name":"mail.archive""#))
        XCTAssertFalse(output.contains(#""name":"email.smart_inbox_batch""#))
        XCTAssertTrue(output.contains(#""name":"email.request_send""#))
        XCTAssertTrue(output.contains(#""annotations":{"destructiveHint":false,"idempotentHint":false,"openWorldHint":false,"readOnlyHint":true}"#))
        XCTAssertTrue(output.contains("This tool never sends email directly"))
        XCTAssertFalse(output.contains(#""email.send_now""#))
        XCTAssertFalse(output.contains(#""email.approve_send""#))
        XCTAssertFalse(output.localizedCaseInsensitiveContains("password"))
        XCTAssertFalse(output.localizedCaseInsensitiveContains("secret"))
        XCTAssertNil(schema["required"])
        XCTAssertEqual((schema["anyOf"] as? [[String: Any]])?.count, 3)
        XCTAssertEqual((properties["mode"] as? [String: Any])?["enum"] as? [String], ["conversations", "messages"])
        XCTAssertEqual((properties["limit"] as? [String: Any])?["maximum"] as? Int, 100)
        let description = try XCTUnwrap(search["description"] as? String)
        for field in MailSearchFieldRegistry.all {
            XCTAssertTrue(description.contains("\(field.name):"), field.name)
            for example in field.examples {
                XCTAssertTrue(description.contains(example), example)
            }
        }
        XCTAssertTrue(description.contains("next_cursor"))
    }

    func testMCPKeepsStdinWithoutConstructingCredentialDescriptors() throws {
        let request =
            #"{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}"#
            + "\n"
        let output = try PlainpostCLIProcess.run(
            ["mcp", "serve"],
            standardInput: request
        )

        XCTAssertTrue(
            output.contains(#""protocolVersion":"2024-11-05""#),
            output
        )
        XCTAssertFalse(
            output.localizedCaseInsensitiveContains("password"),
            output
        )
        XCTAssertFalse(
            output.localizedCaseInsensitiveContains("credential"),
            output
        )

        let repositoryRoot = URL(
            fileURLWithPath: FileManager.default.currentDirectoryPath,
            isDirectory: true
        )
        let source = try String(
            contentsOf: repositoryRoot.appendingPathComponent(
                "Sources/PlainpostCLI/PlainpostCLI.swift"
            ),
            encoding: .utf8
        )
        XCTAssertFalse(source.contains("PlainpostServiceBridge"))
        XCTAssertFalse(source.contains("runPlainpostService"))
        XCTAssertFalse(source.contains("Process()"))
        XCTAssertFalse(source.contains("standardInput ="))
    }

    /// The fixture once answered pending and cancelled for `srq_drf_reply_1` and persisted nothing. Without Plainpost
    /// Service every send-request command fails; direct send stays forbidden.
    func testSendRequestStatusAndCancelFailWithoutTheServiceAndNeverSend() throws {
        let data = try TemporaryDataDirectory()
        defer { data.remove() }
        let request = try PlainpostCLIProcess.run([
            "send", "request",
            "--draft", "drf_reply_1",
            "--agent", "codex",
            "--reason", "User asked me to reply",
            "--json"
        ], environment: data.environment)
        let status = try PlainpostCLIProcess.run(["send", "status", "srq_drf_reply_1", "--json"], environment: data.environment)
        let cancel = try PlainpostCLIProcess.run(["send", "cancel", "srq_drf_reply_1", "--json"], environment: data.environment)
        for output in [request, status, cancel] {
            XCTAssertTrue(output.contains(#""ok":false"#), output)
            XCTAssertTrue(output.contains(#""code":"SERVICE_UNAVAILABLE""#), output)
            XCTAssertTrue(output.contains("Plainpost Service isn't reachable"), output)
            XCTAssertFalse(output.contains(#""request_id""#), output)
            XCTAssertFalse(output.contains(#""status":"pending""#), output)
            XCTAssertFalse(output.contains(#""status":"cancelled""#), output)
        }
        XCTAssertTrue(request.contains("so nothing was changed"))
        XCTAssertTrue(cancel.contains("so nothing was changed"))
        XCTAssertFalse(data.hasDatabase)

        let forbidden = try PlainpostCLIProcess.run(["send", "now", "--json"])
        XCTAssertTrue(forbidden.contains(#""ok":false"#))
        XCTAssertTrue(forbidden.contains(#""code":"PERMISSION_DENIED""#))
        XCTAssertFalse(request.localizedCaseInsensitiveContains("password"))
        XCTAssertFalse(cancel.localizedCaseInsensitiveContains("secret"))
    }

    /// `--db-path` and `PLAINPOST_DATA_DIR` name the store the service writes; one Plainpost Service doesn't write
    /// (here a fresh path) is refused, and the CLI makes no database of its own there.
    func testADatabaseThePlainpostServiceDoesNotWriteIsRefusedNotWritten() throws {
        let data = try TemporaryDataDirectory()
        defer { data.remove() }
        let bodyFile = try TemporaryBodyFile.write("Durable send queue body.")
        let dbURL = data.directory.appendingPathComponent("explicit.sqlite")

        for environment in [[:], data.environment] {
            let extra = environment.isEmpty ? ["--db-path", dbURL.path] : []
            let draft = try PlainpostCLIProcess.run([
                "draft", "create",
                "--account", "acc_personal",
                "--to", "alice@example.com",
                "--subject", "Durable CLI Follow up",
                "--body-file", bodyFile.path,
                "--json"
            ] + extra, environment: environment)
            XCTAssertTrue(draft.contains(#""code":"SERVICE_UNAVAILABLE""#), draft)

            let request = try PlainpostCLIProcess.run([
                "send", "request",
                "--account", "acc_personal",
                "--to", "alice@example.com",
                "--subject", "Durable",
                "--body-file", bodyFile.path,
                "--agent", "codex",
                "--json"
            ] + extra, environment: environment)
            XCTAssertTrue(request.contains(#""code":"SERVICE_UNAVAILABLE""#), request)
            XCTAssertFalse(request.contains(#""status":"pending""#))
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: dbURL.path))
        XCTAssertFalse(data.hasDatabase)
    }
}

/// A data directory of the test's own, so the CLI never looks at the person's installed Plainpost store.
private struct TemporaryDataDirectory {
    let directory: URL

    init() throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-cli-data-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    var environment: [String: String] { ["PLAINPOST_DATA_DIR": directory.path] }

    var hasDatabase: Bool {
        FileManager.default.fileExists(atPath: directory.appendingPathComponent("Plainpost.sqlite").path)
    }

    func remove() {
        try? FileManager.default.removeItem(at: directory)
    }
}

private enum TemporaryBodyFile {
    static func write(_ body: String) throws -> URL {
        let url = FileManager.default.temporaryDirectory
            .appendingPathComponent("plainpost-cli-body-\(UUID().uuidString).txt")
        try body.write(to: url, atomically: true, encoding: .utf8)
        return url
    }
}

private enum PlainpostCLIProcess {
    static func run(
        _ arguments: [String],
        environment: [String: String] = [:],
        standardInput: String? = nil,
        executableURL: URL? = nil,
        timeout: TimeInterval = 45
    ) throws -> String {
        let process = Process()
        process.executableURL = executableURL ?? productsDirectory.appendingPathComponent("plainpost")
        process.arguments = arguments
        process.environment = ProcessInfo.processInfo.environment.merging(environment) { _, new in new }

        let outputPipe = Pipe()
        process.standardOutput = outputPipe
        process.standardError = outputPipe
        let inputPipe = standardInput.map { _ in Pipe() }
        process.standardInput = inputPipe
        try process.run()
        if let standardInput, let inputPipe {
            inputPipe.fileHandleForWriting.write(Data(standardInput.utf8))
            try inputPipe.fileHandleForWriting.close()
        }
        try PlainpostProcessWaiter.waitForExit(process, timeout: timeout)

        let data = outputPipe.fileHandleForReading.readDataToEndOfFile()
        return String(decoding: data, as: UTF8.self)
    }

    private static var productsDirectory: URL {
        for bundle in Bundle.allBundles where bundle.bundlePath.hasSuffix(".xctest") {
            return bundle.bundleURL.deletingLastPathComponent()
        }
        fatalError("could not find products directory")
    }
}

private enum PlainpostServiceProcess {
    struct Result {
        let status: Int32
        let output: String
    }

    static func run(_ arguments: [String]) throws -> Result {
        let executable = productsDirectory.appendingPathComponent("PlainpostService")
        let process = Process()
        process.executableURL = executable
        process.arguments = arguments
        process.environment = ProcessInfo.processInfo.environment

        let pipe = Pipe()
        process.standardOutput = pipe
        process.standardError = pipe
        try process.run()
        try PlainpostProcessWaiter.waitForExit(process, timeout: 15)

        let data = pipe.fileHandleForReading.readDataToEndOfFile()
        return Result(
            status: process.terminationStatus,
            output: String(decoding: data, as: UTF8.self)
        )
    }

    private static var productsDirectory: URL {
        for bundle in Bundle.allBundles where bundle.bundlePath.hasSuffix(".xctest") {
            return bundle.bundleURL.deletingLastPathComponent()
        }
        fatalError("could not find products directory")
    }
}

private enum PlainpostProcessWaiter {
    private enum TimeoutError: LocalizedError {
        case timedOut(pid_t)
        case failedToKill(pid_t)
        case failedToReap(pid_t)

        var errorDescription: String? {
            switch self {
            case .timedOut(let pid):
                "Process \(pid) timed out and was terminated."
            case .failedToKill(let pid):
                "Process \(pid) timed out and could not be killed."
            case .failedToReap(let pid):
                "Process \(pid) timed out and could not be reaped."
            }
        }
    }

    static func waitForExit(_ process: Process, timeout: TimeInterval) throws {
        // Polls instead of `waitUntilExit()`, which runs a run loop that can stop returning (issue #115).
        guard !process.exited(within: timeout) else { return }
        let pid = process.processIdentifier
        process.terminate()
        if !process.exited(within: 1) {
            if process.isRunning, Darwin.kill(pid, SIGKILL) != 0, errno != ESRCH {
                throw TimeoutError.failedToKill(pid)
            }
            guard process.exited(within: 1) else {
                throw TimeoutError.failedToReap(pid)
            }
        }
        throw TimeoutError.timedOut(pid)
    }
}
