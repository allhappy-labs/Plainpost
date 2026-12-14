import CryptoKit
import Foundation
import os
import PlainpostAccountProtocol
import PlainpostNodeTransport

private let nodeSessionLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "node-session")

/// Serializes the complete session-owned request lane, including durable
/// admission, reservation, dispatch, and commit. It deliberately does not
/// use an NSLock across network callbacks or stream consumption.
private actor NodeSessionLane {
    private var occupied = false
    private var waiters: [UUID: CheckedContinuation<Void, Error>] = [:]
    private var order: [UUID] = []

    func acquire() async throws {
        try Task.checkCancellation()
        if !occupied { occupied = true; return }
        let id = UUID()
        try await withTaskCancellationHandler(operation: {
            try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<Void, Error>) in
                if Task.isCancelled {
                    continuation.resume(throwing: CancellationError())
                } else {
                    waiters[id] = continuation
                    order.append(id)
                }
            }
        }, onCancel: {
            Task { await self.cancel(id: id) }
        })
    }

    func release() {
        while let id = order.first {
            order.removeFirst()
            if let waiter = waiters.removeValue(forKey: id) {
                waiter.resume()
                return
            }
        }
        occupied = false
    }

    private func cancel(id: UUID) {
        guard let waiter = waiters.removeValue(forKey: id) else { return }
        order.removeAll { $0 == id }
        waiter.resume(throwing: CancellationError())
    }
}

/// Authenticated private Node sender. A sequence is reserved only after its
/// canonical transcript is built. Ambiguous delivery retains its public
/// whole-second timestamp and digest; a retry rebuilds and re-signs the
/// caller's exact semantic request.
public final class NodeSessionTransport: @unchecked Sendable {
    private let reference: SyncNodeEndpointReference
    private let clientID: AccountDeviceID
    private let endpoint: NodeEndpointURL
    /// The custody half (the Keychain record and the device key); this type adds HTTP.
    public let custody: NodeSessionCustody
    private let client: NodeTLSClient
    private let lane = NodeSessionLane()
    private let authorityEpochLock = NSLock()
    private var authorityEpochs: [LogicalMailboxID: String] = [:]
    /// The signed-request header of the last request dispatched in the lane,
    /// for the Node-signed documents that bind it (`sendCapturingSignedRequest`).
    private var lastSignedHeader: String?

    /// Sees every answer the Node gives this session, for the trust signals
    /// of a Node account (a moved trust head, a removal, a rejected request).
    /// It only observes; the caller still gets the response or error.
    public typealias ResponseObserver = @Sendable (_ method: String, _ path: String, _ response: NodeHTTPResponse) -> Void
    private let responseObserver: ResponseObserver?

    public init(reference: SyncNodeEndpointReference, clientID: AccountDeviceID, endpoint: NodeEndpointURL, store: SyncNodeEndpointStore, identity: AccountDeviceIdentity, client: NodeTLSClient = NodeTLSClient(), responseObserver: ResponseObserver? = nil) throws {
        self.responseObserver = responseObserver
        guard clientID != reference.nodeID,
              let host = endpoint.url.host,
              let port = endpoint.url.port,
              endpoint.url.scheme == "https"
        else { throw AccountRuntimeError.untrustedResponse }
        _ = host
        _ = port
        self.reference = reference; self.clientID = clientID; self.endpoint = endpoint
        self.custody = try NodeSessionCustody(reference: reference, clientID: clientID, endpoint: endpoint, store: store, identity: identity)
        self.client = client
    }

    private func withLane<T>(_ operation: () async throws -> T) async throws -> T {
        try await lane.acquire()
        do {
            try Task.checkCancellation()
            let value = try await operation()
            await lane.release()
            return value
        } catch {
            await lane.release()
            throw error
        }
    }

    public func send(method: String, path: String, body: Data, now: Date = Date(), maximumResponseBytes: Int = NodeTLSClient.maximumResponseBytes, cancellation: NodeHTTPTransportRequestCancellation? = nil) async throws -> NodeHTTPResponse {
        try await withLane {
            try await self.sendSerialized(method: method, path: path, body: body, now: now, maximumResponseBytes: maximumResponseBytes, cancellation: cancellation)
        }
    }

    private func sendSerialized(method: String, path: String, body: Data, now: Date, maximumResponseBytes: Int, cancellation: NodeHTTPTransportRequestCancellation? = nil) async throws -> NodeHTTPResponse {
        do {
            return try await sendSerializedOnce(method: method, path: path, body: body, now: now, maximumResponseBytes: maximumResponseBytes, cancellation: cancellation)
        } catch is CancellationError {
            throw CancellationError()
        } catch {
            nodeSessionLogger.error("node_request_failed method=\(method, privacy: .public) path=\(path, privacy: .public) error=\(String(reflecting: error), privacy: .public)")
            throw error
        }
    }

    private func sendSerializedOnce(method: String, path: String, body: Data, now: Date, maximumResponseBytes: Int, cancellation: NodeHTTPTransportRequestCancellation?) async throws -> NodeHTTPResponse {
        try Task.checkCancellation()
        guard maximumResponseBytes > 0,
              maximumResponseBytes <= NodeTLSClient.maximumBufferedResponseBytes(method: method, path: path) else { throw NodeSessionError.invalidValue }
        guard body.count <= NodeSessionLimits.maximumRequestBodyBytes,
              let host = endpoint.url.host,
              let port = endpoint.url.port
        else { throw AccountRuntimeError.transportFailure }
        try custody.bindClient()
        try await admitBeforeDispatch(method: method, path: path, body: body)
        return try await Self.withSequenceRecovery {
            try await self.reserveAndDispatch(method: method, path: path, body: body, now: now, host: host, port: port, maximumResponseBytes: maximumResponseBytes, cancellation: cancellation)
        }
    }

