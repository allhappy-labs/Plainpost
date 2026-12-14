import CryptoKit
import Foundation
import PlainpostAccountProtocol
import PlainpostNodeTransport
import Synchronization

/// The reference intentionally contains endpoint ciphertext only. Endpoint
/// plaintext is held just long enough to build a direct TLS request.
public struct SyncNodeEndpointReference: Codable, Equatable, Sendable {
    public let accountID: PlainpostAccountID
    public let nodeID: AccountDeviceID
    public let trustEpoch: AccountTrustEpoch
    public let endpointCiphertext: Data

    public init(accountID: PlainpostAccountID, nodeID: AccountDeviceID, trustEpoch: AccountTrustEpoch, endpointCiphertext: Data) throws {
        guard (29...16_384).contains(endpointCiphertext.count) else { throw AccountRuntimeError.corruptSecret }
        self.accountID = accountID; self.nodeID = nodeID; self.trustEpoch = trustEpoch; self.endpointCiphertext = endpointCiphertext
    }
}

/// The durable state of a Node-account device's session: no Central documents
/// (the Node's record in the verified trust chain is the binding), only the
/// request stream's next sequence.
public struct SyncNodeStoredSession: Codable, Equatable, Sendable {
    /// How this device came to hold the session: it joined a Node account. Records of a
    /// Central-activated session (no origin) no longer decode: they fail closed.
    public enum Origin: String, Codable, Equatable, Sendable { case joined }

    public let nextSequence: UInt64
    public let origin: Origin

    private init(nextSequence: UInt64) throws {
        guard nextSequence > 0 else { throw AccountRuntimeError.corruptSecret }
        self.nextSequence = nextSequence
        origin = .joined
    }

    /// A new session: its own request stream from sequence 1.
    public static func joined() throws -> SyncNodeStoredSession {
        try SyncNodeStoredSession(nextSequence: 1)
    }

    /// The same session with another next sequence.
    public func withNextSequence(_ nextSequence: UInt64) throws -> SyncNodeStoredSession {
        try SyncNodeStoredSession(nextSequence: nextSequence)
    }

    /// The six document fields stay in the record, always empty, so a stored
    /// record keeps its bytes.
    private enum CodingKeys: String, CodingKey { case resultWire, refreshWire, leaseWire, trustCommitWire, admissionEvidenceWire, cleanupCapabilityWire, nextSequence, origin }
    private static let documentKeys: [CodingKeys] = [.resultWire, .refreshWire, .leaseWire, .trustCommitWire, .admissionEvidenceWire, .cleanupCapabilityWire]

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        guard try container.decodeIfPresent(Origin.self, forKey: .origin) == .joined,
              try Self.documentKeys.allSatisfy({ try container.decode(Data.self, forKey: $0).isEmpty })
        else { throw AccountRuntimeError.corruptSecret }
        try self.init(nextSequence: container.decode(UInt64.self, forKey: .nextSequence))
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        for key in Self.documentKeys { try container.encode(Data(), forKey: key) }
        try container.encode(nextSequence, forKey: .nextSequence)
        try container.encode(origin, forKey: .origin)
    }
}

/// The durable reservation for an ambiguous Node request. Only public request
/// metadata is durable. Request bodies are deliberately process-local: a
/// restart must fail closed for a generic request rather than persist provider
/// credentials, OAuth codes, PKCE verifiers, or arbitrary mail content.
/// The one exception is a mail-delta read (`keepsBodyAcrossRestart`).
public struct SyncNodePendingRequest: Codable, Equatable, Sendable {
    public let sequence: UInt64
    /// Canonical public request metadata needed to reconstruct the exact
    /// signed transcript after an ambiguous delivery or process restart.
    public let issuedAt: String
    public let requestTranscriptDigest: Data
    public let method: String?
    public let path: String?
    public let body: Data?

    public init(sequence: UInt64, issuedAt: String, requestTranscriptDigest: Data, method: String? = nil, path: String? = nil, body: Data? = nil) throws {
        guard sequence > 0,
              NodeSessionWire.parseWholeSecondTimestamp(issuedAt) != nil,
              requestTranscriptDigest.count == 32,
              ((method == nil && path == nil) ||
                  ((method.map { !$0.isEmpty && $0.utf8.count <= 16 } ?? false) &&
                   (path.map { !$0.isEmpty && $0.utf8.count <= 4_096 } ?? false))),
              (body.map { $0.count <= NodeSessionLimits.maximumRequestBodyBytes } ?? true)
        else { throw AccountRuntimeError.corruptSecret }
        self.sequence = sequence; self.issuedAt = issuedAt; self.requestTranscriptDigest = requestTranscriptDigest
        self.method = method; self.path = path; self.body = body
    }

    private enum CodingKeys: String, CodingKey { case sequence, issuedAt, requestTranscriptDigest, method, path, replayBody }

