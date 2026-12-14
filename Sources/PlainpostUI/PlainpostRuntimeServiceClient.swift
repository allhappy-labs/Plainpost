import Foundation
import PlainpostCore
import PlainpostServiceIPC

final class PlainpostRuntimeServiceFailureMonitor: @unchecked Sendable {
    private let continuation: AsyncStream<PlainpostServiceClientError>.Continuation
    let failures: AsyncStream<PlainpostServiceClientError>

    init() {
        let stream = AsyncStream.makeStream(
            of: PlainpostServiceClientError.self,
            bufferingPolicy: .bufferingNewest(1)
        )
        failures = stream.stream
        continuation = stream.continuation
    }

    deinit {
        continuation.finish()
    }

    func report(_ error: PlainpostServiceClientError) {
        guard PlainpostVaultReadinessGate.runtimeFailureState(for: error) != nil else {
            return
        }
        continuation.yield(error)
    }

    func nextFailure() async -> PlainpostServiceClientError? {
        for await error in failures {
            return error
        }
        return nil
    }
}

final class PlainpostRuntimeServiceClient: PlainpostServiceClientProtocol, @unchecked Sendable {
    private let base: any PlainpostServiceClientProtocol
    private let failureMonitor: PlainpostRuntimeServiceFailureMonitor

    init(
        base: any PlainpostServiceClientProtocol,
        failureMonitor: PlainpostRuntimeServiceFailureMonitor
    ) {
        self.base = base
        self.failureMonitor = failureMonitor
    }

    func status() async throws -> PlainpostVaultStatus {
        try await base.status()
    }

    func unlock(reason: String) async throws {
        try await base.unlock(reason: reason)
    }

    func startOverAfterVaultKeyLoss(reason: String) async throws {
        try await base.startOverAfterVaultKeyLoss(reason: reason)
    }

    func resetMailStorage() async throws {
        try await base.resetMailStorage()
    }

    func resetMailStorageAnyway() async throws {
        try await base.resetMailStorageAnyway()
    }

    func lock() async throws {
        try await base.lock()
    }

    func serviceIdentity() async throws -> PlainpostServiceBuildIdentity? {
        try await base.serviceIdentity()
    }

    /// The Mac's accounts on its Sync Node. Not a vault operation: a failure is the caller's.
    func performNodeAccountCommand(_ command: PlainpostNodeAccountCommand) async throws -> PlainpostNodeAccountReply {
        try await base.performNodeAccountCommand(command)
    }

    /// The Mac's Node-account trust actions. Not a vault operation: a failure is the caller's.
    func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
        try await base.performNodeTrustCommand(command)
    }

    /// The app's Node calls (capabilities, synced records, scheduling) ride this client on the
    /// Mac. They are not vault operations, so a failure is the caller's to map, not the monitor's.
    func performNodeSessionRequest(_ request: PlainpostNodeSessionRequest) async throws -> PlainpostNodeSessionResponse {
        try await base.performNodeSessionRequest(request)
    }

    func perform(_ operation: PlainpostForegroundOperation) async throws
        -> PlainpostForegroundOperationResult
    {
        do {
            return try await base.perform(operation)
        } catch let error as PlainpostServiceClientError {
            failureMonitor.report(error)
            throw error
        }
    }
}

/// The base client's core channel (the Mac app's store-first mail actions, Undo and cancel; client-runtime A5), its
/// channel failures reported as a service operation's are. Without one on the base, every request is refused.
extension PlainpostRuntimeServiceClient: PlainpostCoreRequestChannel {
    var coreChannel: (any PlainpostCoreRequestChannel)? { base as? any PlainpostCoreRequestChannel }

    func performCoreRequest(_ envelope: Data, submit: Bool) async throws -> Data {
        guard let coreChannel else { throw PlainpostServiceClientError.serviceUnavailable }
        do {
            return try await coreChannel.performCoreRequest(envelope, submit: submit)
        } catch let error as PlainpostServiceClientError {
            failureMonitor.report(error)
            throw error
        }
    }

    func performCoreRequestBlocking(_ envelope: Data) throws -> Data {
        guard let coreChannel else { throw PlainpostServiceClientError.serviceUnavailable }
        return try coreChannel.performCoreRequestBlocking(envelope)
    }
}
