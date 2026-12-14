import Foundation
import Synchronization
import XCTest
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
import PlainpostProtocolTypes
@testable import PlainpostNodeMailMode

/// The switch half of a move through the writer core (P6-sw): `AttachNodeAccount`'s answer worded as the Swift
/// switch worded it, on both apps (shared code; the iOS run covers the iPhone's words).
extension NodeAccountMoveTests {
    private struct CoreFailure: Error { let code: CoreAPIV1.CoreErrorCode }

    private final class Recorder: Sendable {
        let requests = Mutex<[CoreAPIV1.Request]>([])
    }

    private func core(_ recorder: Recorder, answer: @escaping @Sendable () throws -> CoreAPIV1.Result) -> NodeAccountMove.CoreAttach {
        NodeAccountMove.CoreAttach(
            submit: { request in
                recorder.requests.withLock { $0.append(request) }
                return try answer()
            },
            errorCode: { ($0 as? CoreFailure)?.code })
    }

    private static func attachResult(_ outcome: CoreAPIV1.AttachNodeAccountResultOutcome, problem: CoreAPIV1.NodeSwitchProblem? = nil) -> CoreAPIV1.Result {
        .attachNodeAccountResult(.init(accountID: "pat", outcome: outcome, problem: problem))
    }

    func testAMovedAccountIsMovedAndTheSwitchSendsOneRequest() async {
        let recorder = Recorder()
        let outcome = await NodeAccountMove.attach(AccountID("pat"), email: "pat@example.test", nodeAccountID: "member-1",
                                                   core: core(recorder) { Self.attachResult(.moved) })
        XCTAssertEqual(outcome, .moved)
        // Only the attach: the app's change replay ends the Direct work from the flip's sourceChanged (P6-e).
        XCTAssertEqual(recorder.requests.withLock { $0 }, [.attachNodeAccount(.init(accountID: "pat", nodeAccountID: "member-1"))])
    }

    func testAPendingSwitchWaits() async {
        let outcome = await NodeAccountMove.attach(AccountID("pat"), email: nil, nodeAccountID: "member-1",
                                                   core: core(Recorder()) { Self.attachResult(.switchPending) })
        XCTAssertEqual(outcome, .switchPending)
    }

    func testANodeTheCoreCantReachYetLeavesTheSwitchPending() async {
        let outcome = await NodeAccountMove.attach(AccountID("pat"), email: nil, nodeAccountID: "member-1",
                                                   core: core(Recorder()) { throw CoreFailure(code: .nodeUnavailable) })
        XCTAssertEqual(outcome, .switchPending)
        // Any other core failure says so, with its code.
        let failed = await NodeAccountMove.attach(AccountID("pat"), email: "pat@example.test", nodeAccountID: "member-1",
                                                  core: core(Recorder()) { throw CoreFailure(code: .storeUnavailable) })
        XCTAssertEqual(failed, .failed(message: "pat@example.test couldn’t be switched to \(PlainpostNodeWording.process.yourName). Try again in a moment.",
                                       code: "core.store_unavailable"))
    }

    func testARefusalIsWordedAsTheSwiftSwitchWordedItWithItsCode() async {
        let problem = CoreAPIV1.NodeSwitchProblem(reason: .refused, code: "provider_kind", reportCode: true)
        let outcome = await NodeAccountMove.attach(AccountID("pat"), email: "pat@example.test", nodeAccountID: "member-1",
                                                   core: core(Recorder()) { Self.attachResult(.failed, problem: problem) })
        XCTAssertEqual(outcome, .failed(
            message: NodeAccountMoveMessages.message(for: NodeAttachAdmission.Refusal.providerKind, email: "pat@example.test"),
            code: "provider_kind"))
        // A code the words explain isn't shown.
        let session = CoreAPIV1.NodeSwitchProblem(reason: .refused, code: "session.noActiveSession", reportCode: false)
        let quiet = await NodeAccountMove.attach(AccountID("pat"), email: nil, nodeAccountID: "member-1",
                                                 core: core(Recorder()) { Self.attachResult(.failed, problem: session) })
        XCTAssertEqual(quiet, .failed(message: NodeAccountMoveMessages.message(for: NodeSessionBrokerError.noActiveSession), code: nil))
    }

