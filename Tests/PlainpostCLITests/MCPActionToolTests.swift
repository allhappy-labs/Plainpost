import CryptoKit
import Foundation
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostServiceIPC
import XCTest
@testable import PlainpostCLI

/// The MCP server's action tools (agent-actions slice 7): a call of a contract ID is one `PerformAction` over the
/// service's core channel, signed with the client's key under the grant its key names, as the outside agent the
/// service admits from the CLI; the core's answer comes back as the tool's result, a queue verdict as queued for the
/// person's approval (#71).
final class MCPActionToolTests: XCTestCase {
    private static let now = Date(timeIntervalSince1970: 1_795_255_200)

    private func cli(
        lines: [String], channel: RecordingCoreChannel?, keys: InMemoryMCPClientKeyStore, output: CLIOutputRecorder,
        now: Date = MCPActionToolTests.now
    ) -> PlainpostCLI {
        PlainpostCLI(
            serviceClient: RecordingPlainpostServiceClient(), stdout: output.writeOut, stderr: output.writeError,
            mcpReadLine: MCPLineInput(lines).next, coreChannel: channel, mcpKeys: keys, now: { now })
    }

    private static func call(_ id: Int, _ name: String, _ arguments: String) -> String {
        #"{"jsonrpc":"2.0","id":\#(id),"method":"tools/call","params":{"name":"\#(name)","arguments":\#(arguments)}}"#
    }