    /// The one generic body kept across a restart: a mail-delta read
    /// (`POST /v1/mail/deltas`), which holds only a cursor, a page size and a
    /// wait. The mirror's long-poll of it is in flight almost all the time and
    /// is cancelled after dispatch whenever it gives way to another request, so
    /// a restart routinely finds it pending; without its exact bytes the replay
    /// can't be rebuilt and every later request fails closed. Any other body,
    /// which may carry credentials or mail, stays process-local.
    static func keepsBodyAcrossRestart(method: String?, path: String?, body: Data?) -> Bool {
        guard method == "POST", path == "/v1/mail/deltas", let body else { return false }
        return (try? NodeSyncMailModeCodec.decodeMailDeltaRequest(body)) != nil
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        let method = try container.decodeIfPresent(String.self, forKey: .method)
        let path = try container.decodeIfPresent(String.self, forKey: .path)
        let replayBody = try container.decodeIfPresent(Data.self, forKey: .replayBody)
        if let replayBody, !Self.keepsBodyAcrossRestart(method: method, path: path, body: replayBody) {
            throw AccountRuntimeError.corruptSecret
        }
        try self.init(
            sequence: container.decode(UInt64.self, forKey: .sequence),
            issuedAt: container.decode(String.self, forKey: .issuedAt),
            requestTranscriptDigest: container.decode(Data.self, forKey: .requestTranscriptDigest),
            method: method,
            path: path,
            body: replayBody
        )
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.container(keyedBy: CodingKeys.self)
        try container.encode(sequence, forKey: .sequence)
        try container.encode(issuedAt, forKey: .issuedAt)
        try container.encode(requestTranscriptDigest, forKey: .requestTranscriptDigest)
        try container.encodeIfPresent(method, forKey: .method)
        try container.encodeIfPresent(path, forKey: .path)
        // Never encode any other body. Its in-memory value exists only to finish
        // an already-running request and is intentionally lost on restart.
        if Self.keepsBodyAcrossRestart(method: method, path: path, body: body) {
            try container.encode(body, forKey: .replayBody)
        }
    }

    fileprivate func withBody(_ body: Data?) throws -> SyncNodePendingRequest {
        try SyncNodePendingRequest(sequence: sequence, issuedAt: issuedAt, requestTranscriptDigest: requestTranscriptDigest, method: method, path: path, body: body)
    }
}

/// The sole durable replay payload: a canonical Node mutation. It contains no
/// provider configuration, endpoint, credential, or generic HTTP body.
private struct SyncNodeRetainedMutation: Codable, Equatable {
    let sequence: UInt64
    let issuedAt: String
    let requestTranscriptDigest: Data
    let canonicalOperation: Data

    init(sequence: UInt64, issuedAt: String, requestTranscriptDigest: Data, canonicalOperation: Data) throws {
        guard sequence > 0, NodeSessionWire.parseWholeSecondTimestamp(issuedAt) != nil,
              requestTranscriptDigest.count == 32,
              (1...NodeSessionLimits.maximumRequestBodyBytes).contains(canonicalOperation.count)
        else { throw AccountRuntimeError.corruptSecret }
        self.sequence = sequence; self.issuedAt = issuedAt
        self.requestTranscriptDigest = requestTranscriptDigest
        self.canonicalOperation = canonicalOperation
    }
}

private struct SyncNodeEndpointState: Codable, Equatable {
    let version: Int
    let reference: SyncNodeEndpointReference
    let session: SyncNodeStoredSession
    let pending: SyncNodePendingRequest?
    let retainedMutation: SyncNodeRetainedMutation?
    /// The account device whose Node request stream `session.nextSequence`
    /// counts. The Node keeps one stream per device ID, so the count is only
    /// meaningful for this ID.
    var clientID: AccountDeviceID?
}

/// ThisDeviceOnly Keychain owner for a Node session's endpoint ciphertext and
/// request stream. Consumption uses the Keychain CAS primitive, so two
/// processes cannot reuse or reorder a client sequence.
public final class SyncNodeEndpointStore: @unchecked Sendable {
    private let secretStore: any AccountSecretStoring
    private let service: String
    /// The Keychain access group every record of this store uses; nil uses
    /// the platform default group (macOS).
    public let accessGroup: String?
    private let transientLock = NSLock()
    private var transientBodies: [String: Data] = [:]

    /// iOS passes `PlainpostIOSAppKeychain.accessGroup`: the Notification
    /// Service extension never needs the Node credential.
    public init(secretStore: any AccountSecretStoring = KeychainAccountSecretStore(), service: String = "com.marynavdovenko.Plainpost.SyncNode", accessGroup: String? = nil) throws {
        guard !service.isEmpty, service.utf8.count <= 128,
              accessGroup.map({ !$0.isEmpty }) ?? true
        else { throw AccountRuntimeError.corruptSecret }
        self.secretStore = secretStore
        self.service = service; self.accessGroup = accessGroup
    }

