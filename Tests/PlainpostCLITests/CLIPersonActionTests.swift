import Foundation
import PlainpostCore
import PlainpostProtocolTypes
import PlainpostServiceIPC
import XCTest
@testable import PlainpostCLI

/// The CLI's own mail commands (agent-actions slice 8; design section 14): each is one `PerformAction` on the service's
/// core channel as the person at the terminal, `{origin: human, surface: cli}`, attended and clean, unsigned, naming
/// no grant and putting nothing on the app's undo stack; the service admits it from the CLI's connection.
final class CLIPersonActionTests: XCTestCase {
    private func cli(_ channel: RecordingCoreChannel, output: CLIOutputRecorder) -> PlainpostCLI {
        PlainpostCLI(
            serviceClient: RecordingPlainpostServiceClient(), stdout: output.writeOut, stderr: output.writeError,
            mcpReadLine: { nil }, coreChannel: channel)
    }

    func testEachMailCommandIsOnePerformActionAsThePersonTheServiceAdmitsFromTheCLI() async throws {
        let channel = RecordingCoreChannel(answer: .result(Self.cliDone(["message-1"], mailbox: "Archive")))
        let output = CLIOutputRecorder()
        let cli = cli(channel, output: output)
        let commands: [([String], MailActionsV1.Action)] = [
            (["mail", "mark-read", "message-1"], .mailMarkRead(.init(messageIDs: ["message-1"]))),
            (["mail", "mark-unread", "message-1"], .mailMarkUnread(.init(messageIDs: ["message-1"]))),
            (["mail", "archive", "message-1"], .mailArchive(.init(messageIDs: ["message-1"]))),
            (["mail", "delete", "message-1"], .mailTrash(.init(messageIDs: ["message-1"]))),
            (["label", "add", "message-1", "label-a"], .mailLabelAdd(.init(messageIDs: ["message-1"], labelID: "label-a"))),
            (["label", "remove", "message-1", "label-a"], .mailLabelRemove(.init(messageIDs: ["message-1"], labelID: "label-a"))),
        ]
        for (command, _) in commands {
            let status = try await cli.run(command + ["--json"])
            XCTAssertEqual(status, 0, command.joined(separator: " "))
        }
        let sent = channel.sent
        XCTAssertEqual(sent.count, commands.count)
        XCTAssertEqual(sent.map(\.submit), Array(repeating: true, count: commands.count))
        var keys = Set<String>()
        for (index, request) in sent.enumerated() {
            let perform = try Self.cliPerform(request.envelope)
            XCTAssertEqual(perform.action, commands[index].1)
            XCTAssertEqual(perform.actor, CoreAPIV1.ActionActor(origin: .human, surface: .cli))
            XCTAssertEqual(perform.context, .init(attended: true, tainted: false))
            XCTAssertNil(perform.grant)
            XCTAssertNil(perform.grantID)
            XCTAssertNil(perform.signature)
            XCTAssertNil(perform.approval)
            XCTAssertNil(perform.undoTitle, "a terminal command puts nothing on the app's undo stack")
            XCTAssertNil(perform.undoWindowMs, "it leaves at once")
            keys.insert(perform.idempotencyKey)
        }
        XCTAssertEqual(keys.count, commands.count, "one key per command")

        let archived = try Self.cliObject(output.stdout[2])
        XCTAssertEqual(archived["ok"] as? Bool, true)
        let data = try XCTUnwrap(archived["data"] as? [String: Any])
        XCTAssertEqual(data["service"] as? String, "PlainpostService")
        XCTAssertEqual(data["action"] as? String, "archive")
        XCTAssertEqual(data["message_id"] as? String, "message-1")
        XCTAssertEqual(data["status"] as? String, "done")
        XCTAssertEqual(data["archived"] as? Bool, true)
        XCTAssertEqual(data["mailbox"] as? String, "Archive")
        let deleted = try XCTUnwrap(try Self.cliObject(output.stdout[3])["data"] as? [String: Any])
        XCTAssertEqual(deleted["outcome"] as? String, "moved_to_trash")
        XCTAssertEqual(deleted["deleted"] as? Bool, false)
        let read = try XCTUnwrap(try Self.cliObject(output.stdout[0])["data"] as? [String: Any])
        XCTAssertEqual(read["seen"] as? Bool, true)
    }

