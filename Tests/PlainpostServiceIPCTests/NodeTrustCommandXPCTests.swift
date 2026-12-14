import Foundation
import XCTest
@testable import PlainpostSecrets
@testable import PlainpostServiceIPC
@testable import PlainpostServiceRuntime

/// The Mac app's Node-account trust actions over XPC (Batch 5): every command and reply
/// round-trips, the join code never shows in a description, only the app may call, and the
/// listener hands the decoded command to the service's runner.
final class NodeTrustCommandXPCTests: XCTestCase {
    static let allCommands: [PlainpostNodeTrustCommand] = [
        .state, .checkNow, .setUp(capabilityID: Data((1 ... 16).map { UInt8($0) }), label: "Olha's Mac", noOperatorAdmission: true), .resumeSetUp,
        .join(code: "plainpost-join:v1?o=x&s=secret", label: "Olha's Mac"), .pollJoin, .createCode, .waitForJoinRequest,
        .approveJoin(authenticated: true), .cancelCode, .removeDevice(deviceID: "d1", authenticated: true),
        .erase(confirmation: "ERASE SYNC NODE", authenticated: true), .acknowledgeNotices,
    ]

    func testEveryCommandRoundTrips() throws {
        for command in Self.allCommands {
            XCTAssertEqual(try PlainpostNodeTrustCommand.decode(command.encoded()), command)
        }
    }

    func testEveryReplyRoundTrips() throws {
        let request = PlainpostNodeTrustReply.JoinRequest(deviceID: "d2", platform: "macos", label: "Olha's Mac", existingMember: false)
        let state = PlainpostNodeAccountState(
            membership: .member, hasSession: true, host: "node.example.ts.net",
            devices: [.init(id: "d1", platform: "ios", label: nil, isThisDevice: true)],
            sync: .rollback(resent: 2, waitingForOtherDevices: true), joinPending: false, setUpPending: false,
            notices: [.init(kind: .addedBySetupTool, deviceLabel: "iPad", platform: "ios")]
        )
        let outcomes: [PlainpostNodeTrustReply.Outcome] = [
            .none, .setUp, .joinRequested, .joinWaiting, .joined,
            .code(.init(url: "plainpost-join:v1?s=secret", expiresAt: Date(timeIntervalSince1970: 1_800_000_000))),
            .waitingForRequest, .joinRequest(request), .approved(request), .removed(deviceID: "d2"), .erased,
        ]
        for outcome in outcomes {
            let reply = PlainpostNodeTrustReply(state: state, outcome: outcome)
            XCTAssertEqual(try PlainpostNodeTrustReply.decode(reply.encoded()), reply)
        }
        for sync: PlainpostNodeAccountState.Sync in [.current, .fork, .unreachable, .notReady, .failed] {
            var other = state
            other.sync = sync
            XCTAssertEqual(try PlainpostNodeTrustReply.decode(PlainpostNodeTrustReply(state: other).encoded()).state.sync, sync)
        }
        for failure in [PlainpostNodeTrustFailure.notAuthenticated, .expired, .eraseNeedsOperator, .busy] {
            XCTAssertEqual(try PlainpostNodeTrustReply.decode(PlainpostNodeTrustReply(state: .none, failure: failure).encoded()).failure, failure)
        }
    }

    /// #76: a command for a named membership goes out as version 7 and round-trips; one labelled lower is never read,
    /// so an older service refuses it rather than acting on its active membership. Its description stays redacted.
    func testACommandForAMembershipIsVersionSeven() throws {
        let commands: [PlainpostNodeTrustCommand] = [
            .forMembership(accountID: "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b", command: .removeDevice(deviceID: "d1", authenticated: true)),
            PlainpostNodeTrustCommand.join(code: "plainpost-join:v1?o=x&s=secret", label: "Mac").scoped(to: "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"),
            PlainpostNodeTrustCommand.notificationsState.scoped(to: "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"),
        ]
        for command in commands {
            let wire = try command.encoded()
            XCTAssertTrue(String(decoding: wire, as: UTF8.self).contains("\"version\":7"))
            XCTAssertEqual(try PlainpostNodeTrustCommand.decode(wire), command)
            XCTAssertThrowsError(try PlainpostNodeTrustCommand.decode(Data(String(decoding: wire, as: UTF8.self).replacingOccurrences(of: "\"version\":7", with: "\"version\":1").utf8)))
            XCTAssertFalse(command.description.contains("secret"))
        }
        XCTAssertEqual(PlainpostNodeTrustCommand.checkNow.scoped(to: nil), .checkNow)
        XCTAssertEqual(commands[0].scoped(to: "b"), .forMembership(accountID: "b", command: .removeDevice(deviceID: "d1", authenticated: true)), "never nested")
        XCTAssertEqual(commands[0].unscoped, .removeDevice(deviceID: "d1", authenticated: true))
    }