    /// `clientID` is the device whose request stream the session counts. A
    /// record that already exists keeps the device it was bound to.
    public func save(reference: SyncNodeEndpointReference, session: SyncNodeStoredSession, clientID: AccountDeviceID) throws {
        let key = key(for: reference)
        for _ in 0..<16 {
            let record = try secretStore.load(key)
            if let record {
                guard record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
                let previous = try decodeStored(record.value)
                guard previous.reference == reference else { throw AccountRuntimeError.corruptSecret }
                // A repeated save may only advance the sequence.
                let next = max(session.nextSequence, previous.session.nextSequence)
                let merged = try session.withNextSequence(next)
                let replacement: Data
                if previous.terminal { replacement = try encode(TerminalState(reference: reference, session: merged)) }
                else { replacement = try encode(SyncNodeEndpointState(version: 4, reference: reference, session: merged, pending: previous.pending, retainedMutation: previous.retainedMutation, clientID: previous.clientID ?? clientID)) }
                if try secretStore.compareAndSwap(expected: record.value, replacement: replacement, key: key, attributes: .deviceOnly) { return }
            } else {
                let replacement = try encode(SyncNodeEndpointState(version: 4, reference: reference, session: session, pending: nil, retainedMutation: nil, clientID: clientID))
                if try secretStore.compareAndSwap(expected: nil, replacement: replacement, key: key, attributes: .deviceOnly) { return }
            }
        }
        throw AccountRuntimeError.secretUnavailable
    }

    public func load(for reference: SyncNodeEndpointReference) throws -> SyncNodeStoredSession {
        let record = try secretStore.load(key(for: reference))
        guard let record, record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
        let state = try decode(record.value)
        guard state.reference == reference else { throw AccountRuntimeError.corruptSecret }
        return state.session
    }

    /// Returns the exact unsigned request reserved by an ambiguous dispatch,
    /// when one is present. Generic body data is available only to the live
    /// process which reserved it; the dedicated canonical mutation slot is
    /// also available after restart.
    public func loadPending(for reference: SyncNodeEndpointReference) throws -> SyncNodePendingRequest? {
        let record = try secretStore.load(key(for: reference))
        guard let record, record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
        let state = try decode(record.value)
        guard state.reference == reference else { throw AccountRuntimeError.corruptSecret }
        guard let pending = state.pending else { return nil }
        return try pending.withBody(heldBody(of: pending, in: state, for: reference))
    }

    /// The body of the pending request as far as this process can know it: its process-local copy, the
    /// record's kept delta body, the retained mutation reserved with it, or, for a GET (which has none),
    /// the empty body; nil for a generic body lost with the process that sent it.
    private func heldBody(of pending: SyncNodePendingRequest, in state: SyncNodeEndpointState, for reference: SyncNodeEndpointReference) -> Data? {
        if let body = transientBody(for: reference, sequence: pending.sequence) ?? pending.body { return body }
        if pending.path == "/v1/mutations", let retained = state.retainedMutation, retained.sequence == pending.sequence {
            return retained.canonicalOperation
        }
        return pending.method == "GET" ? Data() : nil
    }

    /// Returns the exact canonical mutation retained after a committed
    /// response reported `pending` or its response was ambiguous. It remains
    /// device-only so recovery can reuse the original idempotency bytes.
    public func loadRetainedMutation(for reference: SyncNodeEndpointReference) throws -> SyncNodePendingRequest? {
        let record = try secretStore.load(key(for: reference))
        guard let record, record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
        let state = try decode(record.value)
        guard state.reference == reference else { throw AccountRuntimeError.corruptSecret }
        guard let retained = state.retainedMutation else { return nil }
        return try SyncNodePendingRequest(sequence: retained.sequence, issuedAt: retained.issuedAt, requestTranscriptDigest: retained.requestTranscriptDigest, method: "POST", path: "/v1/mutations", body: retained.canonicalOperation)
    }

    /// Restores the opaque reference for the membership's Node ID and epoch.
    /// The endpoint ciphertext itself stays device-only.
    public func loadReference(accountID: PlainpostAccountID, nodeID: AccountDeviceID, trustEpoch: AccountTrustEpoch) throws -> (reference: SyncNodeEndpointReference, session: SyncNodeStoredSession) {
        let key = key(accountID: accountID, nodeID: nodeID, trustEpoch: trustEpoch)
        guard let record = try secretStore.load(key), record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
        let state = try decode(record.value)
        guard state.reference.accountID == accountID, state.reference.nodeID == nodeID, state.reference.trustEpoch == trustEpoch else { throw AccountRuntimeError.corruptSecret }
        return (state.reference, state.session)
    }

    /// Stores the already-authenticated endpoint in a separate ThisDeviceOnly
    /// record. The endpoint is encrypted with the device agreement key, so a
    /// restart reads it from this device alone and Keychain never holds
    /// endpoint plaintext.
    public func saveEndpoint(_ endpoint: URL, for reference: SyncNodeEndpointReference, identity: AccountDeviceIdentity) throws {
        let canonical = try NodeEndpointURL(endpoint.absoluteString).url
        let aad = endpointAAD(reference)
        let key = try endpointKey(reference: reference, identity: identity)
        let sealed: Data
        do {
            guard let combined = try AES.GCM.seal(Data(canonical.absoluteString.utf8), using: key, authenticating: aad).combined else { throw AccountRuntimeError.cryptographicFailure }
            sealed = combined
        } catch let error as AccountRuntimeError { throw error }
        catch { throw AccountRuntimeError.cryptographicFailure }

        let secretKey = endpointKey(for: reference)
        for _ in 0..<16 {
            if let record = try secretStore.load(secretKey) {
                guard record.attributes == .deviceOnly, record.value == sealed else {
                    guard try loadEndpoint(for: reference, identity: identity) == canonical else { throw AccountRuntimeError.corruptSecret }
                    return
                }
                return
            }
            if try secretStore.compareAndSwap(expected: nil, replacement: sealed, key: secretKey, attributes: .deviceOnly) { return }
        }
        throw AccountRuntimeError.secretUnavailable
    }

