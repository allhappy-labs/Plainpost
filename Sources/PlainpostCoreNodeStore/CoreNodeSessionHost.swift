import CryptoKit
import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCoreBridge
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// The NodeSession host port (P6-a; phase 6 plan, decision 3): the core's Node client speaks HTTPS itself
/// and asks this host for each custody step of the device's Node session. Custody stays here: the
/// signing key in the Secure Enclave and the ThisDeviceOnly Keychain record (`SyncNodeEndpointStore`)
/// that holds the sequence, the pending request and the retained mutation, reached through
/// `NodeSessionCustody`, today's custody code with the HTTP removed. Every answer is synchronous local
/// work (Keychain and signing), shared by both apps (the Mac runs it in the service, next to its writer
/// core; the iPhone in the app).
///
/// The host that owns the device's Node-account membership resolves a Node account ID to the session
/// (`Resolve`): its admission and binding (today's `NodeSessionCheck`) and its custody. Until the core's
/// lane calls the port (P6-t) and the apps install a resolver (P6-h1/h2), nothing asks it outside tests.
public struct CoreNodeSessionHost: Sendable {
    /// The session `resolve` found for a Node account.
    public struct Session: Sendable {
        public enum Admission: Sendable, Equatable {
            case readWrite(binding: String)
            /// noSession or notAdmitted.
            case refused(CoreAPIV1.NodeSessionRefusal)
        }

        public let admission: Admission
        /// The custody of the session's record; nil when there is no session (no membership, identity,
        /// endpoint or record).
        public let custody: NodeSessionCustody?

        public init(admission: Admission, custody: NodeSessionCustody?) {
            self.admission = admission; self.custody = custody
        }

        public static let none = Session(admission: .refused(.noSession), custody: nil)
    }

    public typealias Resolve = @Sendable (_ nodeAccountID: String) throws -> Session

    private let resolve: Resolve

    public init(resolve: @escaping Resolve) {
        self.resolve = resolve
    }

    /// The Node session host requests' family in the host-request registry.
    /// A writer core that closes or resets ends its Node lane, so the lane's custody leases are released
    /// with it (whether or not a host is still installed).
    public static let family = CoreHostRequests.Family(
        name: "nodeSession", unavailable: "no Node session host is installed in this process",
        writerCoreStopped: { SyncNodeEndpointStore.releaseLeases(heldBy: .lane) }
    ) { request in
        switch request {
        case .nodeSessionCheck, .nodeSessionBindClient, .nodeSessionPrepare, .nodeSessionSettle, .nodeSessionPending,
             .nodeSessionSignOperation, .nodeSessionLease, .nodeSessionRelease: true
        default: false
        }
    }

    /// Installs `host` as the process's Node session answerer, or uninstalls it with nil.
    public static func install(_ host: CoreNodeSessionHost?) {
        guard let host else { return CoreHostRequests.install(family, nil) }
        let answer: CoreHostRequests.Answer = { request in
            guard let result = try host.answer(request) else {
                throw CoreHostRequests.Unavailable(description: "not a Node session request")
            }
            return result
        }
        CoreHostRequests.install(family, answer)
    }

    /// The answer to a Node session host request, or nil for any other request. A refusal is an answer;
    /// a thrown error is a custody failure the core reports as host_failed (an unreadable record).
    public func answer(_ request: CoreAPIV1.HostRequest) throws -> CoreAPIV1.HostResult? {
        switch request {
        case .nodeSessionCheck(let check): .nodeSessionCheckResult(try self.check(check))
        case .nodeSessionBindClient(let bind): .nodeSessionBindClientResult(try bindClient(bind))
        case .nodeSessionPrepare(let prepare): .nodeSessionPrepareResult(try self.prepare(prepare))
        case .nodeSessionSettle(let settle): .nodeSessionSettleResult(try self.settle(settle))
        case .nodeSessionPending(let pending): .nodeSessionPendingResult(try self.pending(pending))
        case .nodeSessionSignOperation(let sign): .nodeSessionSignOperationResult(try signOperation(sign))
        case .nodeSessionLease(let lease): .nodeSessionLeaseResult(try self.lease(lease))
        case .nodeSessionRelease(let release): .nodeSessionReleaseResult(try self.release(release))
        default: nil
        }
    }

    // MARK: The steps

    private func check(_ request: CoreAPIV1.HostNodeSessionCheck) throws -> CoreAPIV1.HostNodeSessionCheckResult {
        let session = try resolve(request.nodeAccountID)
        guard case .readWrite(let binding) = session.admission, let custody = session.custody else {
            if case .refused(let refusal) = session.admission, refusal == .notAdmitted { return .init(admission: .refused, refusal: .notAdmitted) }
            return .init(admission: .refused, refusal: .noSession)
        }
        return .init(
            admission: .readWrite, binding: binding, endpoint: custody.endpoint.url.absoluteString,
            clientID: custody.clientID.rawValue, nodeID: custody.reference.nodeID.rawValue,
            trustEpoch: custody.reference.trustEpoch.wireValue)
    }