    /// Sends one request again, on the next sequence, after an answer that
    /// settled its reservation without applying it:
    /// - `ReadSequenceConsumed`: the reservation is already committed, so a
    ///   read is asked again. Exactly once: a second consumed answer is
    ///   reported rather than chased.
    /// - `SequenceBehindNode`: the Node refused a fresh request because it
    ///   already accepted later sequences from this client, and the client has
    ///   moved past them. The refused request never reached the application,
    ///   so it is sent once more after the Node's position.
    private static func withSequenceRecovery<T>(_ attempt: () async throws -> T) async throws -> T {
        var readRetried = false, behindRetried = false
        while true {
            do {
                return try await attempt()
            } catch is ReadSequenceConsumed {
                if readRetried { throw NodeSessionError.applicationResultUncertain }
                readRetried = true
            } catch is SequenceBehindNode {
                if behindRetried { throw NodeSessionError.invalidValue }
                behindRetried = true
            }
        }
    }

    private func reserveAndDispatch(method: String, path: String, body: Data, now: Date, host: String, port: Int, maximumResponseBytes: Int, cancellation: NodeHTTPTransportRequestCancellation?) async throws -> NodeHTTPResponse {
        let reservation = try custody.prepare(method: method, path: path, body: body, issuedAt: NodeSessionCustody.timestamp(now))
        return try await dispatch(reservation.request, maximumResponseBytes: maximumResponseBytes, cancellation: cancellation, freshReservation: reservation.newlyReserved)
    }

    private func admitBeforeDispatch(method: String, path: String, body: Data) async throws {
        let retainedRequest = try custody.pending()
        let retainedMutation = try custody.retainedMutation()
        let isRetryOfRetainedRequest = retainedRequest?.method == method
            && retainedRequest?.path == path
            && retainedRequest?.body == body
        let isAmbiguousAssignment = retainedRequest?.path == "/v1/mailboxes/assignments"
            && !isRetryOfRetainedRequest
        if isAmbiguousAssignment {
            _ = try await reconcilePendingRequestUnlocked()
            // The replay settles the previous exact request; the caller must
            // retry its different request after that strict boundary. Never
            // let one send call leapfrog the retained sequence.
            throw NodeSessionError.applicationResultUncertain
        }
        // A pending request whose body did not survive a restart can never be
        // replayed; reconciling abandons it before this request is reserved.
        let lostBody = retainedRequest.map { $0.body == nil && $0.method != "GET" } ?? false
        if retainedMutation != nil || lostBody {
            _ = try await reconcilePendingRequestUnlocked()
        }
    }

    /// `freshReservation` is true only for a request reserved by this call and
    /// never sent before; only such a request may be re-sent on a new
    /// sequence after the Node refuses it (see `withSequenceRecovery`).
    private func dispatch(_ pending: PreparedRequest, maximumResponseBytes: Int, cancellation: NodeHTTPTransportRequestCancellation? = nil, freshReservation: Bool = false) async throws -> NodeHTTPResponse {
        let response: NodeHTTPResponse
        let boundary = DispatchBoundary()
        let started = ContinuousClock.now
        authorityEpochLock.withLock { lastSignedHeader = pending.signedHeader }
        defer {
            nodeSessionLogger.notice("node_request_timed method=\(pending.method, privacy: .public) route=\(Self.loggedRoute(pending.path), privacy: .public) sequence=\(pending.sequence, privacy: .public) elapsed=\(started.duration(to: .now).formatted(.units(allowed: [.milliseconds])), privacy: .public)")
        }
        do {
            response = try await client.send(NodeHTTPRequest(endpoint: endpoint, method: pending.method, path: pending.path, body: pending.body, additionalHeaders: Self.headers(for: pending)), maximumResponseBytes: maximumResponseBytes, onDispatch: { boundary.markDispatched() }, cancellation: cancellation)
        } catch is CancellationError {
            if boundary.isDispatched { throw NodeSessionError.transportCancellationAfterDispatch }
            throw CancellationError()
        }
        catch where NodeSessionError.provesNotSent(error) {
            try releaseUnsent(pending, freshReservation: freshReservation)
            throw NodeSessionError.nodeUnreachable
        }
        catch let error as NodeSessionError {
            if boundary.isDispatched { throw NodeSessionError.transportFailureAfterDispatch }
            throw error
        }
        catch {
            nodeSessionLogger.error("node_request_transport_error route=\(Self.loggedRoute(pending.path), privacy: .public) dispatched=\(boundary.isDispatched, privacy: .public) error=\(String(reflecting: error), privacy: .public)")
            if boundary.isDispatched { throw NodeSessionError.transportFailureAfterDispatch }
            throw NodeSessionError.transportFailure
        }
        responseObserver?(pending.method, pending.path, response)
        if !(200...299).contains(response.statusCode) {
            nodeSessionLogger.error("node_request_answered path=\(pending.path, privacy: .public) status=\(response.statusCode, privacy: .public) disposition=\(String(describing: ServerDisposition(response)), privacy: .public) sequence=\(pending.sequence, privacy: .public)")
        }
        switch ServerDisposition(response) {
        case .dispatched:
            let retainMutation: Bool
            if pending.path == "/v1/mutations" {
                // A response that crossed dispatch but cannot be decoded is
                // not a deterministic terminal disposition. The operation
                // may already have committed, so preserve the validated
                // canonical replay until an authenticated result settles it.
                guard let expectedKey = Self.mutationIdempotencyKey(in: pending.body),
                      let result = try? NodeSyncCodec.decodeMutationResult(response.body),
                      result.idempotencyKey == expectedKey else {
                    throw NodeSessionError.transportFailureAfterDispatch
                }
                retainMutation = result.state == "pending" || result.state == "recorded"
            } else {
                retainMutation = false
            }
            try custody.commit(sequence: pending.sequence, retainMutation: retainMutation)
            return response
        case .exactSequenceConsumed:
            try custody.commit(sequence: pending.sequence, retainMutation: true)
            if Self.isRepeatableRead(pending.method, path: pending.path) { throw ReadSequenceConsumed() }
            throw NodeSessionError.applicationResultUncertain
        case .definitiveRejection:
            try settleRejection(pending, response: response, freshReservation: freshReservation)
        case .authenticationRejected:
            try custody.rollback(sequence: pending.sequence, requestTranscriptDigest: pending.requestTranscriptDigest)
            throw Self.authenticationRejection(response.headers)
        case .uncertain:
            throw NodeSessionError.transportFailure
        }
    }

