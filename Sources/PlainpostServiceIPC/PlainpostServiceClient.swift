import Foundation
import PlainpostCore
import PlainpostProtocolTypes

struct PlainpostServiceClientTimeouts: Sendable {
    let control: TimeInterval
    let interactive: TimeInterval
    let semantic: TimeInterval
    /// A Node-account trust action (`performNodeTrustCommand`). Its timeout fails that call
    /// alone: an older service without the message must not take the connection down.
    let trust: TimeInterval
    /// A core `call` over the core channel (`performCoreRequest`): a bounded write, which may wait out the
    /// core's busy timeout. Like `trust`, it fails that call alone.
    let coreCall: TimeInterval

    init(
        control: TimeInterval = 5,
        interactive: TimeInterval = 120,
        semantic: TimeInterval = 300,
        trust: TimeInterval = 60,
        coreCall: TimeInterval = 30
    ) {
        self.control = control
        self.interactive = interactive
        self.semantic = semantic
        self.trust = trust
        self.coreCall = coreCall
    }
}

protocol PlainpostServiceClientTimeoutTask: AnyObject, Sendable {
    func cancel()
}

protocol PlainpostServiceClientTimeoutScheduling: Sendable {
    func schedule(
        after delay: TimeInterval,
        action: @escaping @Sendable () -> Void
    ) -> any PlainpostServiceClientTimeoutTask
}

protocol PlainpostServiceClientConnection: AnyObject, Sendable {
    var interruptionHandler: (@Sendable () -> Void)? { get set }
    var invalidationHandler: (@Sendable () -> Void)? { get set }
    func activate()
    func invalidate()
    func remoteService(
        errorHandler: @escaping @Sendable (Error) -> Void
    ) -> PlainpostServiceXPCProtocol?
}