    /// Loads only the endpoint sealed by `saveEndpoint`, with no Node or
    /// network request, so offline reads work.
    public func loadEndpoint(for reference: SyncNodeEndpointReference, identity: AccountDeviceIdentity) throws -> URL {
        let key = endpointKey(for: reference)
        guard let record = try secretStore.load(key), record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
        do {
            let plaintext = try AES.GCM.open(AES.GCM.SealedBox(combined: record.value), using: try endpointKey(reference: reference, identity: identity), authenticating: endpointAAD(reference))
            guard let string = String(data: plaintext, encoding: .utf8) else { throw AccountRuntimeError.corruptSecret }
            return try NodeEndpointURL(string).url
        } catch let error as AccountRuntimeError { throw error }
        catch { throw AccountRuntimeError.corruptSecret }
    }

    /// Returns the sequence permanently consumed by this request. `UInt64.max`
    /// is usable once; no wrap or reset is possible inside a trust epoch.
    public func consumeNextSequence(for reference: SyncNodeEndpointReference) throws -> UInt64 {
        let key = key(for: reference)
        for _ in 0..<16 {
            guard let record = try secretStore.load(key), record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
            let state = try decode(record.value)
            guard state.reference == reference else { throw AccountRuntimeError.corruptSecret }
            guard state.pending == nil else { throw AccountRuntimeError.secretUnavailable }
            let sequence = state.session.nextSequence
            let replacementSession: SyncNodeStoredSession
            if sequence == UInt64.max {
                replacementSession = try state.session.withNextSequence(UInt64.max)
                // Store a terminal sentinel after returning max. The following
                // caller detects it through the explicit terminal bit below.
                let terminal = try encode(TerminalState(reference: reference, session: replacementSession))
                guard try secretStore.compareAndSwap(expected: record.value, replacement: terminal, key: key, attributes: .deviceOnly) else { continue }
                return sequence
            }
            replacementSession = try state.session.withNextSequence(sequence + 1)
            let replacement = try encode(SyncNodeEndpointState(version: 4, reference: reference, session: replacementSession, pending: nil, retainedMutation: state.retainedMutation, clientID: state.clientID))
            if try secretStore.compareAndSwap(expected: record.value, replacement: replacement, key: key, attributes: .deviceOnly) { return sequence }
        }
        throw AccountRuntimeError.secretUnavailable
    }

    /// Reserves only the public canonical timestamp and transcript digest.
    /// Full envelopes remain unsupported and fail closed during decode.
    public func reservePending(for reference: SyncNodeEndpointReference, sequence: UInt64, issuedAt: String, requestTranscriptDigest: Data, method: String? = nil, path: String? = nil, body: Data? = nil) throws -> (reservation: SyncNodePendingRequest, newlyReserved: Bool) {
		guard sequence > 0, NodeSessionWire.parseWholeSecondTimestamp(issuedAt) != nil, requestTranscriptDigest.count == 32 else { throw AccountRuntimeError.corruptSecret }
        // Only the canonical mutation envelope is eligible for the dedicated
        // durable replay slot. Generic request bodies remain process-local.
        if path == "/v1/mutations" {
            guard method == "POST", let body else { throw AccountRuntimeError.corruptSecret }
            _ = try validateCanonicalMutationPayload(body)
        }
        let key = key(for: reference)
        for _ in 0..<16 {
            guard let record = try secretStore.load(key), record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
            let state = try decode(record.value)
            guard state.reference == reference else { throw AccountRuntimeError.corruptSecret }
            if let pending = state.pending {
                let existingBody = heldBody(of: pending, in: state, for: reference)
                if let method, let path, let body,
                   let pendingMethod = pending.method, let pendingPath = pending.path,
                   (method != pendingMethod || path != pendingPath || body != existingBody) {
                    throw AccountRuntimeError.secretUnavailable
                }
                return (try pending.withBody(existingBody), false)
            }
            guard sequence == state.session.nextSequence else { throw AccountRuntimeError.secretUnavailable }
            let pending = try SyncNodePendingRequest(sequence: sequence, issuedAt: issuedAt, requestTranscriptDigest: requestTranscriptDigest, method: method, path: path, body: body)
            let durablePending = try pending.withBody(
                SyncNodePendingRequest.keepsBodyAcrossRestart(method: method, path: path, body: body) ? body : nil)
            let retainedMutation: SyncNodeRetainedMutation?
            if path == "/v1/mutations", let body {
                retainedMutation = try SyncNodeRetainedMutation(sequence: sequence, issuedAt: issuedAt, requestTranscriptDigest: requestTranscriptDigest, canonicalOperation: body)
            } else {
                retainedMutation = state.retainedMutation
            }
            let replacement = try encode(SyncNodeEndpointState(version: 4, reference: reference, session: state.session, pending: durablePending, retainedMutation: retainedMutation, clientID: state.clientID))
            if try secretStore.compareAndSwap(expected: record.value, replacement: replacement, key: key, attributes: .deviceOnly) {
                if let body { setTransientBody(body, for: reference, sequence: sequence) }
                return (pending, true)
            }
        }
        throw AccountRuntimeError.secretUnavailable
    }