    /// A `node-auth-rejected` answer's error: `clockSkew` when its `Date` is more than 4 minutes off this device's
    /// clock (ENG-4, `NodeSessionClockReading`), else `authenticationRejected`. The clock is read as the answer
    /// arrives, not at signing: a request held back for a while must not read as a wrong clock.
    static func authenticationRejection(_ headers: [String: String], now: Date = Date()) -> NodeSessionError {
        if let skew = NodeSessionClockReading.skew(headers: headers, now: now) {
            nodeSessionLogger.error("node_request_clock_skew seconds=\(Int(skew), privacy: .public)")
            return .clockSkew
        }
        return .authenticationRejected
    }

    /// Releases a request the Node refused before consuming its sequence.
    /// When the refusal names the Node's last accepted sequence for this
    /// client and that is at or past this request's, the client fell behind
    /// its own stream: it moves past the Node so the next request lands
    /// instead of being refused forever. It only ever moves forward, and only
    /// with nothing pending (`fastForward`). A fresh request is then sent once
    /// more; a retried one is not, because its earlier delivery may have been
    /// applied before the Node moved on.
    private func settleRejection(_ pending: PreparedRequest, response: NodeHTTPResponse, freshReservation: Bool) throws -> Never {
        let moved: Bool
        if let nodeLast = Self.nodeLastSequence(response) {
            moved = try custody.rollbackAndFastForward(sequence: pending.sequence, requestTranscriptDigest: pending.requestTranscriptDigest, pastNodeSequence: nodeLast)
        } else {
            try custody.rollback(sequence: pending.sequence, requestTranscriptDigest: pending.requestTranscriptDigest)
            moved = false
        }
        if moved, let nodeLast = Self.nodeLastSequence(response) {
            nodeSessionLogger.error("node_sequence_fast_forward path=\(pending.path, privacy: .public) sequence=\(pending.sequence, privacy: .public) node_last=\(nodeLast, privacy: .public)")
            if freshReservation { throw SequenceBehindNode() }
        }
        throw NodeSessionError.invalidValue
    }

    /// The Node's last accepted sequence for this client, sent with
    /// node-sequence-rejected. Header names are matched without case (HTTP/2
    /// lowercases them).
    private static func nodeLastSequence(_ response: NodeHTTPResponse) -> UInt64? {
        guard let text = response.headers.first(where: { $0.key.caseInsensitiveCompare("Plainpost-Node-Last-Sequence") == .orderedSame })?.value,
              let value = UInt64(text), value > 0, String(value) == text else { return nil }
        return value
    }

    /// The Node serves GET without side effects, so a consumed sequence on a
    /// read is not an ambiguous result: whatever the earlier delivery did, it
    /// changed nothing, and the answer it produced is simply lost. Settling
    /// the reservation and asking again is safe. The POST mail reads (`NodeSessionError.isRead`) are the same; `POST /v1/mail/deltas` is the
    /// same read with its cursor in the body; the mirror's long-poll of it is
    /// routinely cancelled to let another request go first, and its replay must
    /// settle the same way. Every other method keeps the exact uncertain
    /// disposition, because its first delivery may have applied and only
    /// reconciliation can tell.
    /// A fresh reservation whose request was never sent is given back, so the next request
    /// doesn't replay it. A replayed one stays: an earlier attempt may have been delivered.
    private func releaseUnsent(_ pending: PreparedRequest, freshReservation: Bool) throws {
        guard freshReservation else { return }
        try custody.rollback(sequence: pending.sequence, requestTranscriptDigest: pending.requestTranscriptDigest)
    }

    /// A request's route for the device log, without the message or account it names.
    /// That this app understands a "recorded" mutation answer (the Node drives a durable
    /// mutation to its end) is in the transport's `Plainpost-Features`
    /// (`NodeHandshake.mutationRecorded`), on every request.
    private static func headers(for pending: PreparedRequest) -> [String: String] {
        ["Plainpost-Signed-Request": pending.signedHeader]
    }

    static func loggedRoute(_ path: String) -> String {
        path.split(separator: "/").prefix(3).joined(separator: "/")
    }

    private static func isRepeatableRead(_ method: String, path: String) -> Bool {
        NodeSessionError.isRead(method: method, path: path)
    }