public final class PlainpostServiceClient:
    PlainpostServiceClientProtocol,
    PlainpostCoreRequestChannel,
    @unchecked Sendable
{
    public static let machServiceName = "com.marynavdovenko.Plainpost.Service"

    enum Deadline: Sendable {
        case control
        case interactive
        case semantic
        /// Times out only its own call; the connection and its other calls stay.
        case trust
        /// A core `call` (`performCoreRequest`); times out only its own call.
        case coreCall

        var invalidatesConnectionOnTimeout: Bool { self != .trust && self != .coreCall }
    }

    private struct PendingRPC: @unchecked Sendable {
        let fail: @Sendable (ConnectionDrop) -> Void
    }

    /// How the connection under a call failed (R4-F4). NSXPCConnection can't say whether a message reached the
    /// service, only how the connection ended: `interrupted`, an established connection whose other end went
    /// away (the service may have run what it had received), or `invalidated`, a connection that couldn't be made
    /// or that the service refused (nothing ran). A call the client itself abandons with its connection (another
    /// call's timeout) counts as interrupted: its message may be in the service.
    enum ConnectionDrop: Equatable, Sendable {
        case interrupted
        case invalidated

        /// The drop an XPC proxy error names: NSXPCConnectionInterrupted, else invalidated.
        static func of(_ error: any Error) -> ConnectionDrop {
            let error = error as NSError
            return error.domain == NSCocoaErrorDomain && error.code == NSXPCConnectionInterrupted ? .interrupted : .invalidated
        }
    }

    /// What a call that lost its connection reports (R4-F4, the mapper the Mac composer's send relies on): a
    /// call whose message went to the service's proxy before the connection was interrupted may have run there,
    /// so a send (`uncertainAfterSend`) is `deliveryUncertain` ("may have been sent"), never a failure the user
    /// would send again. A message that never left (no connection, refused, not yet handed over) is
    /// `serviceUnavailable`: it never reached the service. Every other call stays `serviceUnavailable`.
    static func dropOutcome(
        _ drop: ConnectionDrop, sent: Bool, uncertainAfterSend: Bool
    ) -> PlainpostServiceClientError {
        drop == .interrupted && sent && uncertainAfterSend ? .deliveryUncertain : .serviceUnavailable
    }

    private let factory: @Sendable () -> PlainpostServiceClientConnection
    private let timeouts: PlainpostServiceClientTimeouts
    private let timeoutScheduler: any PlainpostServiceClientTimeoutScheduling
    private let checkoutBarrier: @Sendable () -> Void
    private let capability: PlainpostClientCapability
    private let stateLock = NSCondition()
    private var connection: PlainpostServiceClientConnection
    private var connectionIsInvalid = false
    private var connectionIsConfiguring = false
    private var pending: [
        ObjectIdentifier: [UUID: PendingRPC]
    ] = [:]
    /// The last tagged core request's operation ID (P6-u4).
    private var coreOperationID: UInt64 = 0

    public convenience init() {
        self.init(capability: .app)
    }

    public convenience init(capability: PlainpostClientCapability) {
        self.init(
            connectionFactory: {
                NSXPCClientConnection(
                    machServiceName: Self.machServiceName
                )
            },
            capability: capability
        )
    }

    init(
        connectionFactory: @escaping @Sendable () ->
            PlainpostServiceClientConnection,
        capability: PlainpostClientCapability = .app
    ) {
        self.factory = connectionFactory
        timeouts = PlainpostServiceClientTimeouts()
        timeoutScheduler = DispatchTimeoutScheduler()
        checkoutBarrier = {}
        self.capability = capability
        connection = connectionFactory()
        configure(connection)
    }

    init(
        connectionFactory: @escaping @Sendable () ->
            PlainpostServiceClientConnection,
        timeouts: PlainpostServiceClientTimeouts,
        timeoutScheduler: any PlainpostServiceClientTimeoutScheduling,
        checkoutBarrier: @escaping @Sendable () -> Void = {},
        capability: PlainpostClientCapability = .app
    ) {
        self.factory = connectionFactory
        self.timeouts = timeouts
        self.timeoutScheduler = timeoutScheduler
        self.checkoutBarrier = checkoutBarrier
        self.capability = capability
        connection = connectionFactory()
        configure(connection)
    }

    deinit {
        currentConnection().invalidate()
    }

    public func status() async throws -> PlainpostVaultStatus {
        let result: Result<PlainpostVaultStatus, any Error> =
            await invoke(.control, cancelsLocalWait: true) { service, complete in
                service.status { status, error in
                    guard let status, error == nil else {
                        if let error, status == nil {
                            complete(.failure(
                                PlainpostServiceClientError(dto: error)
                            ))
                        } else {
                            complete(.failure(.serviceUnavailable))
                        }
                        return
                    }
                    do {
                        complete(.success(
                            try PlainpostVaultStatus(dto: status)
                        ))
                    } catch {
                        complete(.failure(.serviceUnavailable))
                    }
                }
            }
        return try result.get()
    }

    public func unlock(reason: String) async throws {
        let result: Result<Void, any Error> =
            await invoke(.interactive) { service, complete in
                service.unlock(reason: reason) { error in
                    if let error {
                        complete(.failure(
                            PlainpostServiceClientError(dto: error)
                        ))
                    } else {
                        complete(.success(()))
                    }
                }
            }
        _ = try result.get()
    }

    public func startOverAfterVaultKeyLoss(reason: String) async throws {
        guard PlainpostClientValidator.permits(.startOverAfterVaultKeyLoss, for: capability) else {
            throw PlainpostServiceClientError.clientUnauthorized
        }
        let result: Result<Void, any Error> =
            await invoke(.interactive) { service, complete in
                service.startOverAfterVaultKeyLoss(reason: reason) { error in
                    if let error {
                        complete(.failure(
                            PlainpostServiceClientError(dto: error)
                        ))
                    } else {
                        complete(.success(()))
                    }
                }
            }
        _ = try result.get()
    }

    /// A reset can take a while (the storage update copies the app DB's mail into the new file): the
    /// semantic deadline.
    public func resetMailStorage() async throws {
        guard PlainpostClientValidator.permits(.resetMailStorage, for: capability) else {
            throw PlainpostServiceClientError.clientUnauthorized
        }
        let result: Result<Void, any Error> =
            await invoke(.semantic) { service, complete in
                service.resetMailStorage { error in
                    complete(error.map { .failure(PlainpostServiceClientError(dto: $0)) } ?? .success(()))
                }
            }
        _ = try result.get()
    }

    /// Reset anyway (phase 7 decision 6): the reset with the core's `force`, after `calendarBusy`.
    public func resetMailStorageAnyway() async throws {
        guard PlainpostClientValidator.permits(.resetMailStorageAnyway, for: capability) else {
            throw PlainpostServiceClientError.clientUnauthorized
        }
        let result: Result<Void, any Error> =
            await invoke(.semantic) { service, complete in
                service.resetMailStorageAnyway { error in
                    complete(error.map { .failure(PlainpostServiceClientError(dto: $0)) } ?? .success(()))
                }
            }
        _ = try result.get()
    }

    public func lock() async throws {
        let result: Result<Void, any Error> =
            await invoke(.control) { service, complete in
                service.lock { error in
                    if let error {
                        complete(.failure(
                            PlainpostServiceClientError(dto: error)
                        ))
                    } else {
                        complete(.success(()))
                    }
                }
            }
        _ = try result.get()
    }

    public func processBackgroundJobs() async throws
        -> PlainpostBackgroundJobResult
    {
        guard capability == .agent else {
            throw PlainpostServiceClientError.clientUnauthorized
        }
        let result: Result<
            PlainpostBackgroundJobResult,
            any Error
        > = await invoke(.semantic) { service, complete in
            service.processBackgroundJobs { response, error in
                guard let response, error == nil else {
                    if let error, response == nil {
                        complete(.failure(
                            PlainpostServiceClientError(dto: error)
                        ))
                    } else {
                        complete(.failure(.serviceUnavailable))
                    }
                    return
                }
                do {
                    complete(.success(
                        try PlainpostBackgroundJobResult(dto: response)
                    ))
                } catch {
                    complete(.failure(.serviceUnavailable))
                }
            }
        }
        return try result.get()
    }

    public func syncDraftToServer(
        draftID: String,
        mailbox: String
    ) async throws -> PlainpostDraftSyncResult {
        guard capability == .cli else {
            throw PlainpostServiceClientError.clientUnauthorized
        }
        guard let request = PlainpostDraftSyncRequestDTO(
            schemaVersion: 1,
            draftID: draftID,
            mailbox: mailbox
        ) else {
            throw PlainpostServiceClientError.invalidRequest
        }
        let result: Result<
            PlainpostDraftSyncResult,
            any Error
        > = await invoke(.semantic) { service, complete in
            service.syncDraftToServer(request) { response, error in
                guard let response, error == nil else {
                    if let error, response == nil {
                        complete(.failure(
                            PlainpostServiceClientError(dto: error)
                        ))
                    } else {
                        complete(.failure(.serviceUnavailable))
                    }
                    return
                }
                do {
                    let decoded = try PlainpostDraftSyncResult(
                        dto: response
                    )
                    guard decoded.draftID == draftID,
                          decoded.mailbox == mailbox
                    else {
                        complete(.failure(.serviceUnavailable))
                        return
                    }
                    complete(.success(decoded))
                } catch {
                    complete(.failure(.serviceUnavailable))
                }
            }
        }
        return try result.get()
    }

    public func perform(_ operation: PlainpostForegroundOperation) async throws
        -> PlainpostForegroundOperationResult
    {
        guard Self.allows(operation.kind, for: capability) else {
            throw PlainpostServiceClientError.clientUnauthorized
        }
        let request: PlainpostForegroundOperationRequestDTO
        do {
            try operation.validate()
            request = try operation.requestDTO()
        } catch { throw PlainpostServiceClientError.invalidRequest }
        // The composer's send: a connection lost after the request left may have sent it (R4-F4).
        let uncertainAfterSend = operation.kind == .deliverDirectDraft
        let result: Result<PlainpostForegroundOperationResult, any Error> =
            await invoke(.semantic, uncertainAfterSend: uncertainAfterSend) { service, complete in
                service.performForegroundOperation(request) { response, error in
                    guard let response, error == nil else {
                        if let error, response == nil {
                            complete(.failure(PlainpostServiceClientError(dto: error)))
                        } else {
                            complete(.failure(.serviceUnavailable))
                        }
                        return
                    }
                    do {
                        let decoded = try PlainpostForegroundOperationResult(responseDTO: response)
                        guard decoded.isSemanticallyCorrelated(
                            with: operation
                        ) else {
                            complete(.failure(.serviceUnavailable))
                            return
                        }
                        complete(.success(decoded))
                    } catch { complete(.failure(.serviceUnavailable)) }
                }
            }
        return try result.get()
    }

    public func performNodeSessionRequest(
        _ request: PlainpostNodeSessionRequest
    ) async throws -> PlainpostNodeSessionResponse {
        guard PlainpostClientValidator.permits(.performNodeSessionRequest, for: capability) else {
            throw PlainpostServiceClientError.clientUnauthorized
        }
        let requestDTO = try request.dto()
        let result: Result<PlainpostNodeSessionResponse, any Error> =
            await invoke(.semantic) { service, complete in
                service.performNodeSessionRequest(requestDTO) { response, error in
                    guard let response, error == nil else {
                        if let error, response == nil {
                            complete(.failure(PlainpostServiceClientError(dto: error)))
                        } else {
                            complete(.failure(.serviceUnavailable))
                        }
                        return
                    }
                    do {
                        complete(.success(try PlainpostNodeSessionResponse(dto: response)))
                    } catch {
                        complete(.failure(.serviceUnavailable))
                    }
                }
            }
        return try result.get()
    }

    public func performNodeAccountCommand(
        _ command: PlainpostNodeAccountCommand
    ) async throws -> PlainpostNodeAccountReply {
        guard PlainpostClientValidator.permits(.performNodeAccountCommand, for: capability) else {
            throw PlainpostServiceClientError.clientUnauthorized
        }
        let payload = try command.encoded()
        // The mirror's status and wake answer at once; a move may take minutes.
        let quick = command == .mirrorStatus || command == .wakeMirror
        let result: Result<PlainpostNodeAccountReply, any Error> =
            await invoke(quick ? .control : .semantic, cancelsLocalWait: quick) { service, complete in
                service.performNodeAccountCommand(payload) { reply, error in
                    guard let reply, error == nil else {
                        if let error, reply == nil {
                            complete(.failure(PlainpostServiceClientError(dto: error)))
                        } else {
                            complete(.failure(.serviceUnavailable))
                        }
                        return
                    }
                    do {
                        complete(.success(try PlainpostNodeAccountReply.decode(reply)))
                    } catch {
                        complete(.failure(.operationFailed))
                    }
                }
            }
        return try result.get()
    }

    public func performNodeTrustCommand(
        _ command: PlainpostNodeTrustCommand
    ) async throws -> PlainpostNodeTrustReply {
        guard PlainpostClientValidator.permits(.performNodeTrustCommand, for: capability) else {
            throw PlainpostServiceClientError.clientUnauthorized
        }
        let payload = try command.encoded()
        let result: Result<PlainpostNodeTrustReply, any Error> =
            await invoke(.trust) { service, complete in
                service.performNodeTrustCommand(payload) { reply, error in
                    guard let reply, error == nil else {
                        if let error, reply == nil {
                            complete(.failure(PlainpostServiceClientError(dto: error)))
                        } else {
                            complete(.failure(.serviceUnavailable))
                        }
                        return
                    }
                    do {
                        complete(.success(try PlainpostNodeTrustReply.decode(reply)))
                    } catch {
                        complete(.failure(.operationFailed))
                    }
                }
            }
        return try result.get()
    }

    // MARK: The core channel (P4-f2)

    public func performCoreRequest(_ envelope: Data, submit: Bool) async throws -> Data {
        let request = try Self.admitCoreRequest(envelope, submit: submit, capability: capability)
        if submit, Self.isCancellable(request), PlainpostClientValidator.permits(.cancelCoreRequest, for: capability) {
            return try await performCancellableCoreRequest(envelope)
        }
        let result: Result<Data, any Error> = await invoke(submit ? .semantic : .coreCall) { service, complete in
            service.performCoreRequest(envelope, submit: submit) { response, error in
                complete(Self.coreResponse(response, error))
            }
        }
        return try result.get()
    }

    public func performCoreRequestBlocking(_ envelope: Data) throws -> Data {
        try Self.admitCoreRequest(envelope, submit: false, capability: capability)
        let result: Result<Data, any Error> = invokeBlocking(.coreCall) { service, complete in
            service.performCoreRequest(envelope, submit: false) { response, error in
                complete(Self.coreResponse(response, error))
            }
        }
        return try result.get()
    }

    /// The core requests whose page the app abandons when it cancels the calling task (P6-u4): a search's Node page
    /// (`NodeSearch`), a read with nothing to keep. Writes (a delivery, a job) run to their end as before.
    static func isCancellable(_ request: CoreAPIV1.Request) -> Bool {
        if case .nodeSearch = request { return true }
        return false
    }

    /// A cancellable submit (P6-u4): tagged with an operation ID unique on this client (so on each of its
    /// connections). Cancelling the calling task ends the wait with `CancellationError` at once and, when the
    /// request went out, sends `cancelCoreRequest` with its ID on the same connection, after the request itself, so
    /// the service cancels its page and frees the lane.
    private func performCancellableCoreRequest(_ envelope: Data) async throws -> Data {
        let operation = CoreOperationCancellation(id: nextCoreOperationID())
        let result: Result<Data, any Error> = await withTaskCancellationHandler {
            await invoke(.semantic, cancelsLocalWait: true) { service, complete in
                service.performCoreRequest(envelope, submit: true, operationID: operation.id) { response, error in
                    operation.finish()
                    complete(Self.coreResponse(response, error))
                }
                operation.sent(to: service)
            }
        } onCancel: {
            operation.cancel()
        }
        return try result.get()
    }

    private func nextCoreOperationID() -> UInt64 {
        stateLock.lock()
        defer { stateLock.unlock() }
        coreOperationID &+= 1
        return coreOperationID
    }

    @discardableResult
    private static func admitCoreRequest(
        _ envelope: Data, submit: Bool, capability: PlainpostClientCapability
    ) throws -> CoreAPIV1.Request {
        guard PlainpostClientValidator.permits(.performCoreRequest, for: capability) else {
            throw PlainpostServiceClientError.clientUnauthorized
        }
        do {
            return try PlainpostCoreRequestPolicy.admit(envelope, mode: submit ? .submit : .call, capability: capability)
        } catch {
            throw PlainpostServiceClientError.invalidRequest
        }
    }

    private static func coreResponse(
        _ response: Data?, _ error: PlainpostXPCErrorDTO?
    ) -> Result<Data, PlainpostServiceClientError> {
        guard let response, error == nil else {
            if let error, response == nil { return .failure(PlainpostServiceClientError(dto: error)) }
            return .failure(.serviceUnavailable)
        }
        guard !response.isEmpty, response.count <= PlainpostCoreRequestPolicy.maximumResponseSize else {
            return .failure(.serviceUnavailable)
        }
        // STO-5: the service's core answered that its store is damaged; the app's prompt follows it.
        MailStorageDamageMonitor.shared.inspect(response)
        return .success(response)
    }

    public func serviceIdentity() async throws -> PlainpostServiceBuildIdentity? {
        guard PlainpostClientValidator.permits(.serviceIdentity, for: capability) else {
            throw PlainpostServiceClientError.clientUnauthorized
        }
        let result: Result<PlainpostServiceBuildIdentity?, any Error> =
            await invoke(.control, cancelsLocalWait: true) { service, complete in
                service.serviceIdentity { bundlePath, buildStamp, error in
                    if let error {
                        complete(.failure(PlainpostServiceClientError(dto: error)))
                        return
                    }
                    guard let bundlePath, let buildStamp,
                          !bundlePath.isEmpty, !buildStamp.isEmpty,
                          bundlePath.utf8.count <= 4096, buildStamp.utf8.count <= 512
                    else {
                        complete(.success(nil))
                        return
                    }
                    complete(.success(PlainpostServiceBuildIdentity(
                        bundlePath: bundlePath,
                        buildStamp: buildStamp
                    )))
                }
            }
        return try result.get()
    }

    private static func allows(
        _ kind: PlainpostForegroundOperationKind,
        for capability: PlainpostClientCapability
    ) -> Bool {
        if capability == .app {
            return true
        }
        guard capability == .cli else {
            return false
        }
        switch kind {
        case .inboxSync, .historicalSync,
             .accountAdd, .accountTest, .replaceAccountCredentials,
             .archive, .delete, .markRead, .markUnread, .flag, .unflag, .move,
             .addLabel, .removeLabel:
            return true
        case .AI, .translateMessage, .approveSend, .denySend,
             .deliverDirectDraft, .deliverBrowserReply, .deleteAccount,
             .googleAccountAdd, .replaceGoogleAccountCredential, .uploadNodeDraft,
             .labelCommand, .journalArchiveBatch, .dispatchArchiveBatch,
             .microsoftAccountAdd, .replaceMicrosoftAccountCredential, .switchGoogleAccountToAppPassword:
            return false
        @unknown default:
            return false
        }
    }

    func invoke<Value: Sendable>(
        _ deadline: Deadline,
        cancelsLocalWait: Bool = false,
        uncertainAfterSend: Bool = false,
        send: @escaping @Sendable (
            PlainpostServiceXPCProtocol,
            @escaping @Sendable (
                Result<Value, PlainpostServiceClientError>
            ) -> Void
        ) -> Void
    ) async -> Result<Value, any Error> {
        let cancellation = cancelsLocalWait ? RPCWaitCancellation() : nil
        return await withTaskCancellationHandler {
            await withCheckedContinuation { continuation in
                start(
                    deadline, cancellation: cancellation, uncertainAfterSend: uncertainAfterSend,
                    reply: { continuation.resume(returning: $0) }, send: send)
            }
        } onCancel: {
            cancellation?.cancel()
        }
    }

    /// `invoke`, waiting on the calling thread: for the core channel's `call`, whose callers
    /// (`SQLiteMailStore`'s write methods) are synchronous. The reply arrives on XPC's queue, so a
    /// caller on any other thread, the main thread included, waits at most the deadline.
    func invokeBlocking<Value: Sendable>(
        _ deadline: Deadline,
        send: @escaping @Sendable (
            PlainpostServiceXPCProtocol,
            @escaping @Sendable (
                Result<Value, PlainpostServiceClientError>
            ) -> Void
        ) -> Void
    ) -> Result<Value, any Error> {
        let box = BlockingReply<Result<Value, any Error>>()
        start(deadline, cancellation: nil, uncertainAfterSend: false, reply: { box.set($0) }, send: send)
        return box.wait()
    }

    private func start<Value: Sendable>(
        _ deadline: Deadline,
        cancellation: RPCWaitCancellation?,
        uncertainAfterSend: Bool,
        reply: @escaping @Sendable (Result<Value, any Error>) -> Void,
        send: @escaping @Sendable (
            PlainpostServiceXPCProtocol,
            @escaping @Sendable (
                Result<Value, PlainpostServiceClientError>
            ) -> Void
        ) -> Void
    ) {
        let identifier = UUID()
        let completion = RPCCompletion<Result<Value, any Error>>(
            reply: reply,
            onFinish: { [weak self] in
                cancellation?.clear()
                self?.unregister(identifier)
            }
        )
        cancellation?.install {
            completion.complete(.failure(CancellationError()))
        }
        guard let current = checkoutAndRegister(
            identifier,
            isCompleted: { completion.isCompleted },
            failure: { drop in
                completion.complete(.failure(Self.dropOutcome(
                    drop, sent: completion.wasSent, uncertainAfterSend: uncertainAfterSend)))
            }
        ) else { return }
        checkoutBarrier()
        guard !completion.isCompleted else { return }

        guard let service = current.remoteService(
            errorHandler: { [weak self, weak current] error in
                guard let self, let current else {
                    completion.complete(.failure(Self.dropOutcome(
                        .of(error), sent: completion.wasSent, uncertainAfterSend: uncertainAfterSend)))
                    return
                }
                self.failConnection(current, drop: .of(error))
            }
        ) else {
            failConnection(current, drop: .invalidated)
            return
        }

        completion.arm(
            timeoutScheduler.schedule(after: timeout(for: deadline)) { [weak self, weak current] in
                guard let self, let current else {
                    completion.complete(.failure(PlainpostServiceClientError.timedOut))
                    return
                }
                self.timeout(identifier, on: current, invalidatesConnection: deadline.invalidatesConnectionOnTimeout) {
                    completion.claim(.failure(PlainpostServiceClientError.timedOut))
                }
            }
        )
        // Cancellation after this admission may still send service-owned work.
        // Never call the proxy under a client/completion lock: it can reply inline.
        guard completion.admitSend() else { return }
        send(service) { completion.complete($0.mapError { $0 as any Error }) }
    }

    private func timeout(for deadline: Deadline) -> TimeInterval {
        switch deadline {
        case .control:
            return timeouts.control
        case .interactive:
            return timeouts.interactive
        case .semantic:
            return timeouts.semantic
        case .trust:
            return timeouts.trust
        case .coreCall:
            return timeouts.coreCall
        }
    }

    private func currentConnection() -> PlainpostServiceClientConnection {
        stateLock.lock()
        defer {
            stateLock.unlock()
        }
        return connection
    }

    private func checkoutAndRegister(
        _ identifier: UUID,
        isCompleted: () -> Bool,
        failure: @escaping @Sendable (ConnectionDrop) -> Void
    ) -> PlainpostServiceClientConnection? {
        stateLock.lock()
        while connectionIsConfiguring && !isCompleted() {
            stateLock.wait()
        }
        // stateLock → completion lock. A racing cancellation unregisters only
        // after this insertion unlocks, or prevents registration entirely.
        guard !isCompleted() else {
            stateLock.unlock()
            return nil
        }
        let needsConfiguration: Bool
        if connectionIsInvalid {
            connection = factory()
            connectionIsInvalid = false
            connectionIsConfiguring = true
            needsConfiguration = true
        } else {
            needsConfiguration = false
        }
        let current = connection
        let key = ObjectIdentifier(current)
        pending[key, default: [:]][identifier] = PendingRPC(fail: failure)
        stateLock.unlock()

        if needsConfiguration {
            configure(current)
            stateLock.lock()
            if connection === current {
                connectionIsConfiguring = false
            }
            stateLock.broadcast()
            stateLock.unlock()
        }
        return current
    }

    private func unregister(_ identifier: UUID) {
        stateLock.lock()
        let keys = Array(pending.keys)
        for key in keys {
            pending[key]?.removeValue(forKey: identifier)
            if pending[key]?.isEmpty == true {
                pending.removeValue(forKey: key)
            }
        }
        // Cancellation can win before registration while another caller configures.
        // Wake that condition waiter without cancelling the shared activation.
        stateLock.broadcast()
        stateLock.unlock()
    }

    private func configure(
        _ connection: PlainpostServiceClientConnection
    ) {
        connection.interruptionHandler = { [weak self, weak connection] in
            guard let connection else {
                return
            }
            self?.failConnection(connection, drop: .interrupted)
        }
        connection.invalidationHandler = { [weak self, weak connection] in
            guard let connection else {
                return
            }
            self?.failConnection(connection, drop: .invalidated)
        }
        connection.activate()
    }

    private func failConnection(
        _ expected: PlainpostServiceClientConnection,
        drop: ConnectionDrop
    ) {
        let failures: [@Sendable (ConnectionDrop) -> Void]
        let shouldInvalidate: Bool

        stateLock.lock()
        let key = ObjectIdentifier(expected)
        failures = pending.removeValue(forKey: key)?.values.map(\.fail) ?? []
        if connection === expected {
            shouldInvalidate = !connectionIsInvalid
            connectionIsInvalid = true
        } else {
            shouldInvalidate = false
        }
        stateLock.unlock()

        if shouldInvalidate {
            expected.invalidate()
        }
        for failure in failures {
            failure(drop)
        }
    }

    private func timeout(
        _ identifier: UUID,
        on expected: PlainpostServiceClientConnection,
        invalidatesConnection: Bool = true,
        claimCompletion: () -> (@Sendable () -> Void)?
    ) {
        let failures: [@Sendable (ConnectionDrop) -> Void]
        let shouldInvalidate: Bool

        stateLock.lock()
        let key = ObjectIdentifier(expected)
        // Membership and once-completion must be won together. Cancelling a
        // Dispatch task cannot stop a timer action that has already started.
        guard pending[key]?[identifier] != nil, let finish = claimCompletion() else {
            stateLock.unlock()
            return
        }
        pending[key]?.removeValue(forKey: identifier)
        guard invalidatesConnection else {
            // A late reply finds the call already completed and is dropped.
            stateLock.unlock()
            finish()
            return
        }
        failures = pending.removeValue(forKey: key)?.values.map(\.fail) ?? []
        if connection === expected {
            shouldInvalidate = !connectionIsInvalid
            connectionIsInvalid = true
        } else {
            shouldInvalidate = false
        }
        stateLock.unlock()

        if shouldInvalidate {
            expected.invalidate()
        }
        // The other calls on a connection this timeout abandons were in flight: as if it was interrupted.
        for failure in failures {
            failure(.interrupted)
        }
        finish()
    }
}