    /// `clientID` is the device that sent the accepted request: an accepted
    /// sequence proves the stream belongs to it, so an unbound record is bound.
    public func commitPending(for reference: SyncNodeEndpointReference, sequence: UInt64, retainMutation: Bool = true, clientID: AccountDeviceID? = nil) throws {
        let key = key(for: reference)
        for _ in 0..<16 {
            guard let record = try secretStore.load(key), record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
            let state = try decode(record.value)
            guard state.reference == reference, let pending = state.pending, pending.sequence == sequence else { throw AccountRuntimeError.corruptSecret }
            let session = try advanced(state.session, after: sequence)
            let replacement: Data
            if sequence == UInt64.max { replacement = try encode(TerminalState(reference: reference, session: session)) }
            else {
                let retainedMutation: SyncNodeRetainedMutation?
                if retainMutation, pending.path == "/v1/mutations", let body = transientBody(for: reference, sequence: pending.sequence) {
                    retainedMutation = try SyncNodeRetainedMutation(sequence: pending.sequence, issuedAt: pending.issuedAt, requestTranscriptDigest: pending.requestTranscriptDigest, canonicalOperation: body)
                } else if retainMutation, pending.path == "/v1/mutations" { retainedMutation = state.retainedMutation }
                else if pending.path == "/v1/mutations" { retainedMutation = nil }
                else { retainedMutation = state.retainedMutation }
                replacement = try encode(SyncNodeEndpointState(version: 4, reference: reference, session: session, pending: nil, retainedMutation: retainedMutation, clientID: state.clientID ?? clientID))
            }
            if try secretStore.compareAndSwap(expected: record.value, replacement: replacement, key: key, attributes: .deviceOnly) {
                clearTransientBody(for: reference, sequence: pending.sequence)
                return
            }
        }
        throw AccountRuntimeError.secretUnavailable
    }

    /// Releases a request that the Node definitively rejected before sequence
    /// consumption. The digest fence prevents a concurrent/different caller
    /// from releasing a reservation it does not own.
    public func rollbackPending(for reference: SyncNodeEndpointReference, sequence: UInt64, requestTranscriptDigest: Data) throws {
        guard requestTranscriptDigest.count == 32 else { throw AccountRuntimeError.corruptSecret }
        let key = key(for: reference)
        for _ in 0..<16 {
            guard let record = try secretStore.load(key), record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
            let state = try decode(record.value)
            guard state.reference == reference,
                  let pending = state.pending,
                  pending.sequence == sequence,
                  pending.requestTranscriptDigest == requestTranscriptDigest
            else { throw AccountRuntimeError.corruptSecret }
            let retainedMutation = state.pending?.path == "/v1/mutations" ? nil : state.retainedMutation
            let replacement = try encode(SyncNodeEndpointState(version: 4, reference: reference, session: state.session, pending: nil, retainedMutation: retainedMutation, clientID: state.clientID))
            if try secretStore.compareAndSwap(expected: record.value, replacement: replacement, key: key, attributes: .deviceOnly) {
                clearTransientBody(for: reference, sequence: sequence)
                return
            }
        }
        throw AccountRuntimeError.secretUnavailable
    }

    /// Moves the next sequence past `nodeLastSequence`, the last sequence the
    /// Node reports accepting from this client, when the client fell behind
    /// its own stream (a restored record, a device ID that came back). It only
    /// ever moves forward and never while a request is pending, whose
    /// reservation must settle at its own sequence first. Returns whether the
    /// sequence moved.
    @discardableResult
    public func fastForward(for reference: SyncNodeEndpointReference, pastNodeSequence nodeLastSequence: UInt64) throws -> Bool {
        guard nodeLastSequence < UInt64.max else { return false }
        let key = key(for: reference)
        for _ in 0..<16 {
            guard let record = try secretStore.load(key), record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
            // A terminal record has used its last sequence; it never moves.
            guard let state = try? decode(record.value) else { _ = try decodeStored(record.value); return false }
            guard state.reference == reference else { throw AccountRuntimeError.corruptSecret }
            guard state.pending == nil, nodeLastSequence >= state.session.nextSequence else { return false }
            let session = try state.session.withNextSequence(nodeLastSequence + 1)
            let replacement = try encode(SyncNodeEndpointState(version: 4, reference: reference, session: session, pending: nil, retainedMutation: state.retainedMutation, clientID: state.clientID))
            if try secretStore.compareAndSwap(expected: record.value, replacement: replacement, key: key, attributes: .deviceOnly) { return true }
        }
        throw AccountRuntimeError.secretUnavailable
    }