    func testEachStoppedSwitchHasTheWordsOfItsReason() {
        func words(_ reason: CoreAPIV1.NodeSwitchProblemReason, _ code: String, report: Bool = false) -> NodeAccountMove.AttachOutcome {
            NodeAccountMove.outcome(of: .init(accountID: "pat", outcome: .failed,
                                              problem: .init(reason: reason, code: code, reportCode: report)),
                                    email: "pat@example.test")
        }
        XCTAssertEqual(words(.notOnDevice, "switch.not_on_device"),
                       .failed(message: "This account is no longer on this \(ThisDevice.name).", code: nil))
        XCTAssertEqual(words(.missingOnNode, "pending.missing_on_node", report: true),
                       .failed(message: NodePendingSwitchRunner.message(for: .missingOnNode), code: "pending.missing_on_node"))
        XCTAssertEqual(words(.ambiguousOnNode, "pending.ambiguous_on_node"),
                       .failed(message: NodePendingSwitchRunner.message(for: .ambiguousOnNode), code: nil))
        XCTAssertEqual(words(.keepsFailing, "node.transport", report: true),
                       .failed(message: NodePendingSwitchRunner.message(for: .keepsFailing), code: "node.transport"))
        // An imported problem without a code, and a code with no Swift error, get the general words.
        XCTAssertEqual(words(.refused, "imported"), .failed(message: NodeAccountMove.genericFailure(email: "pat@example.test"), code: nil))
        XCTAssertEqual(words(.refused, "unexpected", report: true),
                       .failed(message: NodeAccountMove.genericFailure(email: "pat@example.test"), code: "unexpected"))
        // A failed answer without a problem is the core's mistake.
        XCTAssertEqual(NodeAccountMove.outcome(of: .init(accountID: "pat", outcome: .failed), email: nil),
                       .failed(message: NodeAccountMove.genericFailure(email: nil), code: "core.unexpected_result"))
    }

    /// Every code the core's switcher reports names the Swift error it came from: the words match.
    func testEachDiagnosisCodeWordsAsTheErrorItNames() {
        let errors: [Error] = [
            NodeAttachAdmission.Refusal.sourceChanged, NodeAttachAdmission.Refusal.nodeAccountNotReady,
            NodeAttachAdmission.Refusal.identityMismatch, NodeAttachAdmission.Refusal.invalidMailboxes(.duplicateHandle),
            VerifiedNodeAttachContextLoader.Refusal.noTrustedNode, VerifiedNodeAttachContextLoader.Refusal.noMembership,
            NodeSessionBrokerError.unavailable, NodeSessionBrokerError.notAdmitted, NodeSessionBrokerError.noEnrolledNode,
            NodeMailModeStoreError.generationConflict, NodeMailModeStoreError.directSendUnresolved,
            NodeMailModeStoreError.operationUnresolved, AccountMailSourceError.invalidSource,
            NodeSyncClientError.notFound, NodeSyncClientError.conflict, NodeSyncClientError.invalidResponse,
            NodeSyncClientError.transport, NodeSyncClientError.transportAfterDispatch, NodeSyncClientError.cancelled,
            NodeSyncClientError.problem(.unauthorized), NodeSyncClientError.problem(.unavailable, reason: .providerTimeout),
            NodeSyncClientError.problem(.unknown), NodeSyncClientError.problem(.conflict, reason: .providerSignInMismatch),
        ]
        for error in errors {
            let code = NodeAccountSwitchDiagnosis.code(for: error)
            XCTAssertEqual(NodeAccountMoveMessages.message(forCode: code, email: "pat@example.test"),
                           NodeAccountMoveMessages.message(for: error, email: "pat@example.test"), code)
        }
        // The catalog's failures: Swift never coded them (the words say enough); the core names them switch.*.
        XCTAssertEqual(NodeAccountMoveMessages.message(forCode: "switch.account_not_on_node", email: "pat@example.test"),
                       NodeAccountMoveMessages.message(for: NodeAccountSwitch.Failure.accountNotOnNode(email: "pat@example.test")))
        XCTAssertEqual(NodeAccountMoveMessages.message(forCode: "switch.ambiguous_account", email: "pat@example.test"),
                       NodeAccountMoveMessages.message(for: NodeAccountSwitch.Failure.ambiguousAccount(email: "pat@example.test")))
        // The host's failures read as a locked device.
        XCTAssertEqual(NodeAccountMoveMessages.message(forCode: "host.signInUnreadable", email: nil),
                       NodeAccountMoveMessages.message(for: AccountRuntimeError.secretUnavailable))
        XCTAssertNil(NodeAccountSwitchDiagnosis.error(forCode: "session.custody.lane_suspended", email: nil))
        XCTAssertNil(NodeAccountSwitchDiagnosis.error(forCode: "node.not_a_category", email: nil))
    }
}