private final class RPCCompletion<Value: Sendable>: @unchecked Sendable {
    private let lock = NSLock()
    private var completed = false
    private var sendAdmitted = false
    private var timeoutTask: (
        (any PlainpostServiceClientTimeoutTask)?
    )
    private var reply: (@Sendable (Value) -> Void)?
    private var onFinish: (@Sendable () -> Void)?

    init(
        reply: @escaping @Sendable (Value) -> Void,
        onFinish: @escaping @Sendable () -> Void
    ) {
        self.reply = reply
        self.onFinish = onFinish
    }

    func arm(_ task: any PlainpostServiceClientTimeoutTask) {
        lock.lock()
        let shouldCancel = completed
        if !shouldCancel {
            timeoutTask = task
        }
        lock.unlock()
        if shouldCancel {
            task.cancel()
        }
    }

    var isCompleted: Bool {
        lock.lock()
        defer {
            lock.unlock()
        }
        return completed
    }

    /// The call's message was handed to the service's proxy (it may have reached the service).
    var wasSent: Bool { lock.withLock { sendAdmitted } }

    func admitSend() -> Bool {
        lock.withLock {
            guard !completed, !sendAdmitted else { return false }
            sendAdmitted = true
            return true
        }
    }

    func complete(_ value: Value) { claim(value)?() }