    private func bindClient(_ request: CoreAPIV1.HostNodeSessionBindClient) throws -> CoreAPIV1.HostNodeSessionBindClientResult {
        guard let custody = try resolve(request.nodeAccountID).custody else { return .init(reset: false, refusal: .noSession) }
        guard request.clientID == custody.clientID.rawValue else { return .init(reset: false, refusal: .clientMismatch) }
        return .init(reset: try custody.bindClient())
    }

    private func prepare(_ request: CoreAPIV1.HostNodeSessionPrepare) throws -> CoreAPIV1.HostNodeSessionPrepareResult {
        let session = try resolve(request.nodeAccountID)
        guard let custody = session.custody else { return .init(refusal: .noSession) }
        guard case .readWrite = session.admission else { return .init(refusal: .notAdmitted) }
        if let holder = custody.store.leaseHolder(for: custody.reference), holder != .lane { return .init(refusal: .laneSuspended) }
        if try custody.isTerminal() { return .init(refusal: .terminal) }
        let method = request.method.rawValue
        guard let body = Data(base64Encoded: request.body), body.count <= NodeSessionLimits.maximumRequestBodyBytes,
              NodeSessionWire.parseWholeSecondTimestamp(request.issuedAt) != nil,
              request.path.hasPrefix("/"), request.path.utf8.count <= 4_096,
              request.path != "/v1/mutations" || (method == "POST" && Self.isCanonicalMutationRequest(body))
        else { return .init(refusal: .invalidRequest) }
        // A different request already pending must settle first (the store would refuse it). A GET has no
        // body to keep, so after a restart its held body is the empty one (`loadPending`).
        if let pending = try custody.pending(), pending.method != method || pending.path != request.path || pending.body != body {
            return .init(refusal: .pendingMismatch)
        }
        let prepared: (request: NodeSessionPreparedRequest, newlyReserved: Bool)
        do {
            prepared = try custody.prepare(method: method, path: request.path, body: body, issuedAt: request.issuedAt)
        } catch NodeSessionError.applicationResultUncertain {
            return .init(refusal: .pendingMismatch)
        }
        let reserved = prepared.request
        return .init(prepared: .init(
            signedRequest: reserved.signedHeader,
            signedRequestDigest: NodeSessionWire.encodeBase64URL(reserved.signedRequestDigest),
            reservation: .init(sequence: String(reserved.sequence), issuedAt: reserved.issuedAt, requestDigest: NodeSessionWire.encodeBase64URL(reserved.requestTranscriptDigest)),
            newlyReserved: prepared.newlyReserved))
    }

    private func settle(_ request: CoreAPIV1.HostNodeSessionSettle) throws -> CoreAPIV1.HostNodeSessionSettleResult {
        guard let custody = try resolve(request.nodeAccountID).custody else { return Self.settleRefused(.noSession) }
        if try custody.isTerminal() { return Self.settleRefused(.terminal) }
        let outcome = request.outcome
        if outcome.kind == .clearRetained {
            try custody.clearRetainedMutation()
            return .init(fastForwarded: false, terminal: false)
        }
        guard let reservation = request.reservation,
              let sequence = UInt64(reservation.sequence), sequence > 0, String(sequence) == reservation.sequence,
              let digest = try? NodeSessionWire.decodeBase64URL(reservation.requestDigest), digest.count == 32
        else { return Self.settleRefused(.invalidRequest) }
        guard let pending = try custody.pending(), pending.sequence == sequence, pending.requestTranscriptDigest == digest else {
            return Self.settleRefused(.reservationMismatch)
        }
        switch outcome.kind {
        case .commit:
            try custody.commit(sequence: sequence, retainMutation: outcome.retainMutation ?? false)
            return .init(fastForwarded: false, terminal: try custody.isTerminal())
        case .rollback:
            try custody.rollback(sequence: sequence, requestTranscriptDigest: digest)
            return .init(fastForwarded: false, terminal: false)
        case .fastForward:
            guard let text = outcome.nodeLastSequence, let nodeLast = UInt64(text), nodeLast > 0, String(nodeLast) == text else {
                return Self.settleRefused(.invalidRequest)
            }
            // One write: a failure keeps the reservation, so the settle can be asked again.
            let moved = try custody.rollbackAndFastForward(sequence: sequence, requestTranscriptDigest: digest, pastNodeSequence: nodeLast)
            return .init(fastForwarded: moved, terminal: false)
        case .uncertain:
            // Kept as it is for reconcile: the next prepare of the same request gets it back.
            return .init(fastForwarded: false, terminal: false)
        case .abandonLostBody:
            guard pending.body == nil, pending.method != "GET" else { return Self.settleRefused(.invalidRequest) }
            try custody.abandonLostBody(pending)
            // Abandoning the last sequence ends the stream as its commit does.
            return .init(fastForwarded: false, terminal: try custody.isTerminal())
        case .terminal:
            guard sequence == UInt64.max else { return Self.settleRefused(.invalidRequest) }
            try custody.commit(sequence: sequence, retainMutation: false)
            return .init(fastForwarded: false, terminal: true)
        case .clearRetained:
            return .init(fastForwarded: false, terminal: false)
        }
    }