    private static func object(_ line: String) throws -> [String: Any] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: Data(line.utf8)) as? [String: Any])
    }

    func testAnActionToolIsOneSignedPerformActionTheServiceAdmitsFromTheCLI() async throws {
        let key = P256.Signing.PrivateKey()
        let keys = InMemoryMCPClientKeyStore(keys: ["claude": key])
        let channel = RecordingCoreChannel(answer: .result(#"{"kind":"ActionResult","actionID":"a1","status":"done","verdict":"allow","targets":[{"id":"m1","outcome":"done","accountID":"acct"},{"id":"m2","outcome":"notFound"}],"untrusted":false}"#))
        let output = CLIOutputRecorder()
        let status = try await cli(
            lines: [Self.call(1, "mail.archive", #"{"messageIDs":["m1","m2"],"shownIn":"INBOX"}"#),
                    Self.call(2, "mail.label_add", #"{"messageIDs":["m1"],"labelID":"l1"}"#)],
            channel: channel, keys: keys, output: output
        ).run(["mcp", "serve", "--client", "claude"])
        XCTAssertEqual(status, 0)

        let sent = channel.sent
        XCTAssertEqual(sent.count, 2)
        XCTAssertEqual(sent.map(\.submit), [true, true])
        let agentKey = Base64URL.encode(key.publicKey.x963Representation)
        var sequences: [Int] = []
        for (index, request) in sent.enumerated() {
            // What the service's admission takes from the CLI's connection.
            guard case .performAction(let perform) = try PlainpostCoreRequestPolicy.admit(request.envelope, mode: .submit, capability: .cli) else {
                return XCTFail("not a PerformAction")
            }
            XCTAssertEqual(perform.actor, CoreAPIV1.ActionActor(origin: .agent, surface: .mcp))
            XCTAssertNil(perform.grant)
            XCTAssertNil(perform.approval)
            XCTAssertEqual(perform.grantID, AgentGrantIdentity.grantID(agentKey: agentKey))
            XCTAssertEqual(perform.context, .init(attended: false, tainted: true))
            // The core titles the undo with the grant's label before these (core/actions GrantUndoTitle).
            XCTAssertEqual(perform.undoTitle, index == 0 ? "Mark Done" : "Add label")
            let signature = try XCTUnwrap(perform.signature)
            XCTAssertEqual(signature.issuedAt, "2026-11-21T10:00:00Z")
            let transcript = try AgentRequestSigning.transcript(of: perform, sequence: signature.sequence, issuedAt: signature.issuedAt)
            let value = try P256.Signing.ECDSASignature(rawRepresentation: XCTUnwrap(Base64URL.decode(signature.value)))
            XCTAssertTrue(key.publicKey.isValidSignature(value, for: transcript), "the core verifies the client's key")
            sequences.append(signature.sequence)
        }
        guard case .performAction(let first) = try PlainpostCoreRequestPolicy.admit(sent[0].envelope, mode: .submit, capability: .cli) else { return }
        XCTAssertEqual(first.action, .mailArchive(.init(messageIDs: ["m1", "m2"], shownIn: "INBOX")))
        XCTAssertGreaterThan(sequences[1], sequences[0], "each request is above the last")
        XCTAssertEqual(keys.lastSequence(for: "claude"), sequences[1])

        let answer = try Self.object(try XCTUnwrap(output.stdout.first))
        let result = try XCTUnwrap(answer["result"] as? [String: Any])
        let content = try XCTUnwrap(result["structuredContent"] as? [String: Any])
        XCTAssertEqual(content["action"] as? String, "mail.archive")
        XCTAssertEqual(content["status"] as? String, "done")
        XCTAssertEqual((content["targets"] as? [[String: Any]])?.map { $0["outcome"] as? String }, ["done", "notFound"])
    }

    /// A queue verdict (over the outside agent's limit, or a change a person must approve) is held in Plainpost's
    /// approval queue (#71): the result says it is queued, with the approval's ID to poll. One the queue couldn't take
    /// (full for this client) is an error that says to wait.
    func testAQueueVerdictIsQueuedForApprovalWithItsID() async throws {
        let keys = InMemoryMCPClientKeyStore(keys: ["default": P256.Signing.PrivateKey()])
        let channel = RecordingCoreChannel(answer: .result(#"{"kind":"ActionResult","actionID":"mail.archive","status":"waitingForApproval","verdict":"queue","reason":"bulk_change","card":{"targetCount":30},"targets":[],"untrusted":false,"approvalID":"ea3addeb-4a68-59e2-8c85-3e8ad44bdd04","approvalExpiresAt":1795341600}"#))
        let output = CLIOutputRecorder()
        _ = try await cli(lines: [Self.call(7, "mail.archive", #"{"messageIDs":["m1"]}"#)], channel: channel, keys: keys, output: output)
            .run(["mcp", "serve"])

        let result = try XCTUnwrap(try Self.object(try XCTUnwrap(output.stdout.first))["result"] as? [String: Any])
        let content = try XCTUnwrap(result["structuredContent"] as? [String: Any])
        XCTAssertEqual(content["status"] as? String, "queued_for_approval")
        XCTAssertEqual(content["approval_id"] as? String, "ea3addeb-4a68-59e2-8c85-3e8ad44bdd04")
        XCTAssertEqual(content["expires_at"] as? String, "2026-11-22T10:00:00Z")
        XCTAssertEqual(content["targets"] as? Int, 30)
        XCTAssertEqual(content["message"] as? String, MCPActionCaller.queuedForApprovalMessage)

        let full = RecordingCoreChannel(answer: .result(#"{"kind":"ActionResult","actionID":"a1","status":"denied","verdict":"queue","reason":"approval_queue_full","targets":[],"untrusted":false}"#))
        let fullOutput = CLIOutputRecorder()
        _ = try await cli(lines: [Self.call(8, "mail.trash", #"{"messageIDs":["m1"]}"#)], channel: full, keys: keys, output: fullOutput)
            .run(["mcp", "serve"])
        let error = try XCTUnwrap(try Self.object(try XCTUnwrap(fullOutput.stdout.first))["error"] as? [String: Any])
        XCTAssertEqual(error["code"] as? Int, -32003)
        XCTAssertEqual(error["message"] as? String, MCPActionCaller.needsApprovalMessage)
        XCTAssertEqual((error["data"] as? [String: Any])?["code"] as? String, "NEEDS_APPROVAL")
        XCTAssertEqual((error["data"] as? [String: Any])?["reason"] as? String, "approval_queue_full")
    }

    /// `email.approval_status` reads only this client's approvals (by its grant), needs the change class, and says
    /// what the person answered and what changed.
    func testTheApprovalStatusToolReadsOnlyThisClientsApprovals() throws {
        XCTAssertEqual(MCPGrantGate.capability(forTool: "email.approval_status"), .change)
        XCTAssertTrue(MCPToolRegistry.default.tools.contains { $0.name == "email.approval_status" && $0.annotations.readOnlyHint })
        let mine = "7c1e2d3f-4a5b-5c6d-8e7f-90a1b2c3d4e5"
        func record(_ grantID: String?, state: CoreAPIV1.ActionApprovalState) -> CoreAPIV1.ActionApprovalRecord {
            CoreAPIV1.ActionApprovalRecord(
                approvalID: "ea3addeb-4a68-59e2-8c85-3e8ad44bdd04", actionID: "mail.archive",
                action: .mailArchive(.init(messageIDs: ["m1"])), actor: .init(origin: .agent, surface: .mcp, grantID: grantID),
                card: .init(targetCount: 1), accountIDs: ["acct"], createdAt: 1_795_255_200, expiresAt: 1_795_341_600, state: state,
                answeredAt: state == .waiting ? nil : 1_795_258_800,
                result: state == .approved ? .init(actionID: "mail.archive", status: .done, verdict: .queue,
                                                   targets: [.init(id: "m1", outcome: .done)], untrusted: false) : nil)
        }
        XCTAssertNil(MCPActionCaller.ownApproval([record("another-grant", state: .waiting)], grantID: mine))
        XCTAssertNil(MCPActionCaller.ownApproval([record(nil, state: .waiting)], grantID: mine))
        let approved = try XCTUnwrap(MCPActionCaller.ownApproval([record(mine, state: .approved)], grantID: mine))
        let payload = MCPActionCaller.approvalStatusJSON(approved)
        XCTAssertEqual(payload["state"] as? String, "approved")
        XCTAssertEqual(payload["answered_at"] as? String, "2026-11-21T11:00:00Z")
        XCTAssertEqual((payload["result"] as? [String: Any])?["status"] as? String, "done")
        XCTAssertEqual(((payload["result"] as? [String: Any])?["targets"] as? [[String: Any]])?.first?["outcome"] as? String, "done")
    }

    /// The grant's refusals say what the person can do; a request the core doesn't take as the grant's (`forbidden`:
    /// not approved yet, a bad signature, a replay) says to approve the client.
    func testTheGrantsRefusalsAreErrorsThatSayWhatToDo() async throws {
        let answers: [(RecordingCoreChannel.Answer, String, String)] = [
            (.result(#"{"kind":"ActionResult","actionID":"a1","status":"denied","verdict":"deny","reason":"grant_revoked","targets":[],"untrusted":false}"#), "PERMISSION_DENIED", "--new-key"),
            (.result(#"{"kind":"ActionResult","actionID":"a1","status":"denied","verdict":"deny","reason":"capability_not_granted","targets":[],"untrusted":false}"#), "PERMISSION_DENIED", "isn't approved to change mail"),
            (.error(#"{"code":"forbidden","message":"the request's signature is not the grant's"}"#), "NOT_APPROVED", "Connected clients"),
            (.channel(.invalidRequest), "INVALID_REQUEST", "refused"),
            (.channel(.serviceUnavailable), "SERVICE_UNAVAILABLE", "isn't reachable"),
        ]
        for (answer, code, words) in answers {
            let keys = InMemoryMCPClientKeyStore(keys: ["default": P256.Signing.PrivateKey()])
            let output = CLIOutputRecorder()
            _ = try await cli(lines: [Self.call(1, "mail.mark_read", #"{"messageIDs":["m1"]}"#)],
                              channel: RecordingCoreChannel(answer: answer), keys: keys, output: output).run(["mcp", "serve"])
            let error = try XCTUnwrap(try Self.object(try XCTUnwrap(output.stdout.first))["error"] as? [String: Any], code)
            XCTAssertEqual((error["data"] as? [String: Any])?["code"] as? String, code)
            XCTAssertTrue((error["message"] as? String ?? "").contains(words), "\(code): \(error)")
        }
    }

    /// A retry of a change held for approval (#71) answers how the person's answer ended: declined, expired before an
    /// answer, refused at approval, or what the approved run did. The agent reads which, never "needs approval" again.
    func testARetryOfAnAnsweredHeldChangeSaysHowItEnded() async throws {
        let denied: [(String, String, String)] = [
            ("queue", "approval_denied", "declined this change"),
            ("queue", "approval_expired", "expired before anyone answered"),
            ("deny", "approval_denied", "declined this change"),
            ("queue", "source_changed", "changed after this change was asked for"),
            ("queue", "no_targets", "aren't in Plainpost any more"),
            ("queue", "grant_revoked", "--new-key"),
        ]
        for (verdict, reason, words) in denied {
            let keys = InMemoryMCPClientKeyStore(keys: ["default": P256.Signing.PrivateKey()])
            let output = CLIOutputRecorder()
            let answer = #"{"kind":"ActionResult","actionID":"a1","status":"denied","verdict":"\#(verdict)","reason":"\#(reason)","targets":[],"untrusted":false,"approvalID":"ea3addeb-4a68-59e2-8c85-3e8ad44bdd04"}"#
            _ = try await cli(lines: [Self.call(1, "mail.trash", #"{"messageIDs":["m1"]}"#)],
                              channel: RecordingCoreChannel(answer: .result(answer)), keys: keys, output: output).run(["mcp", "serve"])
            let error = try XCTUnwrap(try Self.object(try XCTUnwrap(output.stdout.first))["error"] as? [String: Any], reason)
            let data = error["data"] as? [String: Any]
            XCTAssertEqual(data?["code"] as? String, "PERMISSION_DENIED", "\(verdict)/\(reason): \(error)")
            XCTAssertEqual(data?["reason"] as? String, reason)
            XCTAssertEqual(data?["approval_id"] as? String, "ea3addeb-4a68-59e2-8c85-3e8ad44bdd04")
            XCTAssertTrue((error["message"] as? String ?? "").contains(words), "\(verdict)/\(reason): \(error)")
            XCTAssertTrue((error["message"] as? String ?? "").contains("Nothing was changed"), "\(reason): \(error)")
        }

        let keys = InMemoryMCPClientKeyStore(keys: ["default": P256.Signing.PrivateKey()])
        let output = CLIOutputRecorder()
        let approved = #"{"kind":"ActionResult","actionID":"a1","status":"done","verdict":"queue","targets":[{"id":"m1","outcome":"done","accountID":"acct"}],"untrusted":false,"approvalID":"ea3addeb-4a68-59e2-8c85-3e8ad44bdd04"}"#
        _ = try await cli(lines: [Self.call(2, "mail.trash", #"{"messageIDs":["m1"]}"#)],
                          channel: RecordingCoreChannel(answer: .result(approved)), keys: keys, output: output).run(["mcp", "serve"])
        let result = try XCTUnwrap(try Self.object(try XCTUnwrap(output.stdout.first))["result"] as? [String: Any])
        let content = try XCTUnwrap(result["structuredContent"] as? [String: Any])
        XCTAssertEqual(content["status"] as? String, "done")
        XCTAssertEqual(content["approval_id"] as? String, "ea3addeb-4a68-59e2-8c85-3e8ad44bdd04", "the approved run's result names its approval")
    }

    private static func performs(_ channel: RecordingCoreChannel) throws -> [CoreAPIV1.PerformAction] {
        try channel.sent.map {
            guard case .performAction(let perform) = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: $0.envelope).request else {
                throw MCPActionArgumentError()
            }
            return perform
        }
    }

    /// A used sequence or a stale clock is the client's to fix: it signs the same request again once, with the same
    /// idempotency key, a new sequence and the current time (security review S3).
    func testARefusedSequenceOrClockIsSignedAgainOnceWithTheSameKey() async throws {
        for reason in ["sequence_replayed", "issued_at_skew"] {
            let keys = InMemoryMCPClientKeyStore(keys: ["default": P256.Signing.PrivateKey()])
            let channel = RecordingCoreChannel(answers: [
                .error(#"{"code":"forbidden","message":"no","agentRefusal":"\#(reason)"}"#),
                .result(#"{"kind":"ActionResult","actionID":"a1","status":"done","verdict":"allow","targets":[{"id":"m1","outcome":"done","accountID":"acct"}],"untrusted":false}"#),
            ])
            let output = CLIOutputRecorder()
            _ = try await cli(lines: [Self.call(1, "mail.flag", #"{"messageIDs":["m1"]}"#)], channel: channel, keys: keys, output: output)
                .run(["mcp", "serve"])
            let sent = try Self.performs(channel)
            XCTAssertEqual(sent.count, 2, reason)
            XCTAssertEqual(sent[0].idempotencyKey, sent[1].idempotencyKey, "the same request: \(reason)")
            XCTAssertGreaterThan(try XCTUnwrap(sent[1].signature).sequence, try XCTUnwrap(sent[0].signature).sequence, reason)
            let reply = try Self.object(try XCTUnwrap(output.stdout.first))
            XCTAssertNotNil(reply["result"], "\(reason): \(reply)")
        }
    }

    /// Refused again, the error says what went wrong, apart from not being approved; an unknown grant or a signature
    /// that isn't the grant's is never retried.
    func testTheGrantsSignatureRefusalsSayWhichTheyAre() async throws {
        let cases: [(reason: String, code: String, words: String, sends: Int)] = [
            ("sequence_replayed", "REPLAYED", "another MCP server for this client", 2),
            ("issued_at_skew", "CLOCK_SKEW", "this Mac's clock", 2),
            ("unknown_grant", "NOT_APPROVED", "approve the client in Plainpost's Settings", 1),
            ("bad_signature", "BAD_SIGNATURE", "--new-key", 1),
        ]
        for c in cases {
            let keys = InMemoryMCPClientKeyStore(keys: ["default": P256.Signing.PrivateKey()])
            let channel = RecordingCoreChannel(answer: .error(#"{"code":"forbidden","message":"no","agentRefusal":"\#(c.reason)"}"#))
            let output = CLIOutputRecorder()
            _ = try await cli(lines: [Self.call(1, "mail.flag", #"{"messageIDs":["m1"]}"#)], channel: channel, keys: keys, output: output)
                .run(["mcp", "serve"])
            XCTAssertEqual(channel.sent.count, c.sends, c.reason)
            let error = try XCTUnwrap(try Self.object(try XCTUnwrap(output.stdout.first))["error"] as? [String: Any], c.reason)
            XCTAssertEqual((error["data"] as? [String: Any])?["code"] as? String, c.code, "\(c.reason): \(error)")
            XCTAssertTrue((error["message"] as? String ?? "").contains(c.words), "\(c.reason): \(error)")
            XCTAssertTrue((error["message"] as? String ?? "").contains("Nothing was changed."), "\(c.reason): \(error)")
        }
    }

    /// Without a key for the client, or with arguments that aren't the action's, nothing is sent.
    func testAnUnpairedClientOrBadArgumentsSendNothing() async throws {
        let channel = RecordingCoreChannel(answer: .result("{}"))
        let output = CLIOutputRecorder()
        _ = try await cli(
            lines: [Self.call(1, "mail.flag", #"{"messageIDs":["m1"]}"#)],
            channel: channel, keys: InMemoryMCPClientKeyStore(), output: output
        ).run(["mcp", "serve", "--client", "cursor"])
        let notPaired = try XCTUnwrap(try Self.object(try XCTUnwrap(output.stdout.first))["error"] as? [String: Any])
        XCTAssertEqual((notPaired["data"] as? [String: Any])?["code"] as? String, "NOT_PAIRED")
        XCTAssertTrue((notPaired["message"] as? String ?? "").contains("plainpost mcp pair --client 'cursor'"))

        let paired = InMemoryMCPClientKeyStore(keys: ["default": P256.Signing.PrivateKey()])
        let refusals = CLIOutputRecorder()
        _ = try await cli(lines: [
            Self.call(1, "mail.move", #"{"messageIDs":["m1"]}"#),
            Self.call(2, "mail.archive", #"{"messageIDs":[]}"#),
            Self.call(3, "mail.archive", #"{"messageIDs":["m1"],"kind":"mail.trash"}"#),
            Self.call(4, "mail.archive", #"{"messageIDs":["m1"],"grant":{}}"#),
        ], channel: channel, keys: paired, output: refusals).run(["mcp", "serve"])
        XCTAssertEqual(refusals.stdout.count, 4)
        XCTAssertTrue(refusals.stdout.allSatisfy { $0.contains("-32602") }, refusals.stdout.joined())
        XCTAssertTrue(channel.sent.isEmpty)
    }

    /// `plainpost mcp pair` makes the client's key once (and again only with --new-key) and prints the pairing code
    /// Settings takes, with the grant ID the key will hold.
    func testPairPrintsTheClientsPairingCodeAndKeepsItsKey() async throws {
        let keys = InMemoryMCPClientKeyStore()
        func pair(_ arguments: [String]) async throws -> [String: Any] {
            let output = CLIOutputRecorder()
            let status = try await cli(lines: [], channel: nil, keys: keys, output: output).run(["mcp", "pair"] + arguments)
            XCTAssertEqual(status, 0)
            return try XCTUnwrap(try Self.object(try XCTUnwrap(output.stdout.last))["data"] as? [String: Any])
        }
        let first = try await pair(["--client", "Claude Desktop"])
        let code = try XCTUnwrap(AgentClientPairingCode(text: try XCTUnwrap(first["pairing_code"] as? String)))
        XCTAssertEqual(code.clientName, "Claude Desktop")
        XCTAssertEqual(first["fingerprint"] as? String, code.fingerprint)
        XCTAssertEqual(first["grant_id"] as? String, code.grantID)
        let stored = try XCTUnwrap(try keys.key(for: "Claude Desktop"))
        XCTAssertEqual(stored.agentKey, code.agentKey)

        let again = try await pair(["--client", "Claude Desktop"])
        XCTAssertEqual(again["pairing_code"] as? String, first["pairing_code"] as? String)
        let renewed = try await pair(["--client", "Claude Desktop", "--new-key"])
        XCTAssertNotEqual(renewed["pairing_code"] as? String, first["pairing_code"] as? String)

        let output = CLIOutputRecorder()
        let refused = try await cli(lines: [], channel: nil, keys: keys, output: output).run(["mcp", "pair", "--client", ""])
        XCTAssertEqual(refused, 1)
    }

    /// A client's name in a printed command is always one shell word, whatever it holds (security review N2).
    func testAClientsNameIsAlwaysSingleQuotedInACommand() async throws {
        XCTAssertEqual(MCPActionCaller.quoted("default"), "'default'")
        XCTAssertEqual(MCPActionCaller.quoted("Claude Desktop"), "'Claude Desktop'")
        XCTAssertEqual(MCPActionCaller.quoted("it's"), #"'it'\''s'"#)
        XCTAssertEqual(MCPActionCaller.quoted("$(touch /tmp/x)`id`;rm"), "'$(touch /tmp/x)`id`;rm'")
        let output = CLIOutputRecorder()
        _ = try await cli(lines: [], channel: nil, keys: InMemoryMCPClientKeyStore(), output: output)
            .run(["mcp", "pair", "--client", "a;b"])
        let next = try XCTUnwrap((try Self.object(try XCTUnwrap(output.stdout.last))["data"] as? [String: Any])?["next"] as? String)
        XCTAssertTrue(next.contains("plainpost mcp serve --client 'a;b'"), next)
    }

    /// The sequence never goes back: above the last recorded and at least the clock in milliseconds.
    func testTheSequenceIsAboveTheLastAndTheClock() {
        XCTAssertEqual(MCPClientKeyRecord.next(after: 0, now: Self.now), 1_795_255_200_000)
        XCTAssertEqual(MCPClientKeyRecord.next(after: 1_795_255_200_000, now: Self.now), 1_795_255_200_001)
        XCTAssertEqual(MCPClientKeyRecord.next(after: 2_000_000_000_000, now: Self.now), 2_000_000_000_001)
        XCTAssertEqual(MCPClientKeyRecord.next(after: AgentRequestSigning.maximumSequence, now: Self.now), AgentRequestSigning.maximumSequence)
    }
}

/// The service's core channel as the CLI sees it: records each envelope and answers one way.
final class RecordingCoreChannel: PlainpostCoreRequestChannel, @unchecked Sendable {
    enum Answer {
        case result(String)
        case error(String)
        case channel(PlainpostServiceClientError)
    }

    private let lock = NSLock()
    private var recorded: [(envelope: Data, submit: Bool)] = []
    private var answers: [Answer]

    init(answer: Answer) {
        answers = [answer]
    }

    /// One answer per request, in order; the last again after.
    init(answers: [Answer]) {
        self.answers = answers
    }

    var sent: [(envelope: Data, submit: Bool)] { lock.withLock { recorded } }

    func performCoreRequest(_ envelope: Data, submit: Bool) async throws -> Data {
        let answer = lock.withLock {
            recorded.append((envelope, submit))
            return answers.count > 1 ? answers.removeFirst() : answers[0]
        }
        switch answer {
        case .result(let result): return Data(#"{"ok":true,"result":\#(result)}"#.utf8)
        case .error(let error): return Data(#"{"ok":false,"error":\#(error)}"#.utf8)
        case .channel(let error): throw error
        }
    }

    func performCoreRequestBlocking(_ envelope: Data) throws -> Data {
        throw PlainpostServiceClientError.serviceUnavailable
    }
}

/// The installed store: a Secure Enclave key per client, its wrapped form and last sequence in a file only the person
/// reads, never a keychain item (the CLI is a client of the service's vault).
final class SecureEnclaveMCPClientKeyStoreTests: XCTestCase {
    func testAClientsKeyStaysInTheEnclaveAndItsSequenceIsKept() throws {
        try XCTSkipUnless(SecureEnclave.isAvailable, "no Secure Enclave on this Mac")
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("mcp-keys-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let store = SecureEnclaveMCPClientKeyStore(directory: directory)
        XCTAssertNil(try store.key(for: "claude"))

        let made = try store.makeKey(for: "claude")
        let files = try FileManager.default.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil)
        XCTAssertEqual(files.count, 1)
        let permissions = try FileManager.default.attributesOfItem(atPath: files[0].path)[.posixPermissions] as? Int
        XCTAssertEqual(permissions, 0o600)
        XCTAssertTrue(try String(contentsOf: files[0], encoding: .utf8).contains(#""clientName":"claude""#))

        let loaded = try XCTUnwrap(try store.key(for: "claude"))
        XCTAssertEqual(loaded.agentKey, made.agentKey)
        let message = Data("transcript".utf8)
        XCTAssertTrue(made.publicKey.isValidSignature(try loaded.sign(message), for: message))
        XCTAssertNil(try store.key(for: "cursor"))

        let now = Date(timeIntervalSince1970: 1_795_255_200)
        let first = try store.nextSequence(for: "claude", now: now)
        XCTAssertEqual(try store.nextSequence(for: "claude", now: now), first + 1)

        try Data("{}".utf8).write(to: files[0])
        XCTAssertThrowsError(try store.key(for: "claude"))
    }

    /// The key's record is the person's alone from the moment it exists (security review N1): written 0600 from its
    /// creation, never made readable and then narrowed, and a folder a looser build made is narrowed to 0700.
    func testTheRecordIsWrittenOnlyThePersonCanReadAndItsFolderTightened() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("mcp-keys-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o755])
        let store = SecureEnclaveMCPClientKeyStore(directory: directory)
        let url = store.recordURL(for: "claude")
        try JSONEncoder().encode(MCPClientKeyRecord(clientName: "claude", key: "unused", lastSequence: 0)).write(to: url)
        try FileManager.default.setAttributes([.posixPermissions: 0o644], ofItemAtPath: url.path)

        _ = try store.nextSequence(for: "claude", now: Date(timeIntervalSince1970: 1_795_255_200))
        func permissions(_ path: String) throws -> Int? {
            try FileManager.default.attributesOfItem(atPath: path)[.posixPermissions] as? Int
        }
        XCTAssertEqual(try permissions(url.path), 0o600)
        XCTAssertEqual(try permissions(directory.path), 0o700)
        let leftovers = try FileManager.default.contentsOfDirectory(atPath: directory.path).filter { !$0.hasSuffix(".json") && !$0.hasSuffix(".lock") }
        XCTAssertEqual(leftovers, [], "no temporary file is left")
        for name in try FileManager.default.contentsOfDirectory(atPath: directory.path) {
            XCTAssertEqual(try permissions(directory.appendingPathComponent(name).path), 0o600, name)
        }
    }

    /// Two MCP servers for one client (each its own process, each its own store over the same file) never sign the same
    /// sequence: the read and the write of the last one are under a lock on the file (security review S3).
    func testConcurrentServersForOneClientNeverShareASequence() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("mcp-keys-\(UUID().uuidString)", isDirectory: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        let record = MCPClientKeyRecord(clientName: "claude", key: "unused", lastSequence: 0)
        try JSONEncoder().encode(record).write(to: SecureEnclaveMCPClientKeyStore(directory: directory).recordURL(for: "claude"))
        let stores = (0..<4).map { _ in SecureEnclaveMCPClientKeyStore(directory: directory) }
        let now = Date(timeIntervalSince1970: 1_795_255_200)
        final class Collected: @unchecked Sendable {
            let lock = NSLock()
            var sequences: [Int] = []
            var failures: [String] = []
        }
        let collected = Collected()
        DispatchQueue.concurrentPerform(iterations: 200) { index in
            do {
                let next = try stores[index % stores.count].nextSequence(for: "claude", now: now)
                collected.lock.withLock { collected.sequences.append(next) }
            } catch {
                collected.lock.withLock { collected.failures.append("\(error)") }
            }
        }
        let (sequences, failures) = collected.lock.withLock { (collected.sequences, collected.failures) }
        XCTAssertEqual(failures, [])
        XCTAssertEqual(sequences.count, 200)
        XCTAssertEqual(Set(sequences).count, 200, "a sequence was signed twice")
        XCTAssertEqual(sequences.max(), 1_795_255_200_000 + 199)
    }
}