    /// An older or newer wire version never reads as another command.
    func testOtherVersionsAreRefused() throws {
        let current = try PlainpostNodeTrustCommand.state.encoded()
        let other = Data(String(decoding: current, as: UTF8.self).replacingOccurrences(of: "\"version\":1", with: "\"version\":2").utf8)
        XCTAssertThrowsError(try PlainpostNodeTrustCommand.decode(other))
        let reply = try PlainpostNodeTrustReply(state: .none).encoded()
        XCTAssertThrowsError(try PlainpostNodeTrustReply.decode(Data(String(decoding: reply, as: UTF8.self).replacingOccurrences(of: "\"version\":1", with: "\"version\":0").utf8)))
    }

    /// The Batch 6 move commands are retired: an older app's version-2 move envelope fails as
    /// `operationFailed` (never as another command), and every other command still goes out
    /// as version 1.
    func testARetiredMoveCommandFailsCleanly() throws {
        for wire in [
            #"{"version":2,"command":{"moveAvailability":{}}}"#,
            #"{"version":2,"command":{"resumeMove":{"label":"Olha's iPhone"}}}"#,
        ] {
            XCTAssertThrowsError(try PlainpostNodeTrustCommand.decode(Data(wire.utf8)))
        }
        for command in Self.allCommands {
            XCTAssertTrue(String(decoding: try command.encoded(), as: UTF8.self).contains("\"version\":1"))
        }
    }

    /// Batch 7: the notification commands go out as version 3. A service from before them
    /// can't read the command (an unknown case) and a version-3 envelope labelled lower is
    /// never read, so an older service hides Notifications instead of doing anything else.
    func testTheNotificationCommandsAreVersionThree() throws {
        let commands: [PlainpostNodeTrustCommand] = [.notificationsState, .linkChallenge, .installLink(result: Data("{\"kind\":\"result\"}".utf8), origin: "https://plainpost-api.example.com", centralKeyID: "pagination-1", centralKey: Data(repeating: 4, count: 65)), .turnOffNotifications, .linkDeletionOrder]
        for command in commands {
            let wire = try command.encoded()
            XCTAssertTrue(String(decoding: wire, as: UTF8.self).contains("\"version\":3"))
            XCTAssertEqual(try PlainpostNodeTrustCommand.decode(wire), command)
            for lower in ["\"version\":2", "\"version\":1"] {
                XCTAssertThrowsError(try PlainpostNodeTrustCommand.decode(Data(String(decoding: wire, as: UTF8.self).replacingOccurrences(of: "\"version\":3", with: lower).utf8)))
            }
            XCTAssertFalse(command.description.contains("plainpost-api"))
        }
        let notifications = PlainpostNodeNotifications(available: true, state: .on, features: ["push"], expiresAt: Date(timeIntervalSince1970: 1_800_000_000))
        for outcome: PlainpostNodeTrustReply.Outcome in [.notifications(notifications), .notifications(.unavailable), .linkChallenge(Data("{}".utf8)), .linkDeletionOrder(origin: "https://plainpost-api.example.com", order: Data("{}".utf8))] {
            let reply = PlainpostNodeTrustReply(state: .none, outcome: outcome)
            XCTAssertEqual(try PlainpostNodeTrustReply.decode(reply.encoded()), reply)
        }
        for failure in [PlainpostNodeTrustFailure.notificationsUnavailable, .linkRefused] {
            XCTAssertEqual(try PlainpostNodeTrustReply.decode(PlainpostNodeTrustReply(state: .none, failure: failure).encoded()).failure, failure)
        }
    }

    func testDescriptionsRedactTheCodeAndConfirmation() {
        for command in Self.allCommands {
            let text = String(describing: command)
            XCTAssertFalse(text.contains("secret"), text)
            XCTAssertFalse(text.contains("ERASE"), text)
            XCTAssertFalse(text.contains("Olha"), text)
        }
        let code = PlainpostNodeTrustReply.JoinCode(url: "plainpost-join:v1?s=secret", expiresAt: Date())
        XCTAssertFalse(String(describing: code).contains("secret"))
    }

    func testOversizedPayloadsAreRefused() {
        let huge = Data(repeating: 0x20, count: PlainpostNodeTrustCommand.maximumEncodedSize + 1)
        XCTAssertThrowsError(try PlainpostNodeTrustCommand.decode(huge))
        XCTAssertThrowsError(try PlainpostNodeTrustReply.decode(huge))
    }

    func testOnlyTheAppMayUseTheCommand() {
        for capability in PlainpostClientCapability.allCases {
            XCTAssertEqual(PlainpostClientValidator.permits(.performNodeTrustCommand, for: capability), capability == .app, "\(capability)")
        }
    }