/// The cut-over of Swift's pending switches into the core (P6-sw), shared by both apps.
final class NodePendingSwitchImportTests: XCTestCase {
    private var defaults: UserDefaults!
    private var suite: String!

    override func setUp() {
        suite = "node-pending-import-\(UUID().uuidString)"
        defaults = UserDefaults(suiteName: suite)
    }

    override func tearDown() {
        defaults.removePersistentDomain(forName: suite)
    }

    private final class Sent: Sendable {
        let requests = Mutex<[CoreAPIV1.Request]>([])
    }

    private struct Refused: Error {}

    func testTheStoredSwitchesGoToTheCoreAndTheKeyGoesOnlyAfterOK() async throws {
        let store = NodePendingSwitchStore(defaults: defaults, plainpostAccountID: "acct-1")
        let recorded = Date(timeIntervalSince1970: 1_700_000_000)
        store.record(AccountID("waiting"), at: recorded)
        store.record(AccountID("stopped"), at: recorded.addingTimeInterval(5))
        store.setProblem(.init(message: "words", code: "pending.missing_on_node"), for: AccountID("stopped"))
        store.record(AccountID("quiet"), at: recorded.addingTimeInterval(9))
        store.setProblem(.init(message: "words", code: nil), for: AccountID("quiet"))
        store.setFailingSince(recorded.addingTimeInterval(60), for: AccountID("quiet"))
        let key = "plainpost.sync-node.pending-switch.v1.acct-1"
        XCTAssertNotNil(defaults.data(forKey: key))

        // A failed import keeps the key.
        await XCTAssertThrowsErrorAsync(try await NodePendingSwitchImport.run(store: store, plainpostAccountID: "acct-1") { _ in throw Refused() })
        XCTAssertNotNil(defaults.data(forKey: key))

        let sent = Sent()
        let imported = try await NodePendingSwitchImport.run(store: store, plainpostAccountID: "acct-1") { request in
            sent.requests.withLock { $0.append(request) }
            return .importNodePendingSwitchesResult(.init(imported: 3))
        }
        XCTAssertEqual(imported, 3)
        XCTAssertNil(defaults.data(forKey: key))
        XCTAssertEqual(sent.requests.withLock { $0 }, [.importNodePendingSwitches(.init(plainpostAccountID: "acct-1", entries: [
            .init(accountID: "waiting", recordedAt: 1_700_000_000),
            .init(accountID: "stopped", recordedAt: 1_700_000_005, problemCode: "pending.missing_on_node"),
            .init(accountID: "quiet", recordedAt: 1_700_000_009, failingSince: 1_700_000_060, problemCode: ""),
        ]))])

        // Nothing stored: nothing is sent.
        let again = try await NodePendingSwitchImport.run(store: store, plainpostAccountID: "acct-1") { _ in
            XCTFail("sent with nothing stored")
            throw Refused()
        }
        XCTAssertEqual(again, 0)
    }

    func testAnUnexpectedAnswerOrANewRecordKeepsTheKey() async throws {
        let store = NodePendingSwitchStore(defaults: defaults, plainpostAccountID: "device")
        store.record(AccountID("a"))
        await XCTAssertThrowsErrorAsync(try await NodePendingSwitchImport.run(store: store, plainpostAccountID: "device") { _ in
            .attachNodeAccountResult(.init(accountID: "a", outcome: .moved))
        })
        XCTAssertEqual(store.load().map(\.accountID), [AccountID("a")])
        // A switch recorded while the import ran stays for the next import.
        _ = try await NodePendingSwitchImport.run(store: store, plainpostAccountID: "device") { _ in
            store.record(AccountID("b"))
            return .importNodePendingSwitchesResult(.init(imported: 1))
        }
        XCTAssertEqual(store.load().map(\.accountID), [AccountID("a"), AccountID("b")])
    }
}

private func XCTAssertThrowsErrorAsync<T>(_ expression: @autoclosure () async throws -> T, file: StaticString = #filePath, line: UInt = #line) async {
    do {
        _ = try await expression()
        XCTFail("no error thrown", file: file, line: line)
    } catch {}
}
