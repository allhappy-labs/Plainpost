import Foundation
import XCTest
import PlainpostCore
import PlainpostServiceIPC
@testable import PlainpostUI

final class PlainpostMenuBarStatusTests: XCTestCase {
    func testLockedLoginLaunchOffersUnlockAndSaysWhy() {
        let status = PlainpostMenuBarStatus(vaultState: .locked, ownership: .own)
        XCTAssertEqual(status.messages, ["Plainpost is locked. Mail is not syncing."])
        XCTAssertTrue(status.offersUnlock)
        XCTAssertTrue(status.showsLockedMark)
        XCTAssertFalse(status.offersLock)
    }

    func testReadyVaultOffersLockVault() {
        let status = PlainpostMenuBarStatus(vaultState: .ready, ownership: .own)
        XCTAssertEqual(status.messages, [])
        XCTAssertTrue(status.offersLock)
        XCTAssertFalse(status.offersUnlock)
        XCTAssertFalse(status.showsLockedMark)
    }

    func testFailedLockIsShownFirst() {
        let status = PlainpostMenuBarStatus(
            vaultState: .ready, ownership: .own,
            lockError: PlainpostApplicationModel.lockVaultFailureMessage
        )
        XCTAssertEqual(status.messages, ["Plainpost could not lock the vault. Try again."])
        XCTAssertTrue(status.offersLock)
    }

    func testForeignServiceIsReportedFirst() {
        let foreign = PlainpostMenuBarStatus(
            vaultState: .locked,
            ownership: .foreign(bundlePath: "/Users/me/Downloads/Plainpost.app/Contents/Library/Helpers/PlainpostService.app")
        )
        XCTAssertEqual(foreign.messages, [
            "Another Plainpost installation is running the background service.",
            "Plainpost is locked. Mail is not syncing.",
        ])
    }
}

final class PlainpostBundledServiceRestoreTests: XCTestCase {
    private let expected = PlainpostServiceBuildIdentity(bundlePath: "/Applications/Plainpost.app/S.app", buildStamp: "build-2")

    func testRunningCurrentBuildIsLeftAlone() async throws {
        let client = IdentityClient(answers: [.success(expected)])
        let result = try await run(client: client, isRegistered: true)
        XCTAssertEqual(result.events, [])
        XCTAssertEqual(result.ownership, [.own])
    }

    func testUnloadedJobIsReRegisteredAndOwnershipCheckedAfterwards() async throws {
        let client = IdentityClient(answers: [.failure(.serviceUnavailable), .success(expected)])
        let result = try await run(client: client, isRegistered: true)
        XCTAssertEqual(result.events, ["unregister", "register"])
        XCTAssertEqual(result.ownership, [.own])
    }

    func testStaleBuildAfterReinstallIsBounced() async throws {
        let stale = PlainpostServiceBuildIdentity(bundlePath: expected.bundlePath, buildStamp: "build-1")
        let client = IdentityClient(answers: [.success(stale), .success(expected)])
        let result = try await run(client: client, isRegistered: true)
        XCTAssertEqual(result.events, ["unregister", "register"])
        XCTAssertEqual(result.ownership, [.own])
    }

    func testAnotherInstallationsServiceIsReportedAndNotBounced() async throws {
        let foreign = PlainpostServiceBuildIdentity(bundlePath: "/Users/me/Plainpost.app/S.app", buildStamp: "build-2")
        let client = IdentityClient(answers: [.success(foreign)])
        let result = try await run(client: client, isRegistered: true)
        XCTAssertEqual(result.events, [])
        XCTAssertEqual(result.ownership, [.foreign(bundlePath: foreign.bundlePath)])
    }

    func testForeignServiceStillAnsweringAfterRegistrationIsReported() async throws {
        let foreign = PlainpostServiceBuildIdentity(bundlePath: "/Users/me/Plainpost.app/S.app", buildStamp: "x")
        let client = IdentityClient(answers: [.failure(.serviceUnavailable), .success(foreign)])
        let result = try await run(client: client, isRegistered: false)
        XCTAssertEqual(result.events, ["register"])
        XCTAssertEqual(result.ownership, [.foreign(bundlePath: foreign.bundlePath)])
    }

    private func run(
        client: IdentityClient,
        isRegistered: Bool
    ) async throws -> (events: [String], ownership: [PlainpostServiceOwnership]) {
        let recorder = RestoreRecorder()
        try await PlainpostBundledServiceRestore.run(
            client: client,
            expected: expected,
            isRegistered: isRegistered,
            unregister: { await recorder.record("unregister") },
            register: { await recorder.record("register") },
            publish: { ownership in recorder.publishNow(ownership) },
            bundleIsGone: { _ in false }
        )
        return (await recorder.events, recorder.ownershipSnapshot)
    }
}

