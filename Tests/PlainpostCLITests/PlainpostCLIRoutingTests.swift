import Foundation
import XCTest
import PlainpostCore
@testable import PlainpostCLI
import PlainpostOperations
import PlainpostProtocolTypes
import PlainpostServiceIPC
import PlainpostDB

final class PlainpostCLIRoutingTests: XCTestCase {
    func testCredentialCommandUsesInjectedServiceWithoutSpawningExecutable() async throws {
        let client = RecordingPlainpostServiceClient()
        let output = CLIOutputRecorder()
        let cli = PlainpostCLI(
            serviceClient: client,
            stdout: output.writeOut,
            stderr: output.writeError
        )

        let status = try await cli.run([
            "account", "sync", "account-1", "--json",
        ])

        XCTAssertEqual(status, 0)
        let performedKinds = await client.performedKinds
        XCTAssertEqual(performedKinds, [.inboxSync])
        XCTAssertEqual(output.stderr, [])
        XCTAssertTrue(output.stdout.joined().contains(#""account":"account-1""#))
    }

    func testLockedCredentialCommandNeverRequestsForegroundAuthorization() async throws {
        let client = RecordingPlainpostServiceClient(performError: .vaultLocked)
        let output = CLIOutputRecorder()
        let cli = PlainpostCLI(
            serviceClient: client,
            stdout: output.writeOut,
            stderr: output.writeError
        )

        let status = try await cli.run([
            "account", "sync", "account-1", "--json",
        ])

        XCTAssertEqual(status, 1)
        let unlockReasons = await client.unlockReasons
        XCTAssertEqual(unlockReasons, [])
        XCTAssertTrue(output.stdout.joined().contains(#""code":"VAULT_LOCKED""#))
    }

    /// The CLI's mail changes are the person's `PerformAction`s on the core channel (agent-actions slice 8): with the
    /// service unreachable each fails closed, says so, and no typed service operation is tried instead.
    func testUnavailableServiceFailsClosedForEveryMailAction() async throws {
        let client = RecordingPlainpostServiceClient(performError: .serviceUnavailable)
        let channel = RecordingCoreChannel(answer: .channel(.serviceUnavailable))
        let output = CLIOutputRecorder()
        let cli = PlainpostCLI(
            serviceClient: client, stdout: output.writeOut, stderr: output.writeError, mcpReadLine: { nil }, coreChannel: channel
        )
        let commands: [[String]] = [
            ["mail", "mark-read", "msg_alice_1", "--json"],
            ["mail", "mark-unread", "msg_alice_1", "--json"],
            ["mail", "archive", "msg_alice_1", "--json"],
            ["mail", "delete", "msg_alice_1", "--json"],
            ["label", "add", "msg_alice_1", "label-a", "--json"],
            ["label", "remove", "msg_alice_1", "label-a", "--json"],
        ]
        for command in commands {
            let status = try await cli.run(command)
            XCTAssertEqual(status, 1, command.joined(separator: " "))
        }
        XCTAssertEqual(channel.sent.count, commands.count)
        let performedKinds = await client.performedKinds
        XCTAssertEqual(performedKinds, [])
        let printed = output.stdout.joined()
        XCTAssertEqual(output.stdout.filter { $0.contains(#""code":"SERVICE_UNAVAILABLE""#) }.count, commands.count, printed)
        XCTAssertFalse(printed.contains(#""ok":true"#))
    }

    func testVaultUnlockIsTheOnlyCLICommandThatRequestsForegroundAuthorization() async throws {
        let client = RecordingPlainpostServiceClient()
        let output = CLIOutputRecorder()
        let cli = PlainpostCLI(
            serviceClient: client,
            stdout: output.writeOut,
            stderr: output.writeError
        )

        _ = try await cli.run(["vault", "status", "--json"])
        _ = try await cli.run(["account", "sync", "account-1", "--json"])
        _ = try await cli.run(["vault", "unlock", "--json"])

        let unlockReasons = await client.unlockReasons
        XCTAssertEqual(unlockReasons, ["Unlock Plainpost for this service session"])
    }

    func testEveryCredentialCommandUsesAClosedTypedServiceOperation()
        async throws
    {
        let client = RecordingPlainpostServiceClient()
        let output = CLIOutputRecorder()
        let cli = PlainpostCLI(
            serviceClient: client,
            stdout: output.writeOut,
            stderr: output.writeError
        )
        let commands: [[String]] = [
            [
                "account", "test",
                "--imap-host", "imap.example.com",
                "--imap-port", "993",
                "--smtp-host", "smtp.example.com",
                "--smtp-port", "465",
                "--username", "me@example.com",
                "--password", "test-secret",
                "--json",
            ],
            [
                "account", "add",
                "--display-name", "Me",
                "--email", "me@example.com",
                "--imap-host", "imap.example.com",
                "--imap-port", "993",
                "--smtp-host", "smtp.example.com",
                "--smtp-port", "465",
                "--username", "me@example.com",
                "--password", "add-secret",
                "--json",
            ],
            ["account", "sync", "account-1", "--json"],
            [
                "draft", "sync", "draft-1",
                "--to-server", "--json",
            ],
        ]

        for command in commands {
            let status = try await cli.run(command)
            XCTAssertEqual(status, 0, command.joined(separator: " "))
        }

        let kinds = await client.performedKinds
        XCTAssertEqual(
            kinds,
            [.accountTest, .accountAdd, .inboxSync]
        )
        let syncedDraftIDs = await client.syncedDraftIDs
        XCTAssertEqual(syncedDraftIDs, ["draft-1"])
        XCTAssertFalse(output.stdout.joined().contains("test-secret"))
        XCTAssertFalse(output.stdout.joined().contains("add-secret"))
    }

    /// The CLI and its MCP server never erase (issue #19): a plain delete moves to Trash, and `--permanent` is
    /// refused before anything reaches the service (never turned into a move to Trash). MCP has no erase tool and
    /// its `mail.trash` takes no `permanent` (the contract's decoder refuses an unknown member); the typed
    /// `email.delete` is gone (agent-actions slice 7).
    func testDeleteNeverErasesFromTheCLIOrMCP() async throws {
        let client = RecordingPlainpostServiceClient()
        let channel = RecordingCoreChannel(answer: .result(Self.cliDone(["message-1"])))
        let output = CLIOutputRecorder()
        let input = MCPLineInput([
            #"{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"email.delete","arguments":{"message_id":"message-1"}}}"#,
            #"{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mail.trash","arguments":{"messageIDs":["message-1"],"permanent":true}}}"#,
            #"{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"mail.erase","arguments":{"messageIDs":["message-1"]}}}"#,
        ])
        let cli = PlainpostCLI(
            serviceClient: client, stdout: output.writeOut, stderr: output.writeError, mcpReadLine: input.next,
            coreChannel: channel, mcpApproval: MCPTestApproval()
        )

        _ = try await cli.run(["mail", "delete", "message-1", "--json"])
        let refused = try await cli.run(["mail", "delete", "message-1", "--permanent", "--json"])
        _ = try await cli.run(["mcp", "serve"])

        XCTAssertNotEqual(refused, 0)
        // Only the CLI's plain delete reaches the core, as a move to Trash; never an erase, never a typed operation.
        XCTAssertEqual(try channel.sent.map { try Self.cliPerform($0.envelope).action }, [.mailTrash(.init(messageIDs: ["message-1"]))])
        let kinds = await client.performedKinds
        XCTAssertEqual(kinds, [])
        let printed = output.stdout.joined()
        XCTAssertTrue(printed.contains("PERMISSION_DENIED"))
        XCTAssertEqual(output.stdout.filter { $0.contains("-32601") }.count, 2, printed)
        XCTAssertEqual(output.stdout.filter { $0.contains("-32602") }.count, 1, printed)
    }

    func testLabelCommandsAreThePersonsActionsOnTheServicesCore() async throws {
        let client = RecordingPlainpostServiceClient()
        let channel = RecordingCoreChannel(answer: .result(Self.cliDone(["message-1"])))
        let output = CLIOutputRecorder()
        let cli = PlainpostCLI(serviceClient: client, stdout: output.writeOut, stderr: output.writeError, mcpReadLine: { nil }, coreChannel: channel)

        _ = try await cli.run(["label", "add", "message-1", "label-a", "--json"])
        _ = try await cli.run(["label", "remove", "message-2", "label-b", "--json"])

        XCTAssertEqual(try channel.sent.map { try Self.cliPerform($0.envelope).action }, [
            .mailLabelAdd(.init(messageIDs: ["message-1"], labelID: "label-a")),
            .mailLabelRemove(.init(messageIDs: ["message-2"], labelID: "label-b")),
        ])
        XCTAssertTrue(output.stdout.joined().contains(#""service":"PlainpostService""#))
        let kinds = await client.performedKinds
        XCTAssertEqual(kinds, [])
    }

    func testLabelCommandsReportAServiceFailureInsteadOfSuccess() async throws {
        let channel = RecordingCoreChannel(answer: .channel(.serviceUnavailable))
        let output = CLIOutputRecorder()
        let cli = PlainpostCLI(
            serviceClient: RecordingPlainpostServiceClient(), stdout: output.writeOut, stderr: output.writeError, mcpReadLine: { nil },
            coreChannel: channel)

        _ = try await cli.run(["label", "add", "message-1", "label-a", "--json"])

        XCTAssertFalse(output.stdout.joined().contains(#""ok":true"#))
    }

    func testRecategorizeRefusesInsteadOfReportingASuccessItDidNotPersist() async throws {
        let client = RecordingPlainpostServiceClient()
        let output = CLIOutputRecorder()
        let input = MCPLineInput([
            #"{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"email.recategorize","arguments":{"message_id":"message-1","category":"newsletter"}}}"#,
        ])
        let cli = PlainpostCLI(
            serviceClient: client, stdout: output.writeOut, stderr: output.writeError, mcpReadLine: input.next, mcpApproval: MCPTestApproval()
        )

        _ = try await cli.run(["smart-inbox", "recategorize", "message-1", "--category", "newsletter", "--json"])
        _ = try await cli.run(["mcp", "serve"])

        let printed = output.stdout.joined()
        XCTAssertTrue(printed.contains("UNSUPPORTED"))
        XCTAssertFalse(printed.contains(#""ok":true"#))
        XCTAssertFalse(printed.contains(#""category":"newsletter""#))
    }

    func testDeleteAndDoneNameTheCopyToActOnFromTheCLI() async throws {
        let channel = RecordingCoreChannel(answer: .result(Self.cliDone(["message-1"])))
        let output = CLIOutputRecorder()
        let cli = PlainpostCLI(
            serviceClient: RecordingPlainpostServiceClient(), stdout: output.writeOut, stderr: output.writeError, mcpReadLine: { nil },
            coreChannel: channel)

        _ = try await cli.run(["mail", "delete", "message-1", "--source-mailbox", "INBOX", "--json"])
        _ = try await cli.run(["mail", "delete", "message-1", "--json"])
        _ = try await cli.run(["mail", "archive", "message-1", "--source-mailbox", "Work", "--json"])

        XCTAssertEqual(try channel.sent.map { try Self.cliPerform($0.envelope).action }, [
            .mailTrash(.init(messageIDs: ["message-1"], shownIn: "INBOX")),
            .mailTrash(.init(messageIDs: ["message-1"])),
            .mailArchive(.init(messageIDs: ["message-1"], shownIn: "Work")),
        ])
    }

    /// The typed operations' options the contract doesn't take are refused, never ignored: Done goes to the account's
    /// archive mailbox, and a copy is named by its mailbox.
    func testRetiredMailActionOptionsAreRefusedAndNothingIsSent() async throws {
        let channel = RecordingCoreChannel(answer: .result(Self.cliDone(["message-1"])))
        let output = CLIOutputRecorder()
        let cli = PlainpostCLI(
            serviceClient: RecordingPlainpostServiceClient(), stdout: output.writeOut, stderr: output.writeError, mcpReadLine: { nil },
            coreChannel: channel)

        for command in [
            ["mail", "archive", "message-1", "--archive-mailbox", "Processed/2026", "--json"],
            ["mail", "delete", "message-1", "--source-mailbox", "INBOX", "--source-uid", "7", "--json"],
            ["smart-inbox", "batch", "seen", "--action", "archive-read", "--account", "a", "--archive-mailbox", "Archive", "--json"],
        ] {
            let status = try await cli.run(command)
            XCTAssertEqual(status, 1, command.joined(separator: " "))
        }
        XCTAssertEqual(output.stdout.filter { $0.contains("VALIDATION_FAILED") && $0.contains("no longer taken") }.count, 3)
        XCTAssertTrue(channel.sent.isEmpty)
    }

    /// The core's answer is what the CLI says: a change that failed says why (its target's words), a message the core
    /// doesn't have is not found, a refusal before the action is the core's message, and nothing reads as done.
    func testCLIShowsTheCoresRefusalsAndFailures() async throws {
        let cases: [(RecordingCoreChannel.Answer, String, String)] = [
            (.result(#"{"kind":"ActionResult","actionID":"a","status":"failed","verdict":"allow","targets":[{"id":"message-1","outcome":"failed","failure":"This account has no Trash mailbox."}],"untrusted":false}"#),
             "OPERATION_FAILED", "no Trash mailbox"),
            (.result(#"{"kind":"ActionResult","actionID":"a","status":"failed","verdict":"allow","targets":[{"id":"message-1","outcome":"notFound"}],"untrusted":false}"#),
             "MESSAGE_NOT_FOUND", "Message not found."),
            (.result(#"{"kind":"ActionResult","actionID":"a","status":"denied","verdict":"deny","reason":"capability_not_granted","targets":[],"untrusted":false}"#),
             "PERMISSION_DENIED", "capability_not_granted"),
            (.error(#"{"code":"invalid_request","message":"messageIDs: too many targets"}"#), "VALIDATION_FAILED", "too many targets"),
            (.error(#"{"code":"forbidden","message":"not admitted"}"#), "PERMISSION_DENIED", "not admitted"),
            (.channel(.vaultLocked), "VAULT_LOCKED", "Plainpost is locked."),
        ]
        for (answer, code, words) in cases {
            let output = CLIOutputRecorder()
            let cli = PlainpostCLI(
                serviceClient: RecordingPlainpostServiceClient(), stdout: output.writeOut, stderr: output.writeError, mcpReadLine: { nil },
                coreChannel: RecordingCoreChannel(answer: answer))
            let status = try await cli.run(["mail", "delete", "message-1", "--json"])
            let printed = output.stdout.joined()
            XCTAssertEqual(status, 1, printed)
            XCTAssertTrue(printed.contains(#""code":"\#(code)""#), printed)
            XCTAssertTrue(printed.contains(words), printed)
            XCTAssertFalse(printed.contains(#""ok":true"#), printed)
        }
    }

    /// MCP's typed mail changes are gone (agent-actions slice 7): a Smart Inbox batch, mark-seen, archive, delete
    /// and label calls are unknown tools and reach no typed service operation; the contract's tools replace them.
    func testMCPHasNoTypedMailChangeTools() async throws {
        let client = RecordingPlainpostServiceClient()
        let output = CLIOutputRecorder()
        let names = ["email.smart_inbox_batch", "email.mark_seen", "email.archive", "email.delete", "email.add_label", "email.remove_label"]
        let input = MCPLineInput(names.enumerated().map { index, name in
            #"{"jsonrpc":"2.0","id":\#(index + 1),"method":"tools/call","params":{"name":"\#(name)","arguments":{"message_id":"message-1","category":"seen","action":"archive_read","account_id":"account-1","label_id":"l"}}}"#
        })
        let cli = PlainpostCLI(serviceClient: client, stdout: output.writeOut, stderr: output.writeError, mcpReadLine: input.next, mcpApproval: MCPTestApproval())

        _ = try await cli.run(["mcp", "serve"])

        XCTAssertEqual(output.stdout.count, names.count)
        XCTAssertTrue(output.stdout.allSatisfy { $0.contains("-32601") && $0.contains("Unknown MCP tool.") }, output.stdout.joined())
        let kinds = await client.performedKinds
        XCTAssertEqual(kinds, [])
    }

    func testEveryRoutedCLIAndMCPRoutePreservesExactCompatibilityEnvelope()
        async throws
    {
        let client = RecordingPlainpostServiceClient()
        let output = CLIOutputRecorder()
        let cli = PlainpostCLI(
            serviceClient: client,
            stdout: output.writeOut,
            stderr: output.writeError
        )
        let cliCases: [([String], [String: Any])] = [
            (
                [
                    "account", "test",
                    "--imap-host", "imap.example.com",
                    "--imap-port", "993",
                    "--smtp-host", "smtp.example.com",
                    "--smtp-port", "465",
                    "--username", "me@example.com",
                    "--password", "secret",
                    "--json",
                ],
                [
                    "ok": true,
                    "data": [
                        "service": "PlainpostService",
                        "action": "account_test",
                        "imap": true,
                        "smtp": true,
                    ],
                ]
            ),
            (
                [
                    "account", "add",
                    "--display-name", "Me",
                    "--email", "me@example.com",
                    "--imap-host", "imap.example.com",
                    "--imap-port", "993",
                    "--smtp-host", "smtp.example.com",
                    "--smtp-port", "465",
                    "--username", "me@example.com",
                    "--password", "secret",
                    "--json",
                ],
                [
                    "ok": true,
                    "data": [
                        "service": "PlainpostService",
                        "action": "account_add",
                        "account_id": "account-1",
                        "email": "me@example.com",
                        "imap_verified": true,
                        "smtp_verified": true,
                        "synced_message_count": 0,
                    ],
                ]
            ),
            (
                ["account", "sync", "account-1", "--json"],
                [
                    "ok": true,
                    "data": [
                        "service": "PlainpostService",
                        "action": "sync_inbox",
                        "account": "account-1",
                        "synced_message_count": 1,
                        "newly_discovered_message_count": 1,
                        "message_ids": ["message-1"],
                        "mailboxes": [["path": "INBOX"]],
                        "messages": [[
                            "message_id": "message-1",
                            "subject": "Service sync",
                            "preview": "Synced through PlainpostService.",
                            "path": "INBOX",
                        ]],
                        "job_id": "job-1",
                    ],
                ]
            ),
            (
                [
                    "draft", "sync", "draft-1",
                    "--to-server", "--json",
                ],
                [
                    "ok": true,
                    "data": [
                        "service": "PlainpostService",
                        "action": "draft_sync",
                        "draft_id": "draft-1",
                        "mailbox": "Drafts",
                        "server_draft_mailbox_id": "Drafts",
                        "server_draft_uid": 7,
                        "synced_to_server": true,
                    ],
                ]
            ),
        ]

        for (arguments, expected) in cliCases {
            let before = output.stdout.count
            let status = try await cli.run(arguments)
            XCTAssertEqual(status, 0, arguments.joined(separator: " "))
            XCTAssertEqual(output.stdout.count, before + 1)
            try assertJSONEqual(
                try XCTUnwrap(output.stdout.last),
                expected
            )
        }

        let mcpOutput = CLIOutputRecorder()
        let mcpInput = MCPLineInput([
            #"{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"email.sync_draft","arguments":{"draft_id":"draft-1","drafts_mailbox":"Drafts/Work"}}}"#,
        ])
        let mcpCLI = PlainpostCLI(
            serviceClient: client,
            stdout: mcpOutput.writeOut,
            stderr: mcpOutput.writeError,
            mcpReadLine: mcpInput.next, mcpApproval: MCPTestApproval()
        )

        let mcpStatus = try await mcpCLI.run(["mcp", "serve"])
        XCTAssertEqual(mcpStatus, 0)
        let expectedMCPPayloads: [[String: Any]] = [
            [
                "service": "PlainpostService",
                "action": "draft_sync",
                "draft_id": "draft-1",
                "mailbox": "Drafts/Work",
                "server_draft_mailbox_id": "Drafts/Work",
                "server_draft_uid": 7,
                "synced_to_server": true,
            ],
        ]
        XCTAssertEqual(mcpOutput.stdout.count, expectedMCPPayloads.count)
        for (index, expected) in expectedMCPPayloads.enumerated() {
            try assertExactMCPResult(
                mcpOutput.stdout[index],
                id: index + 1,
                structuredContent: expected
            )
        }
    }

    func testEveryRoutedCLIAndMCPRoutePreservesExactLockedAndUnavailableErrors()
        async throws
    {
        let serviceCases: [
            (
                error: PlainpostServiceClientError,
                code: String,
                message: String
            )
        ] = [
            (
                .vaultLocked,
                "VAULT_LOCKED",
                "Plainpost is locked. Unlock it explicitly before retrying."
            ),
            (
                .serviceUnavailable,
                "SERVICE_UNAVAILABLE",
                "PlainpostService is unavailable."
            ),
        ]
        let cliCases: [[String]] = [
            [
                "account", "test",
                "--imap-host", "imap.example.com",
                "--imap-port", "993",
                "--smtp-host", "smtp.example.com",
                "--smtp-port", "465",
                "--username", "me@example.com",
                "--password", "secret",
                "--json",
            ],
            [
                "account", "add",
                "--display-name", "Me",
                "--email", "me@example.com",
                "--imap-host", "imap.example.com",
                "--imap-port", "993",
                "--smtp-host", "smtp.example.com",
                "--smtp-port", "465",
                "--username", "me@example.com",
                "--password", "secret",
                "--json",
            ],
            ["account", "sync", "account-1", "--json"],
            ["draft", "sync", "draft-1", "--to-server", "--json"],
        ]
        let mcpLines = [
            #"{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"email.sync_draft","arguments":{"draft_id":"draft-1"}}}"#,
        ]

        for serviceCase in serviceCases {
            let client = RecordingPlainpostServiceClient(
                performError: serviceCase.error,
                draftSyncError: serviceCase.error
            )
            let cliOutput = CLIOutputRecorder()
            let cli = PlainpostCLI(
                serviceClient: client,
                stdout: cliOutput.writeOut,
                stderr: cliOutput.writeError
            )
            let expectedCLIError: [String: Any] = [
                "ok": false,
                "error": [
                    "code": serviceCase.code,
                    "message": serviceCase.message,
                ],
            ]

            for arguments in cliCases {
                let before = cliOutput.stdout.count
                let status = try await cli.run(arguments)
                XCTAssertEqual(status, 1, arguments.joined(separator: " "))
                XCTAssertEqual(cliOutput.stdout.count, before + 1)
                try assertJSONEqual(
                    try XCTUnwrap(cliOutput.stdout.last),
                    expectedCLIError
                )
            }

            let mcpOutput = CLIOutputRecorder()
            let mcpInput = MCPLineInput(mcpLines)
            let mcpCLI = PlainpostCLI(
                serviceClient: client,
                stdout: mcpOutput.writeOut,
                stderr: mcpOutput.writeError,
                mcpReadLine: mcpInput.next, mcpApproval: MCPTestApproval()
            )
            let mcpStatus = try await mcpCLI.run(["mcp", "serve"])
            XCTAssertEqual(mcpStatus, 0)
            XCTAssertEqual(mcpOutput.stdout.count, mcpLines.count)
            for (index, line) in mcpOutput.stdout.enumerated() {
                try assertJSONEqual(
                    line,
                    [
                        "jsonrpc": "2.0",
                        "id": index + 1,
                        "error": [
                            "code": -32003,
                            "message": serviceCase.message,
                            "data": ["code": serviceCase.code],
                        ],
                    ]
                )
            }
        }
    }
    // MARK: Drafts and send requests go through Plainpost Service (R4-F4)

    private func serviceMailCLI(
        _ world: ServiceMailWorld,
        output: CLIOutputRecorder,
        mcpLines: [String] = []
    ) -> PlainpostCLI {
        let input = MCPLineInput(mcpLines)
        return PlainpostCLI(
            serviceClient: RecordingPlainpostServiceClient(),
            stdout: output.writeOut,
            stderr: output.writeError,
            mcpReadLine: input.next,
            mailStoreOpener: world.opener, mcpApproval: MCPTestApproval()
        )
    }

    private func lastEnvelope(_ output: CLIOutputRecorder) throws -> [String: Any] {
        let line = try XCTUnwrap(output.stdout.last)
        return try XCTUnwrap(JSONSerialization.jsonObject(with: Data(line.utf8)) as? [String: Any])
    }

    func testCLIDraftAndSendCommandsWriteOnlyThroughTheServiceWriter() async throws {
        let world = try ServiceMailWorld()
        defer { world.close() }
        let bodyFile = world.root.appendingPathComponent("body.txt")
        try "Following up from the CLI.".write(to: bodyFile, atomically: true, encoding: .utf8)

        // draft create: SaveDraft in the service, then the draft the service saved.
        var output = CLIOutputRecorder()
        var status = try await serviceMailCLI(world, output: output).run([
            "draft", "create", "--account", "acc_cli_service", "--to", "alice@example.com",
            "--subject", "CLI Follow up", "--body-file", bodyFile.path, "--db-path", world.databasePath, "--json",
        ])
        XCTAssertEqual(status, 0, output.stdout.joined())
        XCTAssertEqual(world.writer.calls, ["saveDraft"])
        XCTAssertEqual(world.openedPaths, [world.databasePath], "--db-path names the service's store")
        var data = try XCTUnwrap(try lastEnvelope(output)["data"] as? [String: Any])
        XCTAssertEqual(data["service"] as? String, "PlainpostService")
        let draftID = try XCTUnwrap(data["draft_id"] as? String)
        XCTAssertTrue(draftID.hasPrefix("drf_cli_"), draftID)
        let saved = try XCTUnwrap(try world.drafts(prefix: "drf_cli_", creator: "cli").first)
        XCTAssertEqual(saved.id.rawValue, draftID)
        XCTAssertEqual(saved.from, ServiceMailWorld.account.email, "from defaults to the account's address")
        XCTAssertEqual(data["content_hash"] as? String, saved.contentHash)

        // draft update: SaveDraft over the saved hash.
        output = CLIOutputRecorder()
        status = try await serviceMailCLI(world, output: output).run([
            "draft", "update", draftID, "--subject", "Updated availability", "--json",
        ])
        XCTAssertEqual(status, 0, output.stdout.joined())
        XCTAssertEqual(world.writer.calls, ["saveDraft", "saveDraft"])
        data = try XCTUnwrap(try lastEnvelope(output)["data"] as? [String: Any])
        XCTAssertEqual(data["subject"] as? String, "Updated availability")
        XCTAssertEqual(data["sent"] as? Bool, false)
        XCTAssertEqual(try world.store.draft(id: DraftID(draftID)).subject, "Updated availability")

        // send request: RequestSend, then the pending request the service holds.
        output = CLIOutputRecorder()
        status = try await serviceMailCLI(world, output: output).run([
            "send", "request", "--draft", draftID, "--agent", "codex", "--reason", "User asked", "--json",
        ])
        XCTAssertEqual(status, 0, output.stdout.joined())
        XCTAssertEqual(world.writer.calls.last, "requestSend")
        data = try XCTUnwrap(try lastEnvelope(output)["data"] as? [String: Any])
        XCTAssertEqual(data["request_id"] as? String, "srq_\(draftID)")
        XCTAssertEqual(data["status"] as? String, "pending")
        XCTAssertEqual(world.sendRequests.map(\.status), [.pending])

        // send status: a read, no command.
        output = CLIOutputRecorder()
        status = try await serviceMailCLI(world, output: output).run(["send", "status", "srq_\(draftID)", "--json"])
        XCTAssertEqual(status, 0, output.stdout.joined())
        XCTAssertEqual(world.writer.calls.count, 3)
        XCTAssertEqual((try lastEnvelope(output)["data"] as? [String: Any])?["status"] as? String, "pending")

        // send cancel: CancelSendRequest, then cancelled as the service reads it.
        output = CLIOutputRecorder()
        status = try await serviceMailCLI(world, output: output).run(["send", "cancel", "srq_\(draftID)", "--json"])
        XCTAssertEqual(status, 0, output.stdout.joined())
        XCTAssertEqual(world.writer.calls.last, "cancelSendRequest")
        XCTAssertEqual((try lastEnvelope(output)["data"] as? [String: Any])?["status"] as? String, "cancelled")
        XCTAssertEqual(world.sendRequests.map(\.status), [.cancelled])

        // A new request from fields: SaveDraft then RequestSend.
        output = CLIOutputRecorder()
        status = try await serviceMailCLI(world, output: output).run([
            "send", "request", "--account", "acc_cli_service", "--to", "bob@example.com", "--subject", "Inline",
            "--body-file", bodyFile.path, "--agent", "codex", "--json",
        ])
        XCTAssertEqual(status, 0, output.stdout.joined())
        XCTAssertEqual(Array(world.writer.calls.suffix(2)), ["saveDraft", "requestSend"])
        XCTAssertEqual(world.sendRequests.filter { $0.status == .pending }.count, 1)

        // draft delete: DeleteDraft.
        let other = try world.seedDraft(id: "drf_cli_seeded", createdBy: "cli")
        output = CLIOutputRecorder()
        status = try await serviceMailCLI(world, output: output).run(["draft", "delete", other.id.rawValue, "--json"])
        XCTAssertEqual(status, 0, output.stdout.joined())
        XCTAssertEqual(world.writer.calls.last, "deleteDraft")
        XCTAssertEqual((try lastEnvelope(output)["data"] as? [String: Any])?["status"] as? String, "deleted")
        XCTAssertThrowsError(try world.store.draft(id: other.id))
    }

    func testMCPDraftAndSendToolsWriteOnlyThroughTheServiceWriter() async throws {
        let world = try ServiceMailWorld()
        defer { world.close() }
        let output = CLIOutputRecorder()
        let create = #"{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"email.create_draft","arguments":{"account_id":"acc_cli_service","to":"alice@example.com","subject":"MCP draft","body":"Draft body"}}}"#
        var status = try await serviceMailCLI(world, output: output, mcpLines: [create]).run(["mcp", "serve"])
        XCTAssertEqual(status, 0)
        let created = try XCTUnwrap(
            ((try lastEnvelope(output)["result"] as? [String: Any])?["structuredContent"]) as? [String: Any],
            output.stdout.joined()
        )
        let draftID = try XCTUnwrap(created["draft_id"] as? String)
        XCTAssertTrue(draftID.hasPrefix("drf_mcp_"), draftID)
        XCTAssertEqual(created["service"] as? String, "PlainpostService")
        XCTAssertEqual(try world.drafts(prefix: "drf_mcp_", creator: "plainpost").map(\.id.rawValue), [draftID])

        let lines = [
            #"{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"email.update_draft","arguments":{"draft_id":"\#(draftID)","subject":"Updated MCP draft"}}}"#,
            #"{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"email.request_send","arguments":{"draft_id":"\#(draftID)"}}}"#,
            #"{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"email.send_status","arguments":{"request_id":"srq_\#(draftID)"}}}"#,
            #"{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"email.cancel_send_request","arguments":{"request_id":"srq_\#(draftID)"}}}"#,
            #"{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"email.delete_draft","arguments":{"draft_id":"\#(draftID)"}}}"#,
        ]
        let toolOutput = CLIOutputRecorder()
        status = try await serviceMailCLI(world, output: toolOutput, mcpLines: lines).run(["mcp", "serve"])
        XCTAssertEqual(status, 0)
        XCTAssertEqual(
            world.writer.calls,
            ["saveDraft", "saveDraft", "requestSend", "cancelSendRequest", "deleteDraft"]
        )
        let results = try toolOutput.stdout.map { line -> [String: Any] in
            let object = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(line.utf8)) as? [String: Any])
            XCTAssertNil(object["error"], line)
            return try XCTUnwrap((object["result"] as? [String: Any])?["structuredContent"] as? [String: Any], line)
        }
        XCTAssertEqual(results.count, 5)
        XCTAssertEqual(results[0]["subject"] as? String, "Updated MCP draft")
        XCTAssertEqual(results[1]["status"] as? String, "pending")
        XCTAssertEqual(results[2]["status"] as? String, "pending")
        XCTAssertEqual(results[3]["status"] as? String, "cancelled")
        XCTAssertEqual(results[4]["status"] as? String, "deleted")
        XCTAssertEqual(world.sendRequests.map(\.status), [.cancelled])
    }

    func testAServiceFailureIsAnErrorAndNothingIsReportedSaved() async throws {
        let failures: [(any Error, String, String)] = [
            (PlainpostServiceClientError.serviceUnavailable, "SERVICE_UNAVAILABLE", "nothing was changed"),
            (PlainpostServiceClientError.timedOut, "SERVICE_UNAVAILABLE", "didn't confirm the change"),
            (PlainpostServiceClientError.clientUnauthorized, "CLIENT_UNAUTHORIZED", "not authorized"),
            (PlainpostError.validationFailed("The core refused it."), "VALIDATION_FAILED", "The core refused it."),
        ]
        for (failure, code, message) in failures {
            let world = try ServiceMailWorld()
            defer { world.close() }
            let draft = try world.seedDraft(id: "drf_cli_existing", createdBy: "cli")
            let pending = try world.writer.seed { store in
                try store.requestSend(draftID: draft.id, actor: PlainpostFixturesForCLI.requester, reason: nil)
            }
            let bodyFile = world.root.appendingPathComponent("body.txt")
            try "Body".write(to: bodyFile, atomically: true, encoding: .utf8)
            world.writer.behaviour = .fail(failure)

            let commands: [[String]] = [
                ["draft", "create", "--account", "acc_cli_service", "--to", "a@example.com", "--subject", "S",
                 "--body-file", bodyFile.path, "--json"],
                ["draft", "update", draft.id.rawValue, "--subject", "Changed", "--json"],
                ["send", "request", "--draft", draft.id.rawValue, "--json"],
                ["send", "cancel", pending.id.rawValue, "--json"],
                ["draft", "delete", draft.id.rawValue, "--json"],
            ]
            for command in commands {
                let output = CLIOutputRecorder()
                let status = try await serviceMailCLI(world, output: output).run(command)
                let envelope = try lastEnvelope(output)
                let error = try XCTUnwrap(envelope["error"] as? [String: Any], "\(command)")
                XCTAssertEqual(status, 1, "\(command)")
                XCTAssertEqual(envelope["ok"] as? Bool, false, "\(command)")
                XCTAssertNil(envelope["data"], "\(command)")
                XCTAssertEqual(error["code"] as? String, code, "\(command)")
                XCTAssertTrue((error["message"] as? String ?? "").contains(message), "\(command): \(error)")
            }
            XCTAssertEqual(world.writer.calls, ["saveDraft", "saveDraft", "requestSend", "cancelSendRequest", "deleteDraft"])
            XCTAssertEqual(try world.drafts(prefix: "drf_cli_", creator: "cli").map(\.id), [draft.id], "nothing saved or deleted")
            XCTAssertEqual(try world.store.draft(id: draft.id).subject, "Seeded")
            XCTAssertEqual(world.sendRequests.map(\.status), [.pending], "nothing requested or cancelled")
        }
    }

    func testMCPReportsAServiceFailureAsAnErrorResult() async throws {
        let world = try ServiceMailWorld()
        defer { world.close() }
        world.writer.behaviour = .fail(PlainpostServiceClientError.serviceUnavailable)
        let output = CLIOutputRecorder()
        let lines = [
            #"{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"email.create_draft","arguments":{"account_id":"acc_cli_service","to":"a@example.com","subject":"S","body":"B"}}}"#,
            #"{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"email.request_send","arguments":{"account_id":"acc_cli_service","to":"a@example.com","subject":"S","body":"B"}}}"#,
        ]
        _ = try await serviceMailCLI(world, output: output, mcpLines: lines).run(["mcp", "serve"])

        XCTAssertEqual(output.stdout.count, 2)
        for (index, line) in output.stdout.enumerated() {
            try assertJSONEqual(line, [
                "jsonrpc": "2.0", "id": index + 1,
                "error": [
                    "code": -32003,
                    "message": "Plainpost Service isn't reachable, so nothing was changed. Open Plainpost and try again.",
                    "data": ["code": "SERVICE_UNAVAILABLE"],
                ],
            ])
        }
        XCTAssertEqual(try world.drafts(prefix: "drf_mcp_", creator: "plainpost"), [])
        XCTAssertEqual(world.sendRequests.count, 0)
    }

    func testARequestThatFailsAfterItsDraftWasSavedSaysSo() async throws {
        let world = try ServiceMailWorld()
        defer { world.close() }
        let bodyFile = world.root.appendingPathComponent("body.txt")
        try "Body".write(to: bodyFile, atomically: true, encoding: .utf8)
        // SaveDraft goes through; the service is gone by RequestSend.
        world.writer.behaviour = .failOn("requestSend", PlainpostServiceClientError.serviceUnavailable)
        let output = CLIOutputRecorder()
        let status = try await serviceMailCLI(world, output: output).run([
            "send", "request", "--account", "acc_cli_service", "--to", "a@example.com", "--subject", "S",
            "--body-file", bodyFile.path, "--agent", "codex", "--json",
        ])
        XCTAssertEqual(status, 1)
        XCTAssertEqual(world.writer.calls, ["saveDraft", "requestSend"])
        let saved = try XCTUnwrap(try world.drafts(prefix: "drf_", creator: "codex").first)
        let error = try XCTUnwrap(try lastEnvelope(output)["error"] as? [String: Any])
        XCTAssertEqual(error["code"] as? String, "SERVICE_UNAVAILABLE")
        XCTAssertEqual(
            error["message"] as? String,
            "The draft \(saved.id.rawValue) was saved, but no send was requested: Plainpost Service isn't reachable. Open Plainpost and try again."
        )
        XCTAssertEqual(world.sendRequests.count, 0)
    }

    func testCancelReportsCancelledOnlyWhenTheServiceCancelled() async throws {
        let world = try ServiceMailWorld()
        defer { world.close() }
        let underWay = try world.seedDraft(id: "drf_cli_under_way", createdBy: "cli")
        let sending = try world.writer.seed { store -> SendRequest in
            let request = try store.requestSend(draftID: underWay.id, actor: PlainpostFixturesForCLI.requester, reason: nil)
            return try store.claimSendRequestForDelivery(
                id: request.id, currentDraftHash: underWay.contentHash, actor: PlainpostFixturesForCLI.user
            )
        }
        XCTAssertNotEqual(sending.status, .pending)

        // A send already under way: refused before the service is asked, and never reads cancelled.
        var output = CLIOutputRecorder()
        var status = try await serviceMailCLI(world, output: output).run(["send", "cancel", sending.id.rawValue, "--json"])
        XCTAssertEqual(status, 1)
        var error = try XCTUnwrap(try lastEnvelope(output)["error"] as? [String: Any])
        XCTAssertEqual(error["code"] as? String, "SEND_NOT_CANCELLED")
        XCTAssertEqual(error["message"] as? String, "The send request isn't cancelled: it's already being sent. Check Sent mail.")
        XCTAssertFalse(output.stdout.joined().contains(#""status":"cancelled""#))
        XCTAssertEqual(world.writer.calls, [])

        // The service answered but its state isn't cancelled (it lost a race with the approval): not a cancel.
        let pendingDraft = try world.seedDraft(id: "drf_cli_pending", createdBy: "cli")
        let pending = try world.writer.seed { store in
            try store.requestSend(draftID: pendingDraft.id, actor: PlainpostFixturesForCLI.requester, reason: nil)
        }
        world.writer.behaviour = .answerWithoutApplying
        output = CLIOutputRecorder()
        status = try await serviceMailCLI(world, output: output).run(["send", "cancel", pending.id.rawValue, "--json"])
        XCTAssertEqual(status, 1)
        error = try XCTUnwrap(try lastEnvelope(output)["error"] as? [String: Any])
        XCTAssertEqual(error["code"] as? String, "SEND_NOT_CANCELLED")
        XCTAssertEqual(world.writer.calls, ["cancelSendRequest"])
        XCTAssertFalse(output.stdout.joined().contains(#""status":"cancelled""#))

        // MCP: the same refusal as an error result.
        let mcpOutput = CLIOutputRecorder()
        _ = try await serviceMailCLI(world, output: mcpOutput, mcpLines: [
            #"{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"email.cancel_send_request","arguments":{"request_id":"\#(sending.id.rawValue)"}}}"#,
        ]).run(["mcp", "serve"])
        try assertJSONEqual(try XCTUnwrap(mcpOutput.stdout.first), [
            "jsonrpc": "2.0", "id": 1,
            "error": [
                "code": -32003,
                "message": "The send request isn't cancelled: it's already being sent. Check Sent mail.",
                "data": ["code": "SEND_NOT_CANCELLED"],
            ],
        ])
    }

    func testUpdateAndDeleteActOnlyOnTheSurfacesOwnDrafts() async throws {
        let world = try ServiceMailWorld()
        defer { world.close() }
        let users = try world.seedDraft(id: "drf_user_draft", createdBy: "local-user")
        for command in [
            ["draft", "update", users.id.rawValue, "--subject", "Hijacked", "--json"],
            ["draft", "delete", users.id.rawValue, "--json"],
        ] {
            let output = CLIOutputRecorder()
            let status = try await serviceMailCLI(world, output: output).run(command)
            XCTAssertEqual(status, 1, "\(command)")
            XCTAssertEqual((try lastEnvelope(output)["error"] as? [String: Any])?["code"] as? String, "PERMISSION_DENIED")
        }
        XCTAssertEqual(world.writer.calls, [])
        XCTAssertEqual(try world.store.draft(id: users.id).subject, "Seeded")

        let output = CLIOutputRecorder()
        let status = try await serviceMailCLI(world, output: output).run(["draft", "update", "drf_cli_missing", "--body", "x", "--json"])
        XCTAssertEqual(status, 1)
        XCTAssertEqual((try lastEnvelope(output)["error"] as? [String: Any])?["code"] as? String, "DRAFT_NOT_FOUND")
    }

    func testADraftNeedsAnAccountPlainpostHas() async throws {
        let world = try ServiceMailWorld()
        defer { world.close() }
        let bodyFile = world.root.appendingPathComponent("body.txt")
        try "Body".write(to: bodyFile, atomically: true, encoding: .utf8)
        for (command, code) in [
            (["draft", "create", "--to", "a@example.com", "--subject", "S", "--body-file", bodyFile.path, "--json"],
             "VALIDATION_FAILED"),
            (["draft", "create", "--account", "acc_personal", "--to", "a@example.com", "--subject", "S",
              "--body-file", bodyFile.path, "--json"], "ACCOUNT_NOT_FOUND"),
        ] {
            let output = CLIOutputRecorder()
            let status = try await serviceMailCLI(world, output: output).run(command)
            XCTAssertEqual(status, 1)
            XCTAssertEqual((try lastEnvelope(output)["error"] as? [String: Any])?["code"] as? String, code)
        }
        XCTAssertEqual(world.writer.calls, [])
    }

    /// A store no service writer takes (here a DEBUG seeding store, whose own writes would land) is refused:
    /// the commands never write anywhere but the service.
    func testAStoreWithoutTheServiceWriterIsRefusedAndKeepsNothing() async throws {
        let world = try ServiceMailWorld(installsWriter: false)
        defer { world.close() }
        XCTAssertNil(world.store.coreMailWriter)
        let draft = try world.seedDraft(id: "drf_cli_existing", createdBy: "cli")
        let bodyFile = world.root.appendingPathComponent("body.txt")
        try "Body".write(to: bodyFile, atomically: true, encoding: .utf8)
        for command in Self.draftAndSendCommands(bodyFile: bodyFile, draftID: draft.id.rawValue) {
            let output = CLIOutputRecorder()
            let status = try await serviceMailCLI(world, output: output).run(command)
            XCTAssertEqual(status, 1, "\(command)")
            let error = try XCTUnwrap(try lastEnvelope(output)["error"] as? [String: Any], "\(command)")
            XCTAssertEqual(error["code"] as? String, "SERVICE_UNAVAILABLE", "\(command)")
        }
        XCTAssertEqual(try world.drafts(prefix: "drf_cli_", creator: "cli").map(\.id), [draft.id])
        XCTAssertEqual(try world.store.draft(id: draft.id).subject, "Seeded")
        XCTAssertEqual(world.sendRequests.count, 0)
    }

    /// The public composition (the `plainpost` executable's) has no fixture store: without an installed Plainpost
    /// whose service takes the writes, every draft and send-request command and tool fails, changing nothing.
    func testTheDefaultCompositionRefusesWithoutPlainpostService() async throws {
        let root = FileManager.default.temporaryDirectory
            .appendingPathComponent("cli-no-service-\(UUID().uuidString.prefix(8))", isDirectory: true)
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: root) }
        let bodyFile = root.appendingPathComponent("body.txt")
        try "Body".write(to: bodyFile, atomically: true, encoding: .utf8)
        let databasePath = root.appendingPathComponent("Plainpost.sqlite").path

        let output = CLIOutputRecorder()
        let cli = PlainpostCLI(serviceClient: RecordingPlainpostServiceClient(), stdout: output.writeOut, stderr: output.writeError)
        for command in Self.draftAndSendCommands(bodyFile: bodyFile, draftID: "drf_reply_1") {
            let status = try await cli.run(command + ["--db-path", databasePath])
            XCTAssertEqual(status, 1, "\(command)")
            let error = try XCTUnwrap(try lastEnvelope(output)["error"] as? [String: Any], "\(command)")
            XCTAssertEqual(error["code"] as? String, "SERVICE_UNAVAILABLE", "\(command)")
            XCTAssertTrue((error["message"] as? String ?? "").contains("Plainpost Service isn't reachable"), "\(command)")
        }
        XCTAssertFalse(output.stdout.joined().contains(#""ok":true"#))
        XCTAssertFalse(FileManager.default.fileExists(atPath: databasePath), "no store was made either")

        let mcpOutput = CLIOutputRecorder()
        let mcp = PlainpostCLI(
            serviceClient: RecordingPlainpostServiceClient(), stdout: mcpOutput.writeOut, stderr: mcpOutput.writeError,
            mcpReadLine: MCPLineInput([
                #"{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"email.create_draft","arguments":{"account_id":"acc_personal","to":"a@example.com","subject":"S","body":"B"}}}"#,
                #"{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"email.update_draft","arguments":{"draft_id":"drf_mcp_1","subject":"S"}}}"#,
                #"{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"email.delete_draft","arguments":{"draft_id":"drf_mcp_1"}}}"#,
                #"{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"email.request_send","arguments":{"draft_id":"drf_reply_1"}}}"#,
                #"{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"email.send_status","arguments":{"request_id":"srq_drf_reply_1"}}}"#,
                #"{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"email.cancel_send_request","arguments":{"request_id":"srq_drf_reply_1"}}}"#,
            ]).next, mcpApproval: MCPTestApproval()
        )
        _ = try await mcp.run(["mcp", "serve", "--db-path", databasePath])
        XCTAssertEqual(mcpOutput.stdout.count, 6)
        for line in mcpOutput.stdout {
            let object = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(line.utf8)) as? [String: Any])
            XCTAssertNil(object["result"], line)
            let error = try XCTUnwrap(object["error"] as? [String: Any], line)
            XCTAssertEqual((error["data"] as? [String: Any])?["code"] as? String, "SERVICE_UNAVAILABLE", line)
        }
        XCTAssertFalse(FileManager.default.fileExists(atPath: databasePath))
    }

    func testSmartInboxBatchRunsOnlyForAnAccount() async throws {
        let client = RecordingPlainpostServiceClient()
        let channel = RecordingCoreChannel(answer: .result(Self.cliDone(["message-1"])))
        let output = CLIOutputRecorder()
        let cli = PlainpostCLI(serviceClient: client, stdout: output.writeOut, stderr: output.writeError, mcpReadLine: { nil }, coreChannel: channel)

        let status = try await cli.run(["smart-inbox", "batch", "newsletters", "--action", "archive-read", "--json"])
        XCTAssertEqual(status, 1)
        try assertJSONEqual(try XCTUnwrap(output.stdout.first), [
            "ok": false,
            "error": [
                "code": "VALIDATION_FAILED",
                "message": "Smart Inbox batches run in Plainpost Service on one account's mail: pass --account ACCOUNT_ID. Nothing was changed.",
            ],
        ])
        XCTAssertTrue(channel.sent.isEmpty)
    }

    private static func draftAndSendCommands(bodyFile: URL, draftID: String) -> [[String]] {
        [
            ["draft", "create", "--account", "acc_cli_service", "--to", "a@example.com", "--subject", "S",
             "--body-file", bodyFile.path, "--json"],
            ["draft", "update", draftID, "--subject", "Changed", "--json"],
            ["draft", "delete", draftID, "--json"],
            ["send", "request", "--draft", draftID, "--json"],
            ["send", "request", "--account", "acc_cli_service", "--to", "a@example.com", "--subject", "S",
             "--body-file", bodyFile.path, "--json"],
            ["send", "status", "srq_\(draftID)", "--json"],
            ["send", "cancel", "srq_\(draftID)", "--json"],
        ]
    }
}

private enum PlainpostFixturesForCLI {
    static let requester = Actor(
        id: "codex", kind: .cli, displayName: "codex",
        permissions: .agentRequested(readBody: true, createDrafts: true, requestSend: true)
    )
    static let user = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
}

actor RecordingPlainpostServiceClient: PlainpostServiceClientProtocol {
    private let performError: PlainpostServiceClientError?
    private let draftSyncError: PlainpostServiceClientError?
    /// Every typed operation the CLI asked for; never a mail change (agent-actions slice 8: those are the person's
    /// `PerformAction`s on the core channel).
    private(set) var performedKinds: [PlainpostForegroundOperationKind] = []
    private(set) var unlockReasons: [String] = []
    private(set) var syncedDraftIDs: [String] = []

    init(
        performError: PlainpostServiceClientError? = nil,
        draftSyncError: PlainpostServiceClientError? = nil
    ) {
        self.performError = performError
        self.draftSyncError = draftSyncError
    }

    func status() async throws -> PlainpostVaultStatus {
        PlainpostVaultStatus(
            availability: .unlocked,
            matchingKeyItemCount: 1
        )
    }

    func unlock(reason: String) async throws {
        unlockReasons.append(reason)
    }

    func lock() async throws {}

    func syncDraftToServer(
        draftID: String,
        mailbox: String
    ) async throws -> PlainpostDraftSyncResult {
        syncedDraftIDs.append(draftID)
        if let draftSyncError {
            throw draftSyncError
        }
        return PlainpostDraftSyncResult(
            draftID: draftID,
            mailbox: mailbox,
            serverDraftUID: 7
        )
    }

    func perform(
        _ operation: PlainpostForegroundOperation
    ) async throws -> PlainpostForegroundOperationResult {
        performedKinds.append(operation.kind)
        if let performError {
            throw performError
        }
        switch operation {
        case .inboxSync(let input):
            return .inboxSync(
                PlainpostInboxSyncResult(
                    accountID: input.accountID,
                    syncedMessageCount: 1,
                    newMessageIDs: [MessageID("message-1")],
                    jobID: "job-1",
                    mailboxes: [
                        PlainpostInboxSyncMailboxMetadata(path: "INBOX"),
                    ],
                    messages: [
                        PlainpostInboxSyncMessageMetadata(
                            messageID: MessageID("message-1"),
                            subject: "Service sync",
                            preview: "Synced through PlainpostService.",
                            path: "INBOX"
                        ),
                    ]
                )
            )
        case .accountTest:
            return .accountTest(
                PlainpostAccountTestSemanticResult(
                    isIMAPVerified: true,
                    isSMTPVerified: true
                )
            )
        case .accountAdd(let input):
            return .accountAdd(
                PlainpostAccountSetupSemanticResult(
                    accountID: "account-1",
                    email: input.email,
                    isIMAPVerified: true,
                    isSMTPVerified: true,
                    syncedMessageCount: 0
                )
            )
        default:
            throw PlainpostServiceClientError.operationFailed
        }
    }
}

final class MCPLineInput: @unchecked Sendable {
    private let lock = NSLock()
    private var lines: [String]

    init(_ lines: [String]) {
        self.lines = lines
    }

    func next() -> String? {
        lock.withLock {
            lines.isEmpty ? nil : lines.removeFirst()
        }
    }
}

final class CLIOutputRecorder: @unchecked Sendable {
    private let lock = NSLock()
    private var capturedStdout: [String] = []
    private var capturedStderr: [String] = []

    var stdout: [String] {
        lock.withLock { capturedStdout }
    }

    var stderr: [String] {
        lock.withLock { capturedStderr }
    }

    func writeOut(_ value: String) {
        lock.withLock {
            capturedStdout.append(value)
        }
    }

    func writeError(_ value: String) {
        lock.withLock {
            capturedStderr.append(value)
        }
    }
}

private func assertJSONEqual(
    _ actual: String,
    _ expected: [String: Any],
    file: StaticString = #filePath,
    line: UInt = #line
) throws {
    let actualObject = try JSONSerialization.jsonObject(
        with: Data(actual.utf8)
    )
    let actualData = try JSONSerialization.data(
        withJSONObject: actualObject,
        options: [.sortedKeys]
    )
    let expectedData = try JSONSerialization.data(
        withJSONObject: expected,
        options: [.sortedKeys]
    )
    XCTAssertEqual(actualData, expectedData, file: file, line: line)
}

private func assertExactMCPResult(
    _ actual: String,
    id: Int,
    structuredContent expected: [String: Any],
    file: StaticString = #filePath,
    line: UInt = #line
) throws {
    let object = try XCTUnwrap(
        JSONSerialization.jsonObject(
            with: Data(actual.utf8)
        ) as? [String: Any],
        file: file,
        line: line
    )
    XCTAssertEqual(object["jsonrpc"] as? String, "2.0", file: file, line: line)
    XCTAssertEqual(object["id"] as? Int, id, file: file, line: line)
    XCTAssertNil(object["error"], file: file, line: line)

    let result = try XCTUnwrap(
        object["result"] as? [String: Any],
        file: file,
        line: line
    )
    XCTAssertEqual(
        Set(result.keys),
        Set(["content", "structuredContent"]),
        file: file,
        line: line
    )
    let structuredContent = try XCTUnwrap(
        result["structuredContent"] as? [String: Any],
        file: file,
        line: line
    )
    try assertJSONObjectEqual(
        structuredContent,
        expected,
        file: file,
        line: line
    )

    let content = try XCTUnwrap(
        result["content"] as? [[String: Any]],
        file: file,
        line: line
    )
    XCTAssertEqual(content.count, 1, file: file, line: line)
    XCTAssertEqual(content.first?["type"] as? String, "text", file: file, line: line)
    let text = try XCTUnwrap(
        content.first?["text"] as? String,
        file: file,
        line: line
    )
    let textObject = try XCTUnwrap(
        JSONSerialization.jsonObject(
            with: Data(text.utf8)
        ) as? [String: Any],
        file: file,
        line: line
    )
    try assertJSONObjectEqual(textObject, expected, file: file, line: line)
}

private func assertJSONObjectEqual(
    _ actual: [String: Any],
    _ expected: [String: Any],
    file: StaticString,
    line: UInt
) throws {
    let actualData = try JSONSerialization.data(
        withJSONObject: actual,
        options: [.sortedKeys]
    )
    let expectedData = try JSONSerialization.data(
        withJSONObject: expected,
        options: [.sortedKeys]
    )
    XCTAssertEqual(actualData, expectedData, file: file, line: line)
}