    // Claim while locked, but detach all effects so stateLock may safely call
    // this method. The returned finalizer must run after stateLock is released.
    func claim(_ value: Value) -> (@Sendable () -> Void)? {
        lock.lock()
        guard !completed else {
            lock.unlock()
            return nil
        }
        completed = true
        let timeoutTask = timeoutTask
        self.timeoutTask = nil
        let reply = reply
        self.reply = nil
        let onFinish = onFinish
        self.onFinish = nil
        lock.unlock()

        return {
            timeoutTask?.cancel()
            onFinish?()
            reply?(value)
        }
    }
}

/// One reply, waited for on the calling thread (`invokeBlocking`).
private final class BlockingReply<Value: Sendable>: @unchecked Sendable {
    private let condition = NSCondition()
    private var value: Value?

    func set(_ newValue: Value) {
        condition.lock()
        if value == nil { value = newValue }
        condition.broadcast()
        condition.unlock()
    }

    func wait() -> Value {
        condition.lock()
        defer { condition.unlock() }
        while value == nil { condition.wait() }
        return value!
    }
}

/// A tagged core request's cancel (P6-u4): sent once, on the connection the request went out on, and only after
/// it went out (a cancel that comes first waits for it); never after its answer.
private final class CoreOperationCancellation: @unchecked Sendable {
    let id: UInt64
    private let lock = NSLock()
    private var service: PlainpostServiceXPCProtocol?
    private var cancelled = false
    private var finished = false