    /// The Node refused the pending request without consuming it and named its last accepted sequence:
    /// one Keychain write releases the digest-fenced reservation (as `rollbackPending`) and moves the next
    /// sequence past `nodeLastSequence` when that is at or past the refused one (as `fastForward`). A
    /// failure changes nothing, so a retried settle finds the same reservation. Returns whether the
    /// sequence moved.
    @discardableResult
    public func rollbackAndFastForward(for reference: SyncNodeEndpointReference, sequence: UInt64, requestTranscriptDigest: Data, pastNodeSequence nodeLastSequence: UInt64) throws -> Bool {
        guard requestTranscriptDigest.count == 32 else { throw AccountRuntimeError.corruptSecret }
        let key = key(for: reference)
        for _ in 0..<16 {
            guard let record = try secretStore.load(key), record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
            let state = try decode(record.value)
            guard state.reference == reference,
                  let pending = state.pending,
                  pending.sequence == sequence,
                  pending.requestTranscriptDigest == requestTranscriptDigest
            else { throw AccountRuntimeError.corruptSecret }
            let retainedMutation = pending.path == "/v1/mutations" ? nil : state.retainedMutation
            let next = state.session.nextSequence
            let moves = nodeLastSequence >= sequence && nodeLastSequence < UInt64.max && nodeLastSequence + 1 > next
            let session = moves ? try state.session.withNextSequence(nodeLastSequence + 1) : state.session
            let replacement = try encode(SyncNodeEndpointState(version: 4, reference: reference, session: session, pending: nil, retainedMutation: retainedMutation, clientID: state.clientID))
            if try secretStore.compareAndSwap(expected: record.value, replacement: replacement, key: key, attributes: .deviceOnly) {
                clearTransientBody(for: reference, sequence: sequence)
                return moves
            }
        }
        throw AccountRuntimeError.secretUnavailable
    }

    /// Starts `clientID`'s own request stream when the record counts another
    /// device's: the same keys signed in again under a new device ID, and the
    /// Node expects that ID's first request to be sequence 1. A pending
    /// request or retained mutation was signed as the other ID and can only
    /// be settled by it, so it is dropped with the old count.
    /// Returns whether the stream restarted.
    @discardableResult
    public func bindClient(_ clientID: AccountDeviceID, for reference: SyncNodeEndpointReference) throws -> Bool {
        try restartStream(for: reference, clientID: clientID) { state in
            guard let owner = Self.streamOwner(state) else { return false }
            return owner != clientID
        }
    }

    /// The device whose request stream `state` counts.
    private static func streamOwner(_ state: SyncNodeEndpointState) -> AccountDeviceID? {
        state.clientID
    }

    private func restartStream(for reference: SyncNodeEndpointReference, clientID: AccountDeviceID, when shouldRestart: (SyncNodeEndpointState) -> Bool) throws -> Bool {
        let key = key(for: reference)
        for _ in 0..<16 {
            guard let record = try secretStore.load(key), record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
            // A terminal record has used its last sequence; it never restarts.
            guard let state = try? decode(record.value) else { _ = try decodeStored(record.value); return false }
            guard state.reference == reference else { throw AccountRuntimeError.corruptSecret }
            guard shouldRestart(state) else { return false }
            let session = try state.session.withNextSequence(1)
            let replacement = try encode(SyncNodeEndpointState(version: 4, reference: reference, session: session, pending: nil, retainedMutation: nil, clientID: clientID))
            if try secretStore.compareAndSwap(expected: record.value, replacement: replacement, key: key, attributes: .deviceOnly) {
                clearAllTransientBodies(for: reference)
                return true
            }
        }
        throw AccountRuntimeError.secretUnavailable
    }

    public func clearRetainedMutation(for reference: SyncNodeEndpointReference) throws {
        let key = key(for: reference)
        for _ in 0..<16 {
            guard let record = try secretStore.load(key), record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
            let state = try decode(record.value)
            guard state.reference == reference else { throw AccountRuntimeError.corruptSecret }
            guard state.retainedMutation != nil else { return }
            let replacement = try encode(SyncNodeEndpointState(version: 4, reference: reference, session: state.session, pending: state.pending, retainedMutation: nil, clientID: state.clientID))
            if try secretStore.compareAndSwap(expected: record.value, replacement: replacement, key: key, attributes: .deviceOnly) { return }
        }
        throw AccountRuntimeError.secretUnavailable
    }

    /// Whether the record used its last sequence (`UInt64.max`): it takes no request again.
    public func isTerminal(for reference: SyncNodeEndpointReference) throws -> Bool {
        guard let record = try secretStore.load(key(for: reference)), record.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
        let stored = try decodeStored(record.value)
        guard stored.reference == reference else { throw AccountRuntimeError.corruptSecret }
        return stored.terminal
    }

    // MARK: The custody lease (P6-a; phase 6 plan, decision 3)

    /// Takes the exclusive custody lease of the endpoint record of `accountID`, `nodeID` and `trustEpoch`
    /// (the record need not exist yet: a join takes it before it saves one). The core's Node lane is the
    /// sequence owner while it runs; join and recovery, which build their own `NodeSessionTransport` to
    /// create or replace the session, take the lease first, and while anyone but the lane holds it the
    /// lane's `NodeSessionPrepare` is refused `laneSuspended` (`CoreNodeSessionHost`), so the lane parks
    /// that Node until the release. The lease lives in this process (the one that runs the lane) and in
    /// memory only: a crash ends it with the process.
    public func acquireLease(accountID: PlainpostAccountID, nodeID: AccountDeviceID, trustEpoch: AccountTrustEpoch, holder: SyncNodeCustodyLease.Holder) -> SyncNodeCustodyLease.Attempt {
        let leaseKey = leaseKey(accountID: accountID, nodeID: nodeID, trustEpoch: trustEpoch)
        return Self.leases.withLock { leases in
            if let held = leases[leaseKey] { return .held(by: held.holder) }
            let lease = SyncNodeCustodyLease(id: UUID().uuidString, holder: holder)
            leases[leaseKey] = lease
            return .granted(lease)
        }
    }