    private func pending(_ request: CoreAPIV1.HostNodeSessionPending) throws -> CoreAPIV1.HostNodeSessionPendingResult {
        guard let custody = try resolve(request.nodeAccountID).custody else { return .init(refusal: .noSession) }
        if try custody.isTerminal() { return .init() }
        return .init(pending: try custody.pending().map(Self.held), retainedMutation: try custody.retainedMutation().map(Self.held))
    }

    private func signOperation(_ request: CoreAPIV1.HostNodeSessionSignOperation) throws -> CoreAPIV1.HostNodeSessionSignOperationResult {
        let session = try resolve(request.nodeAccountID)
        guard let custody = session.custody else { return .init(refusal: .noSession) }
        guard case .readWrite = session.admission else { return .init(refusal: .notAdmitted) }
        do {
            guard let operation = Data(base64Encoded: request.operation) else { return .init(refusal: .invalidRequest) }
            let variant = try NodeSyncCodec.decodeOperationVariant(operation)
            let logicalMailboxID = try NodeSyncCodec.decodeLogicalMailboxID(request.logicalMailboxID)
            let signed = try custody.signOperation(
                variant: variant, logicalMailboxID: logicalMailboxID, idempotencyKey: request.idempotencyKey,
                issuedAt: request.issuedAt, authorityEpoch: request.authorityEpoch, actor: try Self.operationActor(request.actor))
            return .init(signedOperation: signed.base64EncodedString())
        } catch is NodeSyncError {
            return .init(refusal: .invalidRequest)
        }
    }

    private func lease(_ request: CoreAPIV1.HostNodeSessionLease) throws -> CoreAPIV1.HostNodeSessionLeaseResult {
        guard let custody = try resolve(request.nodeAccountID).custody else { return .init(granted: false, refusal: .noSession) }
        let holder: SyncNodeCustodyLease.Holder
        switch request.holder {
        case .lane: holder = .lane
        case .join: holder = .join
        case .recovery: holder = .recovery
        case .unknown: return .init(granted: false, refusal: .invalidRequest)
        }
        // A lane lease ends with its writer core: make sure the family's stop hook is declared before granting one.
        if holder == .lane { CoreHostRequests.declare(Self.family) }
        switch custody.store.acquireLease(for: custody.reference, holder: holder) {
        case .granted(let lease): return .init(granted: true, leaseID: lease.id)
        case .held(let by): return .init(granted: false, heldBy: CoreAPIV1.NodeSessionLeaseHolder(rawValue: by.rawValue))
        }
    }

    /// Releases by the lease's ID alone: the session (or its record) may be gone by the time its holder
    /// lets go, and the lease must not outlive it.
    private func release(_ request: CoreAPIV1.HostNodeSessionRelease) throws -> CoreAPIV1.HostNodeSessionReleaseResult {
        .init(released: SyncNodeEndpointStore.releaseLease(id: request.leaseID))
    }

    // MARK: Helpers

    /// The sign request's actor as node-sync signs it (node-sync.operation.v2).
    private static func operationActor(_ actor: CoreAPIV1.NodeOperationActor) throws -> NodeSyncOperationActor {
        let origin: NodeSyncOperationActor.Origin
        switch actor.origin {
        case .human: origin = .human
        case .agent: origin = .agent
        case .rule: origin = .rule
        }
        return try NodeSyncOperationActor(origin: origin, runID: actor.runID, surface: actor.surface)
    }

    private static func settleRefused(_ refusal: CoreAPIV1.NodeSessionRefusal) -> CoreAPIV1.HostNodeSessionSettleResult {
        .init(fastForwarded: false, terminal: false, refusal: refusal)
    }

    private static func held(_ request: SyncNodePendingRequest) -> CoreAPIV1.NodeSessionHeldRequest {
        .init(
            sequence: String(request.sequence), issuedAt: request.issuedAt,
            requestDigest: NodeSessionWire.encodeBase64URL(request.requestTranscriptDigest),
            method: request.method.flatMap(CoreAPIV1.NodeSessionHeldRequestMethod.init(rawValue:)), path: request.method == nil ? nil : request.path,
            body: request.body?.base64EncodedString())
    }

    /// A `/v1/mutations` body the record can retain: a canonical node-sync.mutation-request.v1 around a
    /// canonical operation (`SyncNodeEndpointStore.reservePending` checks the same).
    private static func isCanonicalMutationRequest(_ body: Data) -> Bool {
        guard let request = try? NodeSyncCodec.decodeMutationRequest(body),
              (try? NodeSyncCodec.encodeMutationRequest(request)) == body,
              let operation = try? NodeSyncCodec.decodeOperation(request.canonicalOperation),
              (try? NodeSyncCodec.encodeOperation(operation)) == request.canonicalOperation
        else { return false }
        return true
    }
}