    init(id: UInt64) { self.id = id }

    func sent(to service: PlainpostServiceXPCProtocol) {
        let cancelNow = lock.withLock { () -> Bool in
            guard !finished else { return false }
            if cancelled {
                finished = true
                return true
            }
            self.service = service
            return false
        }
        if cancelNow { service.cancelCoreRequest(operationID: id) }
    }

    func cancel() {
        let service = lock.withLock { () -> PlainpostServiceXPCProtocol? in
            cancelled = true
            guard !finished, let service = self.service else { return nil }
            finished = true
            self.service = nil
            return service
        }
        service?.cancelCoreRequest(operationID: id)
    }

    func finish() {
        lock.withLock {
            finished = true
            service = nil
        }
    }
}

private final class RPCWaitCancellation: @unchecked Sendable {
    private let lock = NSLock()
    private var cancelled = false
    private var action: (@Sendable () -> Void)?

    func install(_ action: @escaping @Sendable () -> Void) {
        let cancelNow = lock.withLock {
            if cancelled { return true }
            self.action = action
            return false
        }
        if cancelNow { action() }
    }

    func cancel() {
        let action = lock.withLock {
            cancelled = true
            let action = self.action
            self.action = nil
            return action
        }
        action?()
    }

    func clear() { lock.withLock { action = nil } }
}