    /// Internal signal that a read's reservation was committed after the Node
    /// reported its sequence consumed. It never escapes the transport: `send`
    /// and `stream` turn it into one fresh attempt, and replay turns it into
    /// "nothing left to reconcile".
    private struct ReadSequenceConsumed: Error {}

    /// Internal signal that a fresh request was refused because the Node is
    /// ahead of this client, and the client has moved past it. Like
    /// `ReadSequenceConsumed` it never escapes the transport.
    private struct SequenceBehindNode: Error {}

    private typealias PreparedRequest = NodeSessionPreparedRequest

    private static func mutationIdempotencyKey(in body: Data) -> String? {
        guard let request = try? NodeSyncCodec.decodeMutationRequest(body),
              let operation = try? NodeSyncCodec.decodeOperation(request.canonicalOperation) else { return nil }
        return operation.unsigned.idempotencyKey
    }

}

private final class DispatchBoundary: @unchecked Sendable {
    private let lock = NSLock()
    private var dispatched = false
    func markDispatched() { lock.lock(); dispatched = true; lock.unlock() }
    var isDispatched: Bool { lock.lock(); defer { lock.unlock() }; return dispatched }
}

extension NodeSessionTransport: NodeMutationOperationSigning, NodeAuthorityEpochUpdating {
    /// Installs an authority epoch only after the authenticated assignments
    /// response has supplied it. Trust epoch remains endpoint/session scoped.
    ///
    /// A logical mailbox's authority epoch only increases on the Node, so the
    /// install is monotonic: concurrent reads (`/v1/mail/accounts`, legacy
    /// assignments) whose responses complete out of order can never replace
    /// a newer epoch with an older one. The compare and the write happen under
    /// one lock.
    public func setAuthorityEpoch(_ epoch: String, for logicalMailboxID: LogicalMailboxID) throws {
        guard let value = UInt64(epoch), value > 0, String(value) == epoch else { throw AccountRuntimeError.untrustedResponse }
        authorityEpochLock.lock()
        if let installed = authorityEpochs[logicalMailboxID].flatMap(UInt64.init), installed >= value {
            authorityEpochLock.unlock()
            return
        }
        authorityEpochs[logicalMailboxID] = epoch
        authorityEpochLock.unlock()
    }

    /// The authority epoch installed for `logicalMailboxID`, if any (what the next signed operation carries).
    func installedAuthorityEpoch(for logicalMailboxID: LogicalMailboxID) -> String? {
        authorityEpochLock.withLock { authorityEpochs[logicalMailboxID] }
    }

    public func signMutation(
        variant: NodeSyncOperationVariant,
        logicalMailboxID: LogicalMailboxID,
        idempotencyKey: String,
        issuedAt: String
    ) throws -> Data {
        authorityEpochLock.lock()
        let authorityEpoch = authorityEpochs[logicalMailboxID]
        authorityEpochLock.unlock()
        guard let authorityEpoch else { throw AccountRuntimeError.untrustedResponse }
        return try custody.signOperation(variant: variant, logicalMailboxID: logicalMailboxID, idempotencyKey: idempotencyKey, issuedAt: issuedAt, authorityEpoch: authorityEpoch)
    }
}

extension NodeSessionTransport: NodePendingRequestReconciling, NodePendingMutationReconciling {
    /// Replays the exact authenticated request retained by the device-only
    /// pending record. This is deliberately separate from `send`: a caller
    /// must settle any ambiguous prior request before it can reserve a new
    /// sequence or sign a different request.
    public func reconcilePendingRequest() async throws -> NodeHTTPResponse? {
        try await withLane {
            try await self.reconcilePendingRequestUnlocked()
        }
    }

    private func reconcilePendingRequestUnlocked() async throws -> NodeHTTPResponse? {
        // A pending request signed as this device's previous ID can never be
        // replayed under this one; binding drops it with that ID's count.
        try custody.bindClient()
        var attempts = 0
        while let response = try await reconcileOnePendingRequest() {
            guard Self.isPendingMutation(response) else { return response }
            guard attempts < Self.maximumPendingReconciliationAttempts else {
                throw NodeSessionError.applicationResultUncertain
            }
            attempts += 1
            try Task.checkCancellation()
            try await Task.sleep(for: .seconds(1))
        }
        return nil
    }

    /// Compatibility narrowing for mutation callers that need the decoded
    /// result. Non-mutation pending requests are left to the generic request
    /// reconciliation path used by reads and provider assignments.
    public func reconcilePendingMutation() async throws -> NodeHTTPResponse? {
        guard let response = try await reconcilePendingRequest(),
              (try? NodeSyncCodec.decodeMutationResult(response.body)) != nil else { return nil }
        return response
    }

    private static let maximumPendingReconciliationAttempts = 120

    private func reconcileOnePendingRequest() async throws -> NodeHTTPResponse? {
        if let pending = try custody.pending(),
           let response = try await reconcile(pending) {
            return response
        }
        guard let retained = try custody.retainedMutation() else { return nil }
        return try await dispatchRetainedMutation(retained)
    }

    private static func isPendingMutation(_ response: NodeHTTPResponse) -> Bool {
        guard (200...299).contains(response.statusCode),
              let result = try? NodeSyncCodec.decodeMutationResult(response.body) else { return false }
        return result.state == "pending" || result.state == "recorded"
    }