    public func acquireLease(for reference: SyncNodeEndpointReference, holder: SyncNodeCustodyLease.Holder) -> SyncNodeCustodyLease.Attempt {
        acquireLease(accountID: reference.accountID, nodeID: reference.nodeID, trustEpoch: reference.trustEpoch, holder: holder)
    }

    /// Releases a lease by its ID; false when that lease isn't held (any more).
    @discardableResult
    public func releaseLease(id: String, accountID: PlainpostAccountID, nodeID: AccountDeviceID, trustEpoch: AccountTrustEpoch) -> Bool {
        let leaseKey = leaseKey(accountID: accountID, nodeID: nodeID, trustEpoch: trustEpoch)
        return Self.leases.withLock { leases in
            guard leases[leaseKey]?.id == id else { return false }
            leases.removeValue(forKey: leaseKey)
            return true
        }
    }

    /// Releases a lease by its ID alone (IDs are unique in the process), whatever record it covers: the
    /// release still works once the record or the session that named it is gone. False when no such
    /// lease is held.
    @discardableResult
    public static func releaseLease(id: String) -> Bool {
        leases.withLock { leases in
            guard let key = leases.first(where: { $0.value.id == id })?.key else { return false }
            leases.removeValue(forKey: key)
            return true
        }
    }

    /// Releases every lease `holder` holds in the process; how many. The core's Node lane holds its
    /// leases only while its core runs, so a closed or reset core's are released (`CoreNodeSessionHost`).
    @discardableResult
    public static func releaseLeases(heldBy holder: SyncNodeCustodyLease.Holder) -> Int {
        leases.withLock { leases in
            let held = leases.filter { $0.value.holder == holder }.map(\.key)
            for key in held { leases.removeValue(forKey: key) }
            return held.count
        }
    }

    /// Runs `body` holding the custody lease of `reference`'s record as `holder` (join or recovery, which
    /// build their own session), and releases it however `body` ends. Throws
    /// `SyncNodeCustodyLease.Held` without running `body` while someone else holds it.
    public func withLease<T>(_ reference: SyncNodeEndpointReference, holder: SyncNodeCustodyLease.Holder, body: () async throws -> T) async throws -> T {
        guard case .granted(let lease) = acquireLease(for: reference, holder: holder) else {
            throw SyncNodeCustodyLease.Held(holder: leaseHolder(for: reference))
        }
        defer { releaseLease(lease, for: reference) }
        return try await body()
    }

    @discardableResult
    public func releaseLease(_ lease: SyncNodeCustodyLease, for reference: SyncNodeEndpointReference) -> Bool {
        releaseLease(id: lease.id, accountID: reference.accountID, nodeID: reference.nodeID, trustEpoch: reference.trustEpoch)
    }

    /// Who holds the record's custody lease, if anyone.
    public func leaseHolder(for reference: SyncNodeEndpointReference) -> SyncNodeCustodyLease.Holder? {
        let leaseKey = leaseKey(accountID: reference.accountID, nodeID: reference.nodeID, trustEpoch: reference.trustEpoch)
        return Self.leases.withLock { $0[leaseKey]?.holder }
    }

    /// Process-wide: two store instances over the same Keychain service and group share a record, so
    /// they share its lease.
    private static let leases = Mutex<[String: SyncNodeCustodyLease]>([:])

    private func leaseKey(accountID: PlainpostAccountID, nodeID: AccountDeviceID, trustEpoch: AccountTrustEpoch) -> String {
        let record = key(accountID: accountID, nodeID: nodeID, trustEpoch: trustEpoch)
        return [record.service, record.accessGroup ?? "", record.account].joined(separator: "\u{0}")
    }

    public func remove(for reference: SyncNodeEndpointReference) throws {
        clearAllTransientBodies(for: reference)
        try secretStore.delete(key(for: reference))
        try secretStore.delete(endpointKey(for: reference))
    }

    private func transientKey(for reference: SyncNodeEndpointReference, sequence: UInt64) -> String {
        "\(reference.accountID.rawValue)/\(reference.nodeID.rawValue)/\(reference.trustEpoch.wireValue)/\(sequence)"
    }

    private func transientBody(for reference: SyncNodeEndpointReference, sequence: UInt64) -> Data? {
        transientLock.lock(); defer { transientLock.unlock() }
        return transientBodies[transientKey(for: reference, sequence: sequence)]
    }

    private func setTransientBody(_ body: Data, for reference: SyncNodeEndpointReference, sequence: UInt64) {
        transientLock.lock(); transientBodies[transientKey(for: reference, sequence: sequence)] = body; transientLock.unlock()
    }

    private func clearTransientBody(for reference: SyncNodeEndpointReference, sequence: UInt64) {
        transientLock.lock(); transientBodies.removeValue(forKey: transientKey(for: reference, sequence: sequence)); transientLock.unlock()
    }

