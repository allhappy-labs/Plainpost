import Foundation
import XCTest
import PlainpostCore
@testable import PlainpostSecrets
@testable import PlainpostServiceIPC
@testable import PlainpostServiceRuntime

/// The Mac composer's send when the XPC connection drops (R4-F4, R4 M2): a send whose request went to the
/// service before an established connection was interrupted may have gone out, so it is "may have been sent"
/// (`deliveryUncertain`, which the composer shows as uncertain), never "failed". A send that never reached the
/// service (no connection, the connection refused) is a failure, and so is any other call that loses its
/// connection.
final class SendDropOutcomeXPCTests: XCTestCase {
    // MARK: The mapper

    func testTheDropMapper() {
        typealias Client = PlainpostServiceClient
        XCTAssertEqual(Client.dropOutcome(.interrupted, sent: true, uncertainAfterSend: true), .deliveryUncertain)
        XCTAssertEqual(Client.dropOutcome(.interrupted, sent: false, uncertainAfterSend: true), .serviceUnavailable)
        XCTAssertEqual(Client.dropOutcome(.invalidated, sent: true, uncertainAfterSend: true), .serviceUnavailable)
        XCTAssertEqual(Client.dropOutcome(.invalidated, sent: false, uncertainAfterSend: true), .serviceUnavailable)
        XCTAssertEqual(Client.dropOutcome(.interrupted, sent: true, uncertainAfterSend: false), .serviceUnavailable)

        let interrupted = NSError(domain: NSCocoaErrorDomain, code: NSXPCConnectionInterrupted)
        let invalid = NSError(domain: NSCocoaErrorDomain, code: NSXPCConnectionInvalid)
        XCTAssertEqual(Client.ConnectionDrop.of(interrupted), .interrupted)
        XCTAssertEqual(Client.ConnectionDrop.of(invalid), .invalidated)
        XCTAssertEqual(Client.ConnectionDrop.of(CancellationError()), .invalidated)
    }

    // MARK: Through the listener

    func testASendTheServiceTookIsUncertainWhenTheConnectionIsInterrupted() async throws {
        let world = try await DropWorld()
        let send = Task { try await world.client.perform(DropWorld.send) }
        await world.received.wait()
        world.connection.interruptionHandler?()
        await assertThrows(send, .deliveryUncertain)
    }

    func testTheProxyErrorOfAnInterruptionIsUncertainToo() async throws {
        let world = try await DropWorld()
        let send = Task { try await world.client.perform(DropWorld.send) }
        await world.received.wait()
        world.connection.proxyError(NSError(domain: NSCocoaErrorDomain, code: NSXPCConnectionInterrupted))
        await assertThrows(send, .deliveryUncertain)
    }

    func testASendOnAConnectionThatWasRefusedFailed() async throws {
        let world = try await DropWorld()
        let send = Task { try await world.client.perform(DropWorld.send) }
        await world.received.wait()
        world.connection.invalidationHandler?()
        await assertThrows(send, .serviceUnavailable)
    }

    func testASendThatNeverReachedTheServiceFailed() async throws {
        let world = try await DropWorld(remoteAvailable: false)
        await assertThrows(Task { try await world.client.perform(DropWorld.send) }, .serviceUnavailable)
        XCTAssertFalse(world.received.happened)
    }

    func testAnotherOperationInterruptedStaysUnavailable() async throws {
        let world = try await DropWorld()
        // An erase (the mail operation left; read state and the move-to-Trash delete are retired, agent-actions slice 8
        // and section 16).
        let erase = Task { try await world.client.perform(.delete(PlainpostMailActionPayload(messageID: "m1", permanent: true))) }
        await world.received.wait()
        world.connection.interruptionHandler?()
        await assertThrows(erase, .serviceUnavailable)
    }

    private func assertThrows(
        _ task: Task<PlainpostForegroundOperationResult, any Error>, _ expected: PlainpostServiceClientError,
        file: StaticString = #filePath, line: UInt = #line
    ) async {
        do {
            _ = try await task.value
            XCTFail("the call succeeded", file: file, line: line)
        } catch {
            XCTAssertEqual(error as? PlainpostServiceClientError, expected, file: file, line: line)
        }
    }
}

/// A listener whose foreground operations reach the service and never answer, behind a connection the test drops.
private struct DropWorld {
    static let send = PlainpostForegroundOperation.deliverDirectDraft(
        .init(draftID: "drf_1", expectedHash: "hash", actorID: "local-user"))

    let client: PlainpostServiceClient
    let connection: DroppingConnection
    let received = Signal()

    init(remoteAvailable: Bool = true) async throws {
        let coordinator = PlainpostServiceLifecycleCoordinator(
            vaultSession: VaultSession(provider: UnlockedVaultKeyProvider()),
            prepareForegroundUnlock: {}, beginVaultLockdown: {}, confirmVaultLocked: {}, reopenRuntimeConstruction: {}
        )
        let received = received
        let listener = PlainpostServiceListener(
            lifecycleCoordinator: coordinator,
            performForegroundOperation: { _ in
                received.fire()
                try await Task.sleep(for: .seconds(600))
                throw CancellationError()
            }
        )
        let service = listener.exportedService(for: .app)
        let unlockError: PlainpostXPCErrorDTO? = await withCheckedContinuation { continuation in
            service.unlock(reason: "Send drop test") { continuation.resume(returning: $0) }
        }
        XCTAssertNil(unlockError)
        let connection = DroppingConnection(service: remoteAvailable ? service : nil)
        self.connection = connection
        client = PlainpostServiceClient(connectionFactory: { connection })
    }
}

private final class Signal: @unchecked Sendable {
    private let lock = NSLock()
    private var fired = false
    private var waiters: [CheckedContinuation<Void, Never>] = []

    var happened: Bool { lock.withLock { fired } }

    func fire() {
        let waiting = lock.withLock { () -> [CheckedContinuation<Void, Never>] in
            fired = true
            defer { waiters = [] }
            return waiters
        }
        waiting.forEach { $0.resume() }
    }

    func wait() async {
        await withCheckedContinuation { continuation in
            let now = lock.withLock { () -> Bool in
                if fired { return true }
                waiters.append(continuation)
                return false
            }
            if now { continuation.resume() }
        }
    }
}

private struct UnlockedVaultKeyProvider: VaultKeyProvider {
    func createIfMissing() async throws {}
    func load(interactive: Bool, prompt: String?) async throws -> Data? { Data(repeating: 0x44, count: 32) }
    func countMatchingItems() async throws -> Int { 1 }
}

/// The listener's export in process; the test fires the connection's handlers and the proxy's error handler.
private final class DroppingConnection: PlainpostServiceClientConnection, @unchecked Sendable {
    var interruptionHandler: (@Sendable () -> Void)?
    var invalidationHandler: (@Sendable () -> Void)?
    private let service: PlainpostServiceXPCProtocol?
    private let lock = NSLock()
    private var errorHandler: (@Sendable (Error) -> Void)?

    init(service: PlainpostServiceXPCProtocol?) { self.service = service }

    func activate() {}
    func invalidate() {}
    func remoteService(errorHandler: @escaping @Sendable (Error) -> Void) -> PlainpostServiceXPCProtocol? {
        lock.withLock { self.errorHandler = errorHandler }
        return service
    }

    func proxyError(_ error: Error) {
        lock.withLock { errorHandler }?(error)
    }
}