    private func reconcile(_ pending: SyncNodePendingRequest) async throws -> NodeHTTPResponse? {
        guard let method = pending.method,
              ["GET", "POST", "PUT", "DELETE"].contains(method),
              let path = pending.path,
              !path.isEmpty,
              let host = endpoint.url.host,
              let port = endpoint.url.port,
              let epoch = UInt64(reference.trustEpoch.wireValue)
        else { throw NodeSessionError.applicationResultUncertain }
        // GET has no body and can be safely reconstructed after restart. A
        // body-bearing generic request is intentionally not durable; if its
        // process-local copy is gone, fail closed rather than inventing bytes.
        _ = (host, port, epoch)
        let prepared = try custody.replay(pending, method: method, path: path)
        guard prepared.requestTranscriptDigest == pending.requestTranscriptDigest else {
            // The body of a lost generic request lived only in the process
            // that sent it. It can never be replayed, so it is abandoned: never
            // re-sent, so nothing applies twice. The stream goes on past it,
            // and the Node accepts the gap.
            if pending.body == nil, method != "GET" {
                try custody.abandonLostBody(pending)
                nodeSessionLogger.notice("node_pending_abandoned method=\(method, privacy: .public) path=\(path, privacy: .public) sequence=\(pending.sequence, privacy: .public)")
                return nil
            }
            throw NodeSessionError.applicationResultUncertain
        }
        // Method/path are bound to the retained transcript digest above, so the
        // request-class ceiling survives replay without persisting secret bodies
        // or accepting an arbitrary caller-supplied larger allowance.
        do {
            return try await dispatch(prepared, maximumResponseBytes: NodeTLSClient.maximumBufferedResponseBytes(method: method, path: path))
        } catch is ReadSequenceConsumed {
            // A replayed read whose sequence was already consumed is settled:
            // the reservation is committed and the read changed nothing, so
            // there is no result to recover. The caller proceeds and asks its
            // own read on the next sequence.
            return nil
        }
    }

    private func dispatchRetainedMutation(_ retained: SyncNodePendingRequest) async throws -> NodeHTTPResponse {
        guard let method = retained.method, method == "POST", let path = retained.path, path == "/v1/mutations", let body = retained.body,
              let host = endpoint.url.host, let port = endpoint.url.port,
              let epoch = UInt64(reference.trustEpoch.wireValue) else {
            throw NodeSessionError.applicationResultUncertain
        }
        _ = (host, port, epoch)
        // No issuedAt adoption: a pending reservation here is another request's, and the digest check refuses it.
        let reservation = try custody.prepare(method: method, path: path, body: body, issuedAt: NodeSessionCustody.timestamp(Date()), adoptingPendingIssuedAt: false)
        return try await dispatch(reservation.request, maximumResponseBytes: NodeTLSClient.maximumResponseBytes)
    }
}

extension NodeSessionTransport: NodeSessionRequestSending, NodeSessionRequestScopedSending {
    public func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        try await send(method: method, path: path, body: body, now: Date(), maximumResponseBytes: maximumResponseBytes)
    }

    public func send(method: String, path: String, body: Data, maximumResponseBytes: Int, cancellation: NodeHTTPTransportRequestCancellation) async throws -> NodeHTTPResponse {
        try await withLane {
            try await self.sendSerialized(method: method, path: path, body: body, now: Date(), maximumResponseBytes: maximumResponseBytes, cancellation: cancellation)
        }
    }
}