    private func clearAllTransientBodies(for reference: SyncNodeEndpointReference) {
        transientLock.lock(); transientBodies = transientBodies.filter { !$0.key.hasPrefix("\(reference.accountID.rawValue)/\(reference.nodeID.rawValue)/\(reference.trustEpoch.wireValue)/") }; transientLock.unlock()
    }
    private func advanced(_ session: SyncNodeStoredSession, after sequence: UInt64) throws -> SyncNodeStoredSession {
        try session.withNextSequence(sequence == UInt64.max ? UInt64.max : sequence + 1)
    }
    private struct TerminalState: Codable {
        let version: Int
        let reference: SyncNodeEndpointReference
        let session: SyncNodeStoredSession
        init(reference: SyncNodeEndpointReference, session: SyncNodeStoredSession) { version = 3; self.reference = reference; self.session = session }
    }
    private func key(for reference: SyncNodeEndpointReference) -> AccountSecretKey { key(accountID: reference.accountID, nodeID: reference.nodeID, trustEpoch: reference.trustEpoch) }
    private func endpointKey(for reference: SyncNodeEndpointReference) -> AccountSecretKey { AccountSecretKey(service: service, account: "endpoint.v1.\(reference.accountID.rawValue).\(reference.nodeID.rawValue).\(reference.trustEpoch.wireValue)", accessGroup: accessGroup) }
    private func key(accountID: PlainpostAccountID, nodeID: AccountDeviceID, trustEpoch: AccountTrustEpoch) -> AccountSecretKey { AccountSecretKey(service: service, account: "v1.\(accountID.rawValue).\(nodeID.rawValue).\(trustEpoch.wireValue)", accessGroup: accessGroup) }
    private func endpointKey(reference: SyncNodeEndpointReference, identity: AccountDeviceIdentity) throws -> SymmetricKey {
        let shared = try identity.sharedSecret(with: identity.publicBundle.agreementKey)
        return shared.hkdfDerivedSymmetricKey(using: SHA256.self, salt: Data(SHA256.hash(data: endpointAAD(reference))), sharedInfo: Data("Plainpost.SyncNodeCachedEndpoint.v1".utf8), outputByteCount: 32)
    }
    private func endpointAAD(_ reference: SyncNodeEndpointReference) -> Data {
        Data("Plainpost.SyncNodeCachedEndpoint.v1\u{0}\(reference.accountID.rawValue)\u{0}\(reference.nodeID.rawValue)\u{0}\(reference.trustEpoch.wireValue)\u{0}\(reference.endpointCiphertext.base64EncodedString())".utf8)
    }
    private func encode<T: Encodable>(_ value: T) throws -> Data { let encoder = JSONEncoder(); encoder.outputFormatting = [.sortedKeys]; return try encoder.encode(value) }
    private func decode(_ wire: Data) throws -> SyncNodeEndpointState {
        guard let state = try? JSONDecoder().decode(SyncNodeEndpointState.self, from: wire),
              state.version == 4, (try? encode(state)) == wire
        else { throw AccountRuntimeError.corruptSecret }
        return state
    }
    private func validateCanonicalMutationPayload(_ body: Data) throws -> Data {
        do {
            let request = try NodeSyncCodec.decodeMutationRequest(body)
            guard try NodeSyncCodec.encodeMutationRequest(request) == body else { throw AccountRuntimeError.corruptSecret }
            let operation = try NodeSyncCodec.decodeOperation(request.canonicalOperation)
            guard try NodeSyncCodec.encodeOperation(operation) == request.canonicalOperation else { throw AccountRuntimeError.corruptSecret }
            return body
        } catch let error as AccountRuntimeError { throw error }
        catch { throw AccountRuntimeError.corruptSecret }
    }
    private func decodeStored(_ wire: Data) throws -> (reference: SyncNodeEndpointReference, session: SyncNodeStoredSession, pending: SyncNodePendingRequest?, retainedMutation: SyncNodeRetainedMutation?, clientID: AccountDeviceID?, terminal: Bool) {
        if let state = try? decode(wire) { return (state.reference, state.session, state.pending, state.retainedMutation, state.clientID, false) }
        guard let terminal = try? JSONDecoder().decode(TerminalState.self, from: wire), terminal.version == 3, (try? encode(terminal)) == wire else { throw AccountRuntimeError.corruptSecret }
        return (terminal.reference, terminal.session, nil, nil, nil, true)
    }
}

/// An exclusive custody lease of one endpoint record (`SyncNodeEndpointStore.acquireLease`).
public struct SyncNodeCustodyLease: Equatable, Sendable {
    /// Who holds it: the core's Node lane, or the join or recovery flow that builds its own session.
    public enum Holder: String, Equatable, Sendable { case lane, join, recovery }

    public enum Attempt: Equatable, Sendable {
        case granted(SyncNodeCustodyLease)
        case held(by: Holder)
    }

    /// `withLease` found the lease held (by `holder`, when it was still held a moment later).
    public struct Held: Error, Equatable, Sendable {
        public let holder: Holder?
    }

    public let id: String
    public let holder: Holder
}