    func testInterfaceAdmitsOnlyData() {
        let interface = PlainpostServiceXPCInterface.make()
        let selector = #selector(PlainpostServiceXPCProtocol.performNodeTrustCommand(_:reply:))
        for ofReply in [false, true] {
            let classes = interface.classes(for: selector, argumentIndex: 0, ofReply: ofReply)
            XCTAssertEqual(classes.count, 1)
            XCTAssertTrue(classes.contains { ($0 as? AnyClass) == NSData.self })
        }
    }

    func testListenerRejectsNonAppCallersAndForwardsEveryCommandFromTheApp() async throws {
        let recorder = TrustRecorder()
        let listener = PlainpostServiceListener(lifecycleCoordinator: makeCoordinator(), nodeSession: recorder.handlers)
        let payload = try PlainpostNodeTrustCommand.createCode.encoded()
        for capability in PlainpostClientCapability.allCases where capability != .app {
            let answer = await perform(listener.exportedService(for: capability), payload)
            XCTAssertNil(answer.reply)
            XCTAssertEqual(answer.error?.code, .clientUnauthorized)
        }
        let rejected = await recorder.commands
        XCTAssertEqual(rejected, [], "a rejected caller never reaches the trust runner")

        for command in Self.allCommands {
            let answer = await perform(listener.exportedService(for: .app), try command.encoded())
            XCTAssertNil(answer.error)
            XCTAssertEqual(try PlainpostNodeTrustReply.decode(XCTUnwrap(answer.reply)).state.membership, .member)
        }
        let forwarded = await recorder.commands
        XCTAssertEqual(forwarded, Self.allCommands)
    }

    /// The old account-command message is unchanged beside the new one.
    func testTheAccountCommandStillReachesItsOwnHandler() async throws {
        let recorder = TrustRecorder()
        let listener = PlainpostServiceListener(lifecycleCoordinator: makeCoordinator(), nodeSession: recorder.handlers)
        let answer: (reply: Data?, error: PlainpostXPCErrorDTO?) = await withCheckedContinuation { continuation in
            listener.exportedService(for: .app).performNodeAccountCommand((try? PlainpostNodeAccountCommand.state.encoded()) ?? Data()) { continuation.resume(returning: ($0, $1)) }
        }
        XCTAssertNil(answer.error)
        XCTAssertNotNil(answer.reply)
        let forwarded = await recorder.commands
        XCTAssertEqual(forwarded, [])
    }

    func testListenerRefusesUnreadableCommandsAndMissingHandlers() async {
        let listener = PlainpostServiceListener(lifecycleCoordinator: makeCoordinator(), nodeSession: TrustRecorder().handlers)
        let garbage = await perform(listener.exportedService(for: .app), Data("{".utf8))
        XCTAssertNil(garbage.reply)
        XCTAssertNotNil(garbage.error)

        let bare = PlainpostServiceListener(lifecycleCoordinator: makeCoordinator())
        let missing = await perform(bare.exportedService(for: .app), (try? PlainpostNodeTrustCommand.state.encoded()) ?? Data())
        XCTAssertNil(missing.reply)
        XCTAssertNotNil(missing.error)
    }

    private func makeCoordinator() -> PlainpostServiceLifecycleCoordinator {
        PlainpostServiceLifecycleCoordinator(
            vaultSession: VaultSession(provider: TrustLockedVaultKeyProvider()),
            prepareForegroundUnlock: {},
            beginVaultLockdown: {},
            confirmVaultLocked: {},
            reopenRuntimeConstruction: {}
        )
    }

    private func perform(_ service: PlainpostServiceXPCProtocol, _ payload: Data) async -> (reply: Data?, error: PlainpostXPCErrorDTO?) {
        await withCheckedContinuation { continuation in
            service.performNodeTrustCommand(payload) { continuation.resume(returning: ($0, $1)) }
        }
    }
}

/// A fake service runner: it records what the listener forwards and answers a member state.
private actor TrustRecorder {
    private(set) var commands: [PlainpostNodeTrustCommand] = []

    private func record(_ command: PlainpostNodeTrustCommand) -> PlainpostNodeTrustReply {
        commands.append(command)
        return PlainpostNodeTrustReply(state: PlainpostNodeAccountState(membership: .member, hasSession: true))
    }

    nonisolated var handlers: PlainpostNodeSessionHandlers {
        PlainpostNodeSessionHandlers(
            perform: { _ in throw PlainpostServiceClientError.nodeSession(.unavailable) },
            accounts: { _ in PlainpostNodeAccountReply() },
            trust: { command in await self.record(command) }
        )
    }
}

private struct TrustLockedVaultKeyProvider: VaultKeyProvider {
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { nil }
    func countMatchingItems() async throws -> Int { 1 }
}