private struct DispatchTimeoutScheduler:
    PlainpostServiceClientTimeoutScheduling
{
    func schedule(
        after delay: TimeInterval,
        action: @escaping @Sendable () -> Void
    ) -> any PlainpostServiceClientTimeoutTask {
        let item = DispatchWorkItem(block: action)
        DispatchQueue.global(qos: .userInitiated).asyncAfter(
            deadline: .now() + delay,
            execute: item
        )
        return DispatchTimeoutTask(item: item)
    }
}

private final class DispatchTimeoutTask:
    PlainpostServiceClientTimeoutTask,
    @unchecked Sendable
{
    private let item: DispatchWorkItem

    init(item: DispatchWorkItem) {
        self.item = item
    }

    func cancel() {
        item.cancel()
    }
}

#if os(macOS)
private final class NSXPCClientConnection:
    NSObject,
    PlainpostServiceClientConnection,
    @unchecked Sendable
{
    private let connection: NSXPCConnection

    var interruptionHandler: (@Sendable () -> Void)? {
        didSet {
            connection.interruptionHandler = interruptionHandler
        }
    }

    var invalidationHandler: (@Sendable () -> Void)? {
        didSet {
            connection.invalidationHandler = invalidationHandler
        }
    }

    init(machServiceName: String) {
        connection = NSXPCConnection(
            machServiceName: machServiceName,
            options: []
        )
        connection.remoteObjectInterface = PlainpostServiceXPCInterface.make()
    }

    func activate() {
        connection.activate()
    }

    func invalidate() {
        connection.invalidate()
    }

    func remoteService(
        errorHandler: @escaping @Sendable (Error) -> Void
    ) -> PlainpostServiceXPCProtocol? {
        connection.remoteObjectProxyWithErrorHandler(
            errorHandler
        ) as? PlainpostServiceXPCProtocol
    }
}
#else
private final class NSXPCClientConnection: PlainpostServiceClientConnection, @unchecked Sendable {
    var interruptionHandler: (@Sendable () -> Void)?
    var invalidationHandler: (@Sendable () -> Void)?

    init(machServiceName _: String) {}
    func activate() {}
    func invalidate() {}
    func remoteService(errorHandler: @escaping @Sendable (Error) -> Void) -> PlainpostServiceXPCProtocol? {
        errorHandler(PlainpostServiceClientError.serviceUnavailable)
        return nil
    }
}
#endif