    /// The service's admission is what decides: what the CLI sends as the person is admitted from the CLI's connection
    /// and from no other (`PlainpostCoreRequestPolicy.admitsPerform`).
    func testWhatTheCLISendsIsAdmittedFromTheCLIsConnectionOnly() async throws {
        let channel = RecordingCoreChannel(answer: .result(Self.cliDone(["message-1"])))
        _ = try await cli(channel, output: CLIOutputRecorder()).run(["mail", "archive", "message-1", "--json"])
        let envelope = try XCTUnwrap(channel.sent.first?.envelope)
        XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(envelope, mode: .submit, capability: .cli))
        for capability in PlainpostClientCapability.allCases where capability != .cli {
            XCTAssertThrowsError(try PlainpostCoreRequestPolicy.admit(envelope, mode: .submit, capability: capability), "\(capability)")
        }
    }

    func testAPartialChangeSaysWhichTargetsDidntGo() async throws {
        let channel = RecordingCoreChannel(answer: .result(#"{"kind":"ActionResult","actionID":"a","status":"partial","verdict":"allow","targets":[{"id":"message-1","outcome":"done"},{"id":"message-1","outcome":"failed","failure":"Not there."}],"untrusted":false}"#))
        let output = CLIOutputRecorder()
        let status = try await cli(channel, output: output).run(["mail", "archive", "message-1", "--json"])
        XCTAssertEqual(status, 0)
        let data = try XCTUnwrap(try Self.cliObject(try XCTUnwrap(output.stdout.first))["data"] as? [String: Any])
        XCTAssertEqual(data["status"] as? String, "partial")
        XCTAssertEqual((data["targets"] as? [[String: Any]])?.compactMap { $0["failure"] as? String }, ["Not there."])
    }

    // MARK: Smart Inbox batches

    private static let account = AccountID("acc-1")

    private static func listed(
        _ id: String, _ category: SmartCategory, seen: Bool = false, mailbox: String = "INBOX",
        account: AccountID = CLIPersonActionTests.account, deleted: Bool = false
    ) -> MailboxListMessage {
        MailboxListMessage(
            id: MessageID(id), threadID: nil, from: EmailAddress("a@example.test"), subject: "S", preview: "P",
            smartCategory: category, isSeen: seen, mailboxPath: mailbox, isDeleted: deleted, accountID: account)
    }

    func testABatchSelectsTheAccountsSmartInboxMessagesOfItsCategory() {
        let messages = [
            Self.listed("m3", .newsletter),
            Self.listed("m1", .newsletter),
            Self.listed("m2", .newsletter, seen: true),
            Self.listed("m4", .personal),
            Self.listed("m5", .newsletter, account: AccountID("other")),
            Self.listed("m6", .newsletter, deleted: true),
        ]
        XCTAssertEqual(CLISmartInboxBatch.selection(messages, accountID: Self.account, category: .newsletter).map(\.id.rawValue),
                       ["m1", "m3"], "unread newsletters of the account, in ID order")
        XCTAssertEqual(CLISmartInboxBatch.selection(messages, accountID: Self.account, category: .seen).map(\.id.rawValue), ["m2"])
    }

    func testABatchReadsFirstThenMarksDonePerMailboxInBoundedRequests() async throws {
        let unread = (0..<501).map { Self.listed(String(format: "m%03d", $0), .newsletter) }
        let elsewhere = Self.listed("w1", .newsletter, seen: true, mailbox: "Work/Inbox")
        let batch = CLISmartInboxBatch(matching: unread + [elsewhere])
        let steps = batch.steps.map(\.action)
        var read: [[String]] = []
        var done: [(String?, [String])] = []
        for step in steps {
            switch step {
            case .mailMarkRead(let action):
                XCTAssertTrue(done.isEmpty, "every read before any Done")
                read.append(action.messageIDs)
            case .mailArchive(let action): done.append((action.shownIn, action.messageIDs))
            default: XCTFail("\(step)")
            }
        }
        XCTAssertEqual(read.map(\.count), [500, 1], "only the unread are read, 500 at most a request")
        XCTAssertEqual(done.map(\.0), ["INBOX", "INBOX", "Work/Inbox"], "one Done per mailbox, on its copy")
        XCTAssertEqual(done.map(\.1.count), [500, 1, 1])
        XCTAssertEqual(done.last?.1, ["w1"])
    }

    func testABatchRunsAsThePersonAndSaysWhatItDid() async throws {
        let batch = CLISmartInboxBatch(matching: [Self.listed("m1", .newsletter), Self.listed("m2", .newsletter)])
        let channel = RecordingCoreChannel(answers: [
            .result(Self.cliDone(["m1", "m2"])),
            .result(#"{"kind":"ActionResult","actionID":"a","status":"partial","verdict":"allow","targets":[{"id":"m1","outcome":"done"},{"id":"m2","outcome":"failed","failure":"Gone."}],"untrusted":false}"#),
        ])
        guard case .done(let affected, let unprocessed) = await batch.run(CLIPersonActions(channel: channel)) else {
            return XCTFail("expected a result")
        }
        XCTAssertEqual(affected, ["m1"])
        XCTAssertEqual(unprocessed, ["m2"])
        XCTAssertEqual(try channel.sent.map { try Self.cliPerform($0.envelope).action }, [
            .mailMarkRead(.init(messageIDs: ["m1", "m2"])), .mailArchive(.init(messageIDs: ["m1", "m2"], shownIn: "INBOX")),
        ])
        for request in channel.sent {
            XCTAssertNoThrow(try PlainpostCoreRequestPolicy.admit(request.envelope, mode: .submit, capability: .cli))
        }
        let json = CLISmartInboxBatch.json(category: "newsletter", action: "archive_read", affected: affected, unprocessed: unprocessed)
        XCTAssertEqual(json["partial"] as? Bool, true)
        XCTAssertEqual(json["affected_count"] as? Int, 1)
    }

    /// A batch that fails before anything was marked Done fails (locked, unreachable, refused); one that fails after
    /// says what it did and what it didn't reach.
    func testABatchStopsAtTheFirstRequestThatChangesNothing() async throws {
        let first = CLISmartInboxBatch(matching: [Self.listed("m1", .newsletter)])
        for answer: RecordingCoreChannel.Answer in [.channel(.vaultLocked), .channel(.serviceUnavailable)] {
            let channel = RecordingCoreChannel(answer: answer)
            guard case .channel = await first.run(CLIPersonActions(channel: channel)) else { return XCTFail("\(answer)") }
            XCTAssertEqual(channel.sent.count, 1, "nothing after the first failure")
        }
        guard case .refused(let code, _) = await first.run(CLIPersonActions(channel: nil)) else { return XCTFail() }
        XCTAssertEqual(code, "SERVICE_UNAVAILABLE")

        let many = (0..<501).map { Self.listed(String(format: "m%03d", $0), .newsletter, seen: true) }
        let channel = RecordingCoreChannel(answers: [
            .result(Self.cliDone(many.prefix(500).map(\.id.rawValue))), .channel(.serviceUnavailable),
        ])
        guard case .done(let affected, let unprocessed) = await CLISmartInboxBatch(matching: many).run(CLIPersonActions(channel: channel)) else {
            return XCTFail("expected what was done")
        }
        XCTAssertEqual(affected.count, 500)
        XCTAssertEqual(unprocessed, ["m500"])
    }

    func testABatchFromTheCommandLineReadsTheInstalledStoreFirst() async throws {
        let channel = RecordingCoreChannel(answer: .result(Self.cliDone(["m1"])))
        let output = CLIOutputRecorder()
        let status = try await cli(channel, output: output).run(
            ["smart-inbox", "batch", "seen", "--action", "archive-read", "--account", "acc-1", "--json"])
        XCTAssertEqual(status, 1, "no installed store under tests")
        XCTAssertTrue(channel.sent.isEmpty, "nothing changes without the selection")
    }
}

extension XCTestCase {
    /// A core `ActionResult` of `ids` all done.
    static func cliDone(_ ids: [String], mailbox: String? = nil) -> String {
        let targets = ids.map { id in
            #"{"id":"\#(id)","outcome":"done""# + (mailbox.map { #","mailboxPath":"\#($0)""# } ?? "") + "}"
        }.joined(separator: ",")
        return #"{"kind":"ActionResult","actionID":"a1","status":"done","verdict":"allow","targets":[\#(targets)],"untrusted":false}"#
    }

    /// The `PerformAction` in a request envelope the CLI sent.
    static func cliPerform(_ envelope: Data) throws -> CoreAPIV1.PerformAction {
        guard case .performAction(let perform) = try JSONDecoder().decode(CoreAPIV1.RequestEnvelope.self, from: envelope).request else {
            throw PersonActionDecodeError()
        }
        return perform
    }

    static func cliObject(_ line: String) throws -> [String: Any] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: Data(line.utf8)) as? [String: Any])
    }
}

private struct PersonActionDecodeError: Error {}
