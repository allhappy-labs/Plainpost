import Foundation
import XCTest
@testable import PlainpostSecrets
@testable import PlainpostServiceIPC
@testable import PlainpostServiceRuntime

final class NodeAccountCommandXPCTests: XCTestCase {
    func testCommandsAndRepliesRoundTrip() throws {
        let commands: [PlainpostNodeAccountCommand] = [
            .move(accountID: "acct_1", google: nil),
            .move(accountID: "acct_2", google: .init(code: "4/abc", verifier: "v", redirectURI: "http://127.0.0.1:5000/oauth/mail/google")),
            .state, .checkNow, .releaseAll,
        ]
        for command in commands {
            XCTAssertEqual(try PlainpostNodeAccountCommand.decode(command.encoded()), command)
        }
        let reply = PlainpostNodeAccountReply(
            move: .googleSignInRequired(clientID: "client.apps.googleusercontent.com"),
            pending: [.init(accountID: "acct_1", state: .problem, message: "Why", code: "pending.missing_on_node"),
                      .init(accountID: "acct_2", state: .waiting)],
            signedInHere: ["acct_3"]
        )
        XCTAssertEqual(try PlainpostNodeAccountReply.decode(reply.encoded()), reply)
        for outcome: PlainpostNodeAccountReply.MoveOutcome in [.moved, .switchPending, .failed(message: "No", code: nil)] {
            let reply = PlainpostNodeAccountReply(move: outcome)
            XCTAssertEqual(try PlainpostNodeAccountReply.decode(reply.encoded()).move, outcome)
        }
    }

    /// The Gmail code is the only secret on this route; it never shows in a description.
    /// #76: a move for a named membership round-trips, never nests, and keeps the password out of its description.
    func testAMoveForAMembershipRoundTripsAndStaysRedacted() throws {
        let move = PlainpostNodeAccountCommand.moveWithAppPassword(accountID: "acc-1", appPassword: .init(value: "abcd efgh ijkl mnop"))
        let scoped = move.scoped(to: "member-2")
        XCTAssertEqual(scoped, .forMembership(nodeAccountID: "member-2", command: move))
        XCTAssertEqual(scoped.scoped(to: "member-3"), .forMembership(nodeAccountID: "member-3", command: move))
        XCTAssertEqual(move.scoped(to: nil), move)
        XCTAssertEqual(try PlainpostNodeAccountCommand.decode(scoped.encoded()), scoped)
        XCTAssertFalse(scoped.description.contains("abcd"))
        XCTAssertFalse(String(describing: scoped).contains("abcd"))
    }

    func testDescriptionsRedactTheGoogleCode() {
        let command = PlainpostNodeAccountCommand.move(
            accountID: "acct_2", google: .init(code: "4/secret-code", verifier: "secret-verifier", redirectURI: "http://127.0.0.1:5000/x")
        )
        for text in [String(describing: command), String(describing: PlainpostNodeAccountCommand.GoogleCode(code: "4/secret-code", verifier: "secret-verifier", redirectURI: "r"))] {
            XCTAssertFalse(text.contains("secret"), text)
            XCTAssertTrue(text.contains("redacted"), text)
        }
    }

    func testTheAppPasswordNeverAppearsInADescriptionOrTheLog() throws {
        for command in [PlainpostNodeAccountCommand.moveWithAppPassword(accountID: "a", appPassword: .init(value: "abcdefghijklmnop")),
                        .signInAgainWithAppPassword(accountID: "a", appPassword: .init(value: "abcdefghijklmnop"))] {
            for text in [String(describing: command), String(describing: PlainpostNodeAccountCommand.AppPassword(value: "abcdefghijklmnop")),
                         String(reflecting: command)] {
                XCTAssertTrue(text.contains("redacted"), text)
                XCTAssertFalse(text.contains("abcd"), text)
            }
            XCTAssertEqual(try PlainpostNodeAccountCommand.decode(command.encoded()), command)
        }
        let reply = PlainpostNodeAccountReply(move: .appPasswordRequired)
        XCTAssertEqual(try PlainpostNodeAccountReply.decode(reply.encoded()).move, .appPasswordRequired)
    }

    func testReflectionNeverExposesASecret() {
        let password = PlainpostNodeAccountCommand.AppPassword(value: "abcdefghijklmnop")
        let google = PlainpostNodeAccountCommand.GoogleCode(code: "4/secret-code", verifier: "secret-verifier", redirectURI: "r")
        func dumped(_ value: Any) -> String { var out = ""; dump(value, to: &out); return out }
        let subjects: [(Any, [String])] = [
            (password, ["abcdefghijklmnop"]),
            (PlainpostNodeAccountCommand.moveWithAppPassword(accountID: "a", appPassword: password), ["abcdefghijklmnop"]),
            (PlainpostNodeAccountCommand.signInAgainWithAppPassword(accountID: "a", appPassword: password), ["abcdefghijklmnop"]),
            (google, ["secret"]),
            (PlainpostNodeAccountCommand.move(accountID: "a", google: google), ["secret"]),
        ]
        for (value, secrets) in subjects {
            XCTAssertTrue(Mirror(reflecting: value).children.isEmpty, "\(type(of: value))")
            for secret in secrets {
                XCTAssertFalse(dumped(value).contains(secret), dumped(value))
                XCTAssertFalse(String(reflecting: value).contains(secret))
            }
        }
    }