private final class RestoreRecorder: @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [String] = []
    private var published: [PlainpostServiceOwnership] = []

    var events: [String] { get async { lock.withLock { recorded } } }
    var ownershipSnapshot: [PlainpostServiceOwnership] { lock.withLock { published } }

    func record(_ event: String) async { lock.withLock { recorded.append(event) } }
    func publishNow(_ ownership: PlainpostServiceOwnership) { lock.withLock { published.append(ownership) } }
}

private actor IdentityClient: PlainpostServiceClientProtocol {
    private var answers: [Result<PlainpostServiceBuildIdentity?, PlainpostServiceClientError>]

    init(answers: [Result<PlainpostServiceBuildIdentity?, PlainpostServiceClientError>]) {
        self.answers = answers
    }

    nonisolated func status() async throws -> PlainpostVaultStatus { PlainpostVaultStatus(availability: .unlocked, matchingKeyItemCount: 1) }
    nonisolated func unlock(reason: String) async throws {}
    nonisolated func lock() async throws {}

    func serviceIdentity() async throws -> PlainpostServiceBuildIdentity? {
        guard !answers.isEmpty else { throw PlainpostServiceClientError.serviceUnavailable }
        return try answers.removeFirst().get()
    }
}

final class PlainpostBundledServiceRestoreEdgeTests: XCTestCase {
    private let expected = PlainpostServiceBuildIdentity(bundlePath: "/Applications/Plainpost.app/S.app", buildStamp: "build-2")

    func testForeignServiceWhoseInstallationIsGoneIsTakenOver() async throws {
        let orphan = PlainpostServiceBuildIdentity(bundlePath: "/Users/me/Deleted/Plainpost.app/S.app", buildStamp: "x")
        let client = EdgeIdentityClient(answers: [.success(orphan), .success(expected)])
        let recorder = EdgeRecorder()
        try await PlainpostBundledServiceRestore.run(
            client: client, expected: expected, isRegistered: true,
            unregister: { recorder.record("unregister") }, register: { recorder.record("register") },
            publish: { recorder.publish($0) }, bundleIsGone: { _ in true }
        )
        XCTAssertEqual(recorder.events, ["unregister", "register"])
        XCTAssertEqual(recorder.ownership, [.own])
    }

    func testServiceBusyStartingIsAskedTwiceAndLeftRunning() async throws {
        let client = EdgeIdentityClient(answers: [.failure(.timedOut), .failure(.timedOut)])
        let recorder = EdgeRecorder()
        try await PlainpostBundledServiceRestore.run(
            client: client, expected: expected, isRegistered: true,
            unregister: { recorder.record("unregister") }, register: { recorder.record("register") },
            publish: { recorder.publish($0) }
        )
        XCTAssertEqual(recorder.events, [], "a service busy migrating is not bounced")
        XCTAssertEqual(recorder.ownership, [.unknown])
        let asked = await client.asked
        XCTAssertEqual(asked, 2)
    }

    func testOneTimeoutThenAnAnswerIsJudgedByTheAnswer() async throws {
        let client = EdgeIdentityClient(answers: [.failure(.timedOut), .success(expected)])
        let recorder = EdgeRecorder()
        try await PlainpostBundledServiceRestore.run(
            client: client, expected: expected, isRegistered: true,
            unregister: { recorder.record("unregister") }, register: { recorder.record("register") },
            publish: { recorder.publish($0) }
        )
        XCTAssertEqual(recorder.events, [])
        XCTAssertEqual(recorder.ownership, [.own])
    }

    func testPolicyForOrphanedAndBusyServices() {
        typealias Policy = PlainpostBundledServiceRefreshPolicy
        let foreign = PlainpostServiceBuildIdentity(bundlePath: "/Other/Plainpost.app/S.app", buildStamp: "x")
        XCTAssertEqual(Policy.decide(isRegistered: true, reported: .identity(foreign), expected: expected, bundleIsGone: { _ in false }), .foreign(bundlePath: foreign.bundlePath))
        XCTAssertEqual(Policy.decide(isRegistered: true, reported: .identity(foreign), expected: expected, bundleIsGone: { _ in true }), .refresh)
        XCTAssertEqual(Policy.decide(isRegistered: true, reported: .busy, expected: expected), .keepRunning)
        XCTAssertEqual(Policy.decide(isRegistered: false, reported: .busy, expected: expected), .refresh)
    }
}