extension NodeSessionTransport: NodeSessionStreamingRequestSending {
    public func stream(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPStreamResponse {
        try await withLane {
            try await self.streamSerialized(method: method, path: path, body: body, maximumResponseBytes: maximumResponseBytes)
        }
    }

    private func streamSerialized(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPStreamResponse {
        try Task.checkCancellation()
        guard body.count <= NodeSessionLimits.maximumRequestBodyBytes,
              let host = endpoint.url.host,
              let port = endpoint.url.port,
              let epoch = UInt64(reference.trustEpoch.wireValue) else {
            throw AccountRuntimeError.transportFailure
        }
        try custody.bindClient()
        try await admitBeforeDispatch(method: method, path: path, body: body)
        // Same single fresh attempts as `send`; see `withSequenceRecovery`.
        return try await Self.withSequenceRecovery {
            try await self.reserveAndStream(method: method, path: path, body: body, host: host, port: port, epoch: epoch, maximumResponseBytes: maximumResponseBytes)
        }
    }

    private func reserveAndStream(method: String, path: String, body: Data, host: String, port: Int, epoch: UInt64, maximumResponseBytes: Int) async throws -> NodeHTTPStreamResponse {
        _ = (host, port, epoch)
        let prepared = try custody.prepare(method: method, path: path, body: body, issuedAt: NodeSessionCustody.timestamp(Date()))
        let reservation = (reservation: prepared.request, newlyReserved: prepared.newlyReserved)
        let pending = prepared.request
        let request = NodeHTTPRequest(endpoint: endpoint, method: pending.method, path: pending.path, body: pending.body, additionalHeaders: ["Plainpost-Signed-Request": pending.signedHeader])
        let response: NodeHTTPStreamResponse
        let boundary = DispatchBoundary()
        do {
            response = try await client.stream(request, maximumResponseBytes: maximumResponseBytes, onDispatch: { boundary.markDispatched() })
        } catch is CancellationError {
            if boundary.isDispatched { throw NodeSessionError.transportCancellationAfterDispatch }
            throw CancellationError()
        } catch where NodeSessionError.provesNotSent(error) {
            try releaseUnsent(pending, freshReservation: reservation.newlyReserved)
            throw NodeSessionError.nodeUnreachable
        } catch let error as NodeSessionError {
            if boundary.isDispatched { throw NodeSessionError.transportFailureAfterDispatch }
            throw error
        } catch {
            if boundary.isDispatched { throw NodeSessionError.transportFailureAfterDispatch }
            throw NodeSessionError.transportFailure
        }
        guard !(200...299).contains(response.statusCode) else {
            do {
                try custody.commit(sequence: pending.sequence, retainMutation: false)
            } catch {
                response.bytes.cancel()
                throw error
            }
            return response
        }
		let body: Data
		do {
			body = try await Self.collect(response.bytes, maximumResponseBytes: NodeTLSClient.maximumResponseBytes)
		} catch is CancellationError {
			throw NodeSessionError.transportCancellationAfterDispatch
		} catch is NodeSessionError {
			throw NodeSessionError.transportFailureAfterDispatch
		} catch {
			throw NodeSessionError.transportFailureAfterDispatch
		}
        let buffered = NodeHTTPResponse(statusCode: response.statusCode, url: response.url, headers: response.headers, body: body)
        switch ServerDisposition(buffered) {
        case .dispatched:
            try custody.commit(sequence: pending.sequence, retainMutation: false)
            return NodeHTTPStreamResponse(statusCode: response.statusCode, url: response.url, headers: response.headers, bytes: Self.oneShot(body))
        case .exactSequenceConsumed:
            try custody.commit(sequence: pending.sequence, retainMutation: true)
            if Self.isRepeatableRead(pending.method, path: pending.path) { throw ReadSequenceConsumed() }
            throw NodeSessionError.applicationResultUncertain
        case .definitiveRejection:
            try settleRejection(pending, response: buffered, freshReservation: reservation.newlyReserved)
        case .authenticationRejected:
            try custody.rollback(sequence: pending.sequence, requestTranscriptDigest: pending.requestTranscriptDigest)
            throw Self.authenticationRejection(buffered.headers)
        case .uncertain:
            throw NodeSessionError.transportFailure
        }
    }

    private static func collect(_ input: PlainpostByteStream, maximumResponseBytes: Int) async throws -> Data {
        var result = Data()
        for try await chunk in input {
            guard chunk.count <= maximumResponseBytes - result.count else { throw NodeSessionError.invalidValue }
            result.append(chunk)
        }
        return result
    }

    private static func oneShot(_ body: Data) -> PlainpostByteStream {
        let stream = PlainpostByteStream(capacity: 1)
        let producer = stream.producer
        Task {
            do {
                try await producer.send(body)
                producer.finish()
            } catch {
                producer.fail(error)
            }
        }
        return stream
    }
}

/// A received response has passed through the Node transport. The only
/// pre-dispatch outcomes are the closed, fixed middleware problem documents
/// and the Node's pre-admission "about:blank" problems; every other response
/// was emitted by the application after Consume and must advance the
/// reservation, regardless of its HTTP status.
///
/// "about:blank" is written only by the Node's HTTP front (httpserver), before
/// authentication: while it is not admitting requests (restore, startup, an
/// unready database) and for unknown routes. Such a request never reached
/// Consume. Counting it as dispatched moved the client ahead of the Node by
/// one sequence per request, which wedged the stream on 2026-10-19. It is
/// uncertain instead: the reservation is kept and the same request retried.
private enum ServerDisposition {
    case dispatched
    case exactSequenceConsumed
    case definitiveRejection
    case authenticationRejected
    case uncertain

    init(_ response: NodeHTTPResponse) {
        guard let problem = Self.fixedProblem(response) else { self = .dispatched; return }
        switch (problem.type, problem.status) {
        case ("urn:plainpost:node-sequence-consumed", 409): self = .exactSequenceConsumed
        case ("urn:plainpost:node-auth-rejected", 401): self = .authenticationRejected
        case ("urn:plainpost:node-request-too-large", 413),
             ("urn:plainpost:node-sequence-rejected", 409): self = .definitiveRejection
        case ("urn:plainpost:node-sequence-unavailable", 503): self = .uncertain
        case ("about:blank", _): self = .uncertain
        default: self = .dispatched
        }
    }

    private static func fixedProblem(_ response: NodeHTTPResponse) -> (type: String, status: Int)? {
        NodeSessionFixedProblem(statusCode: response.statusCode, body: response.body).map { ($0.type, $0.status) }
    }
}

extension NodeSessionTransport: NodeSignedRequestCapturing {
    /// Sends one request like `send` and also returns the digest of the exact
    /// signed-request header the Node answered: a Node-signed trust page binds
    /// it, so a page can't be replayed to another request.
    public func sendCapturingSignedRequest(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeSignedResponse {
        try await capture(method: method, path: path, body: body, maximumResponseBytes: maximumResponseBytes, cancellation: nil)
    }

    public func sendCapturingSignedRequest(method: String, path: String, body: Data, maximumResponseBytes: Int, cancellation: NodeHTTPTransportRequestCancellation) async throws -> NodeSignedResponse {
        try await capture(method: method, path: path, body: body, maximumResponseBytes: maximumResponseBytes, cancellation: cancellation)
    }

    private func capture(method: String, path: String, body: Data, maximumResponseBytes: Int, cancellation: NodeHTTPTransportRequestCancellation?) async throws -> NodeSignedResponse {
        try await withLane {
            self.authorityEpochLock.withLock { self.lastSignedHeader = nil }
            let response = try await self.sendSerialized(method: method, path: path, body: body, now: Date(), maximumResponseBytes: maximumResponseBytes, cancellation: cancellation)
            guard let header = self.authorityEpochLock.withLock({ self.lastSignedHeader }) else { throw NodeSessionError.applicationResultUncertain }
            return NodeSignedResponse(response: response, signedRequestDigest: Data(SHA256.hash(data: Data(header.utf8))))
        }
    }
}

/// One signed, reserved Node request: the `Plainpost.NodeRequest.v1` transcript's digest, the
/// `Plainpost-Signed-Request` header and the exact bytes they cover.
public struct NodeSessionPreparedRequest: Equatable, Sendable {
    public let sequence: UInt64
    public let requestTranscriptDigest: Data
    public let body: Data
    public let method: String
    public let path: String
    public let issuedAt: String
    public let signedHeader: String

    /// The SHA-256 of the signed header: what a Node-signed trust page binds (`sendCapturingSignedRequest`).
    public var signedRequestDigest: Data { Data(SHA256.hash(data: Data(signedHeader.utf8))) }
}

/// The custody half of a Node session (P6-a; phase 6 plan, decision 3): the device key and the session's
/// ThisDeviceOnly Keychain record (`SyncNodeEndpointStore`), with no HTTP. `NodeSessionTransport` sends
/// through it today; the core's Node lane asks it through the NodeSession host port
/// (`CoreNodeSessionHost`) once it owns the sequence. Each method is one custody step with today's
/// semantics: reserve and sign, commit (retaining a mutation or not), the digest-fenced rollback, the
/// fast-forward past the Node's last sequence, the lost-body abandon, clearing the retained mutation,
/// binding the client, and signing a mutation operation at a given authority epoch.
public final class NodeSessionCustody: @unchecked Sendable {
    public let reference: SyncNodeEndpointReference
    public let clientID: AccountDeviceID
    public let endpoint: NodeEndpointURL
    public let store: SyncNodeEndpointStore
    private let identity: AccountDeviceIdentity

    public init(reference: SyncNodeEndpointReference, clientID: AccountDeviceID, endpoint: NodeEndpointURL, store: SyncNodeEndpointStore, identity: AccountDeviceIdentity) throws {
        guard clientID != reference.nodeID, endpoint.url.host != nil, endpoint.url.port != nil, endpoint.url.scheme == "https"
        else { throw AccountRuntimeError.untrustedResponse }
        self.reference = reference; self.clientID = clientID; self.endpoint = endpoint
        self.store = store; self.identity = identity
    }

    /// The signed request's audience: the endpoint's host and explicit port.
    public var audience: String {
        get throws {
            guard let host = endpoint.url.host, let port = endpoint.url.port else { throw AccountRuntimeError.transportFailure }
            return "\(host):\(port)"
        }
    }

    /// Binds the record's stream to this device (`SyncNodeEndpointStore.bindClient`).
    @discardableResult
    public func bindClient() throws -> Bool {
        try store.bindClient(clientID, for: reference)
    }

    /// Reserves the next sequence for `method`, `path` and `body` signed at `issuedAt`, persisting the body
    /// where the record keeps it (`reservePending`). A request identical to the one already pending gets that
    /// reservation, re-signed at its own issuedAt when `adoptingPendingIssuedAt` (newlyReserved false).
    /// A reservation that isn't this request's is `applicationResultUncertain`.
    public func prepare(method: String, path: String, body: Data, issuedAt: String, adoptingPendingIssuedAt: Bool = true) throws -> (request: NodeSessionPreparedRequest, newlyReserved: Bool) {
        guard let epoch = UInt64(reference.trustEpoch.wireValue) else { throw AccountRuntimeError.untrustedResponse }
        let sequence = try store.load(for: reference).nextSequence
        let candidate = try sign(sequence: sequence, epoch: epoch, method: method, path: path, body: body, issuedAt: issuedAt)
        let reservation = try store.reservePending(for: reference, sequence: sequence, issuedAt: candidate.issuedAt, requestTranscriptDigest: candidate.requestTranscriptDigest, method: method, path: path, body: body)
        let prepared = adoptingPendingIssuedAt && reservation.reservation.issuedAt != candidate.issuedAt
            ? try sign(sequence: sequence, epoch: epoch, method: method, path: path, body: body, issuedAt: reservation.reservation.issuedAt)
            : candidate
        guard reservation.reservation.sequence == sequence, reservation.reservation.requestTranscriptDigest == prepared.requestTranscriptDigest else { throw NodeSessionError.applicationResultUncertain }
        return (prepared, reservation.newlyReserved)
    }

    /// Rebuilds a held request (pending or retained) at its own sequence and issuedAt, for replay. A lost
    /// body is rebuilt as empty, so its digest won't match the held one.
    public func replay(_ held: SyncNodePendingRequest, method: String, path: String) throws -> NodeSessionPreparedRequest {
        guard let epoch = UInt64(reference.trustEpoch.wireValue) else { throw NodeSessionError.applicationResultUncertain }
        return try sign(sequence: held.sequence, epoch: epoch, method: method, path: path, body: held.body ?? Data(), issuedAt: held.issuedAt)
    }

    /// The Node consumed the sequence. `retainMutation` keeps a `/v1/mutations` body as the retained mutation.
    public func commit(sequence: UInt64, retainMutation: Bool) throws {
        try store.commitPending(for: reference, sequence: sequence, retainMutation: retainMutation, clientID: clientID)
    }

    /// The Node refused the request before consuming its sequence; fenced by the transcript digest.
    public func rollback(sequence: UInt64, requestTranscriptDigest: Data) throws {
        try store.rollbackPending(for: reference, sequence: sequence, requestTranscriptDigest: requestTranscriptDigest)
    }

    /// Moves the next sequence past the Node's last accepted one; whether it moved.
    @discardableResult
    public func fastForward(pastNodeSequence nodeLastSequence: UInt64) throws -> Bool {
        try store.fastForward(for: reference, pastNodeSequence: nodeLastSequence)
    }

    /// The Node refused the request without consuming it and named its last sequence: the digest-fenced
    /// rollback and the fast-forward past that sequence in one write (`rollbackAndFastForward`); whether
    /// the sequence moved.
    @discardableResult
    public func rollbackAndFastForward(sequence: UInt64, requestTranscriptDigest: Data, pastNodeSequence nodeLastSequence: UInt64) throws -> Bool {
        try store.rollbackAndFastForward(for: reference, sequence: sequence, requestTranscriptDigest: requestTranscriptDigest, pastNodeSequence: nodeLastSequence)
    }

    /// A pending non-GET request whose body didn't survive a restart can never be replayed: it is committed
    /// without retaining, and the Node accepts the gap.
    public func abandonLostBody(_ pending: SyncNodePendingRequest) throws {
        guard pending.body == nil, pending.method != "GET" else { throw NodeSessionError.applicationResultUncertain }
        try store.commitPending(for: reference, sequence: pending.sequence, retainMutation: false, clientID: clientID)
    }

    public func clearRetainedMutation() throws {
        try store.clearRetainedMutation(for: reference)
    }

    /// The pending request, with its body when the record or this process still has it.
    public func pending() throws -> SyncNodePendingRequest? {
        try store.loadPending(for: reference)
    }

    /// The retained `/v1/mutations` request, with its body.
    public func retainedMutation() throws -> SyncNodePendingRequest? {
        try store.loadRetainedMutation(for: reference)
    }

    public func isTerminal() throws -> Bool {
        try store.isTerminal(for: reference)
    }

    /// Signs one mutation operation as this device at `authorityEpoch` (the caller keeps the epochs).
    public func signOperation(variant: NodeSyncOperationVariant, logicalMailboxID: LogicalMailboxID, idempotencyKey: String, issuedAt: String, authorityEpoch: String, actor: NodeSyncOperationActor = .human) throws -> Data {
        let unsigned = try NodeSyncUnsignedOperation(
            accountID: reference.accountID.rawValue,
            authorityEpoch: authorityEpoch,
            clientID: clientID.rawValue,
            idempotencyKey: idempotencyKey,
            issuedAt: issuedAt,
            logicalMailboxID: logicalMailboxID,
            nodeID: reference.nodeID.rawValue,
            operation: variant,
            trustEpoch: reference.trustEpoch.wireValue,
            actor: actor
        )
        let signature = try identity.signature(for: NodeSyncCodec.operationTranscript(unsigned))
        return try NodeSyncCodec.encodeOperation(try NodeSyncOperation(unsigned: unsigned, signature: signature))
    }

    /// The transcript's issuedAt: UTC, whole seconds.
    public static func timestamp(_ value: Date) -> String {
        let formatter = DateFormatter()
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = TimeZone(secondsFromGMT: 0)
        formatter.dateFormat = "yyyy-MM-dd'T'HH:mm:ss'Z'"
        return formatter.string(from: Date(timeIntervalSince1970: value.timeIntervalSince1970.rounded(.towardZero)))
    }

    private func sign(sequence: UInt64, epoch: UInt64, method: String, path: String, body: Data, issuedAt: String) throws -> NodeSessionPreparedRequest {
        let unsigned = try SignedRequestV1(accountID: reference.accountID.rawValue, clientID: clientID.rawValue, nodeID: reference.nodeID.rawValue, trustEpoch: epoch, audience: try audience, sequence: sequence, method: method, path: path, bodySHA256: Data(SHA256.hash(data: body)), issuedAt: issuedAt, signature: Data(repeating: 0, count: 64))
        let transcript = try NodeSessionTranscript.request(unsigned)
        let signature = try identity.signature(for: transcript)
        let signed = try SignedRequestV1(accountID: unsigned.accountID, clientID: unsigned.clientID, nodeID: unsigned.nodeID, trustEpoch: unsigned.trustEpoch, audience: unsigned.audience, sequence: unsigned.sequence, method: unsigned.method, path: unsigned.path, bodySHA256: unsigned.bodySHA256, issuedAt: unsigned.issuedAt, signature: signature)
        return NodeSessionPreparedRequest(sequence: sequence, requestTranscriptDigest: Data(SHA256.hash(data: transcript)), body: body, method: method, path: path, issuedAt: issuedAt, signedHeader: try Self.header(signed))
    }

    private static func header(_ value: SignedRequestV1) throws -> String {
        let fields: [String: String] = [
            "kind": "node.signed-request.v1", "accountID": value.accountID, "clientID": value.clientID,
            "nodeID": value.nodeID, "trustEpoch": String(value.trustEpoch), "audience": value.audience,
            "sequence": String(value.sequence), "method": value.method, "path": value.path,
            "bodySHA256": NodeSessionWire.encodeBase64URL(value.bodySHA256), "issuedAt": value.issuedAt,
            "signature": NodeSessionWire.encodeBase64URL(value.signature),
        ]
        let wire = try JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys, .withoutEscapingSlashes])
        guard wire.count <= 8_192, let header = String(data: wire, encoding: .utf8) else { throw AccountRuntimeError.transportFailure }
        return header
    }
}