    func testOversizedPayloadsAreRefused() {
        let huge = Data(repeating: 0x20, count: PlainpostNodeAccountCommand.maximumEncodedSize + 1)
        XCTAssertThrowsError(try PlainpostNodeAccountCommand.decode(huge))
        XCTAssertThrowsError(try PlainpostNodeAccountReply.decode(huge))
    }

    func testOnlyTheAppMayUseTheCommand() {
        for capability in PlainpostClientCapability.allCases {
            XCTAssertEqual(PlainpostClientValidator.permits(.performNodeAccountCommand, for: capability), capability == .app, "\(capability)")
        }
    }

    func testInterfaceAdmitsOnlyData() {
        let interface = PlainpostServiceXPCInterface.make()
        let selector = #selector(PlainpostServiceXPCProtocol.performNodeAccountCommand(_:reply:))
        for ofReply in [false, true] {
            let classes = interface.classes(for: selector, argumentIndex: 0, ofReply: ofReply)
            XCTAssertEqual(classes.count, 1)
            XCTAssertTrue(classes.contains { ($0 as? AnyClass) == NSData.self })
        }
    }

    func testListenerRejectsNonAppCallersAndForwardsTheApp() async throws {
        let recorder = CommandRecorder()
        let listener = PlainpostServiceListener(lifecycleCoordinator: makeCoordinator(), nodeSession: recorder.handlers)
        let payload = try PlainpostNodeAccountCommand.move(accountID: "acct_1", google: nil).encoded()
        for capability in PlainpostClientCapability.allCases where capability != .app {
            let answer = await perform(listener.exportedService(for: capability), payload)
            XCTAssertNil(answer.reply)
            XCTAssertEqual(answer.error?.code, .clientUnauthorized)
        }
        let rejected = await recorder.commands
        XCTAssertEqual(rejected, [], "a rejected caller never reaches the service's accounts")

        let answer = await perform(listener.exportedService(for: .app), payload)
        XCTAssertNil(answer.error)
        XCTAssertEqual(try PlainpostNodeAccountReply.decode(XCTUnwrap(answer.reply)).move, .switchPending)
        let forwarded = await recorder.commands
        XCTAssertEqual(forwarded, [.move(accountID: "acct_1", google: nil)])
    }

    func testListenerRefusesUnreadableCommandsAndMissingHandlers() async {
        let listener = PlainpostServiceListener(lifecycleCoordinator: makeCoordinator(), nodeSession: CommandRecorder().handlers)
        let garbage = await perform(listener.exportedService(for: .app), Data("{".utf8))
        XCTAssertNil(garbage.reply)
        XCTAssertNotNil(garbage.error)

        let bare = PlainpostServiceListener(lifecycleCoordinator: makeCoordinator())
        let missing = await perform(bare.exportedService(for: .app), (try? PlainpostNodeAccountCommand.state.encoded()) ?? Data())
        XCTAssertNil(missing.reply)
        XCTAssertNotNil(missing.error)
    }

    private func makeCoordinator() -> PlainpostServiceLifecycleCoordinator {
        PlainpostServiceLifecycleCoordinator(
            vaultSession: VaultSession(provider: CommandLockedVaultKeyProvider()),
            prepareForegroundUnlock: {},
            beginVaultLockdown: {},
            confirmVaultLocked: {},
            reopenRuntimeConstruction: {}
        )
    }

    private func perform(_ service: PlainpostServiceXPCProtocol, _ payload: Data) async -> (reply: Data?, error: PlainpostXPCErrorDTO?) {
        await withCheckedContinuation { continuation in
            service.performNodeAccountCommand(payload) { continuation.resume(returning: ($0, $1)) }
        }
    }
}

private actor CommandRecorder {
    private(set) var commands: [PlainpostNodeAccountCommand] = []

    private func record(_ command: PlainpostNodeAccountCommand) -> PlainpostNodeAccountReply {
        commands.append(command)
        return PlainpostNodeAccountReply(move: .switchPending)
    }

    nonisolated var handlers: PlainpostNodeSessionHandlers {
        PlainpostNodeSessionHandlers(
            perform: { _ in throw PlainpostServiceClientError.nodeSession(.unavailable) },
            accounts: { command in await self.record(command) }
        )
    }
}

private struct CommandLockedVaultKeyProvider: VaultKeyProvider {
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { nil }
    func countMatchingItems() async throws -> Int { 1 }
}