private final class EdgeRecorder: @unchecked Sendable {
    private let lock = NSLock()
    private var recorded: [String] = []
    private var published: [PlainpostServiceOwnership] = []
    var events: [String] { lock.withLock { recorded } }
    var ownership: [PlainpostServiceOwnership] { lock.withLock { published } }
    func record(_ event: String) { lock.withLock { recorded.append(event) } }
    func publish(_ value: PlainpostServiceOwnership) { lock.withLock { published.append(value) } }
}

private actor EdgeIdentityClient: PlainpostServiceClientProtocol {
    private var answers: [Result<PlainpostServiceBuildIdentity?, PlainpostServiceClientError>]
    private(set) var asked = 0

    init(answers: [Result<PlainpostServiceBuildIdentity?, PlainpostServiceClientError>]) { self.answers = answers }

    nonisolated func status() async throws -> PlainpostVaultStatus { PlainpostVaultStatus(availability: .unlocked, matchingKeyItemCount: 1) }
    nonisolated func unlock(reason: String) async throws {}
    nonisolated func lock() async throws {}

    func serviceIdentity() async throws -> PlainpostServiceBuildIdentity? {
        asked += 1
        guard !answers.isEmpty else { throw PlainpostServiceClientError.serviceUnavailable }
        return try answers.removeFirst().get()
    }
}

final class PlainpostHungServiceRestartTests: XCTestCase {
    func testHungServiceIsRestartedOnTheThirdBusyCheck() async throws {
        let expected = PlainpostServiceBuildIdentity(bundlePath: "/Applications/Plainpost.app/S.app", buildStamp: "1")
        let tracker = PlainpostServiceBusyTracker()
        let client = EdgeIdentityClient(answers: Array(repeating: .failure(.timedOut), count: 6) + [.success(expected)])
        let recorder = EdgeRecorder()
        let start = Date(timeIntervalSince1970: 1_000)
        for pass in 0..<3 {
            try await PlainpostBundledServiceRestore.run(
                client: client, expected: expected, isRegistered: true,
                unregister: { recorder.record("unregister") }, register: { recorder.record("register") },
                publish: { recorder.publish($0) }, busyTracker: tracker,
                now: start.addingTimeInterval(Double(pass) * 20),
                systemOverloaded: { false }
            )
            if pass < 2 { XCTAssertEqual(recorder.events, [], "pass \(pass) waits for a slow start") }
        }
        XCTAssertEqual(recorder.events, ["unregister", "register"])
        XCTAssertEqual(recorder.ownership, [.unknown, .unknown, .own])
    }

    func testABusyServiceOnAnOverloadedMacIsNeverBounced() async throws {
        let expected = PlainpostServiceBuildIdentity(bundlePath: "/Applications/Plainpost.app/S.app", buildStamp: "1")
        let tracker = PlainpostServiceBusyTracker()
        let client = EdgeIdentityClient(answers: Array(repeating: .failure(.timedOut), count: 10))
        let recorder = EdgeRecorder()
        let start = Date(timeIntervalSince1970: 1_000)
        for pass in 0..<5 {
            try await PlainpostBundledServiceRestore.run(
                client: client, expected: expected, isRegistered: true,
                unregister: { recorder.record("unregister") }, register: { recorder.record("register") },
                publish: { recorder.publish($0) }, busyTracker: tracker,
                now: start.addingTimeInterval(Double(pass) * 120),
                systemOverloaded: { true }
            )
        }
        XCTAssertEqual(recorder.events, [], "restarting a starved service only starts it cold, just as starved")
    }

    #if os(macOS)
    func testPresenceIgnoresMinimizedWindows() {
        let minimized = PlainpostWindowPresence(canBecomeMain: true, isVisible: false, isMiniaturized: true)
        let open = PlainpostWindowPresence(canBecomeMain: true, isVisible: true, isMiniaturized: false)
        let panel = PlainpostWindowPresence(canBecomeMain: false, isVisible: true, isMiniaturized: false)
        XCTAssertFalse(PlainpostApplicationPresence.hasOnScreenWindow(in: [minimized, panel]))
        XCTAssertTrue(PlainpostApplicationPresence.hasOnScreenWindow(in: [minimized, open]))
        // The Dock icon still counts a minimized window.
        XCTAssertTrue(PlainpostApplicationPresence.hasUserFacingWindow(in: [minimized]))
    }
    #endif
}
