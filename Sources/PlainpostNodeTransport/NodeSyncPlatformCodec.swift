import Foundation
import PlainpostAccountProtocol
import PlainpostProtocolTypes

/// The Node's capability list (`GET /v1/capabilities`). Sorted, unique,
/// `name.vN` strings; anything else is rejected exactly as the Go codec does.
public struct NodeSyncCapabilities: Equatable, Sendable {
    public let features: [String]
    /// The version handshake's part (`NodeHandshake`): the Node's level and the lowest level it
    /// serves the client that asked. Nil from a Node that predates the handshake.
    public let `protocol`: NodeProtocol?

    /// `capabilities.protocol`: `minimum` is never above `level`.
    public struct NodeProtocol: Equatable, Sendable, Codable {
        public let level: Int
        public let minimum: Int
        public init(level: Int, minimum: Int) { self.level = level; self.minimum = minimum }
    }

    public init(features: [String], protocol nodeProtocol: NodeProtocol? = nil) throws {
        guard features.count <= NodeSyncV1PlatformSchema.capabilitiesFeaturesMaxItems,
              zip(features, features.dropFirst()).allSatisfy({ Data($0.utf8).lexicographicallyPrecedes(Data($1.utf8)) }),
              features.allSatisfy(NodeSyncPlatformCodec.validFeature) else { throw NodeSyncError.invalidValue }
        // A Node cannot ask for a client newer than itself.
        if let nodeProtocol {
            guard nodeProtocol.minimum >= NodeSyncV1PlatformSchema.protocolLevelMinimum,
                  nodeProtocol.level <= NodeSyncV1PlatformSchema.protocolLevelMaximum,
                  nodeProtocol.minimum <= nodeProtocol.level else { throw NodeSyncError.invalidValue }
        }
        self.features = features
        self.protocol = nodeProtocol
    }
}

public extension NodeSyncCapabilities {
    /// The Node holds `POST /v1/mail/deltas` while its page is empty, for up to the
    /// request's `waitMilliseconds` (C2). A feature name follows `name.vN`.
    static let mailDeltasWait = "mail_deltas_wait.v1"
    /// A user-record put or delete may carry `expectedRevision` and `scope`, and a changes request
    /// `scope`; an older Node refuses those members, so they go only to a Node that lists this.
    static let userRecordsCAS = "user_records_cas.v1"
}

protocol PlatformKindWire { var kind: String { get } }

/// Strict canonical codec for the node-sync-v1 platform families
/// (`Protocol/node-sync-v1/node-sync-platform.schema.json`). Decoding rejects
/// unknown, missing and non-canonical members by re-encoding and comparing bytes,
/// except the capability list, the search settings and the device activity, which set
/// aside members a newer Node adds.
public enum NodeSyncPlatformCodec {
    public static func decodeCapabilities(_ data: Data) throws -> NodeSyncCapabilities {
        // Read forward-compatibly: a newer Node may add members (`NodeSyncReaderDecoding`).
        let wire: CapabilitiesWire = try NodeSyncReaderDecoding.decode(
            data, knownNames: ["features", "kind", "protocol", "level", "minimum"],
            validText: { NodeSyncValidation.text($0, maximum: NodeSyncLimits.maximumRequestBodyBytes) },
            canonical: { try canonical($0) }
        )
        guard wire.kind == "node-sync.capabilities.v1" else { throw NodeSyncError.invalidValue }
        return try NodeSyncCapabilities(features: wire.features, protocol: wire.protocol)
    }

    public static func encodeCapabilities(_ value: NodeSyncCapabilities) throws -> Data {
        try canonical(CapabilitiesWire(features: value.features, kind: "node-sync.capabilities.v1", protocol: value.protocol))
    }

    static func validFeature(_ value: String) -> Bool {
        (NodeSyncV1PlatformSchema.featureMinLength...NodeSyncV1PlatformSchema.featureMaxUTF8Bytes).contains(value.utf8.count) && value.range(of: #"^[a-z][a-z0-9_]*\.v[0-9]+$"#, options: .regularExpression) != nil
    }

    static func decodeFamily<Value: Codable & PlatformKindWire>(_ data: Data, _ kind: String) throws -> Value {
        guard data.count <= NodeSyncLimits.maximumCanonicalFamilyBytes,
              String(data: data, encoding: .utf8) != nil,
              let value = try? JSONDecoder().decode(Value.self, from: data),
              value.kind == kind,
              try canonical(value) == data else { throw NodeSyncError.invalidValue }
        return value
    }

    static func canonical<Value: Encodable>(_ value: Value) throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        let text = String(decoding: try encoder.encode(value), as: UTF8.self)
            .replacingOccurrences(of: "\u{2028}", with: "\\u2028")
            .replacingOccurrences(of: "\u{2029}", with: "\\u2029")
        let result = Data(text.utf8)
        guard result.count <= NodeSyncLimits.maximumCanonicalFamilyBytes else { throw NodeSyncError.invalidValue }
        return result
    }
}

private struct CapabilitiesWire: Codable, PlatformKindWire {
    let features: [String]; let kind: String
    let `protocol`: NodeSyncCapabilities.NodeProtocol?
}

public struct NodeSyncUserRecord: Equatable, Sendable {
    public let kind: String
    public let recordID: String
    public let revision: UInt64
    public let payload: Data?
    public let deleted: Bool

    public init(kind: String, recordID: String, revision: UInt64, payload: Data?, deleted: Bool) throws {
        guard NodeSyncPlatformCodec.validRecordKind(kind), NodeSyncPlatformCodec.validRecordIdentifier(recordID), revision > 0, revision <= NodeSyncPlatformCodec.maximumRecordRevision,
              deleted == (payload == nil), (payload?.count ?? 0) <= NodeSyncPlatformCodec.maximumRecordPayloadBytes else { throw NodeSyncError.invalidValue }
        self.kind = kind; self.recordID = recordID; self.revision = revision; self.payload = payload; self.deleted = deleted
    }
}

public struct NodeSyncUserRecordChanges: Equatable, Sendable {
    public let records: [NodeSyncUserRecord]
    public let revision: UInt64
    public let more: Bool
    /// The Node's restore generation as it read the page (issue #84, `user_record_generation.v1`); nil from a
    /// Node that doesn't send it.
    public let generation: UInt64?
    public init(records: [NodeSyncUserRecord], revision: UInt64, more: Bool, generation: UInt64? = nil) { self.records = records; self.revision = revision; self.more = more; self.generation = generation }
}

/// A 409 answer to a write whose `expectedRevision` wasn't the record's: `current` is the
/// record as the Node holds it (a tombstone included), nil when it holds none.
public struct NodeSyncUserRecordConflict: Equatable, Sendable {
    public let current: NodeSyncUserRecord?
    public init(current: NodeSyncUserRecord?) { self.current = current }
}

public struct NodeSyncUserRecordResult: Equatable, Sendable {
    public let kind: String
    public let recordID: String
    public let revision: UInt64
    public let deleted: Bool
    public init(kind: String, recordID: String, revision: UInt64, deleted: Bool) { self.kind = kind; self.recordID = recordID; self.revision = revision; self.deleted = deleted }
}

public extension NodeSyncPlatformCodec {
    static let maximumRecordPayloadBytes = 64 << 10
    /// Revisions cross into Int64 in the runtime; the Node never issues one this large.
    static let maximumRecordRevision = UInt64(Int64.max)

    static func validRecordKind(_ value: String) -> Bool { validFeature(value) }

    static func validRecordIdentifier(_ value: String) -> Bool {
        value != "." && value != ".." && (NodeSyncV1PlatformSchema.recordIdentifierMinLength...NodeSyncV1PlatformSchema.recordIdentifierMaxUTF8Bytes).contains(value.utf8.count) && value.range(of: #"^[A-Za-z0-9._-]+$"#, options: .regularExpression) != nil
    }

    /// A record scope a request may name: nil (the member records, omitted), "member" or "tenant".
    static func validRecordScope(_ value: String?) -> Bool {
        value.map { NodeSyncV1PlatformSchema.recordScopeValues.contains($0) } ?? true
    }

    static func encodeUserRecordChangesRequest(since: UInt64, limit: Int, scope: String? = nil) throws -> Data {
        guard (NodeSyncV1PlatformSchema.userRecordChangesRequestLimitMinimum...NodeSyncV1PlatformSchema.userRecordChangesRequestLimitMaximum).contains(limit),
              validRecordScope(scope) else { throw NodeSyncError.invalidValue }
        return try canonical(UserRecordChangesRequestWire(kind: "node-sync.user-record-changes-request.v1", limit: limit, scope: scope, since: String(since)))
    }

    static func decodeUserRecordChangesRequest(_ data: Data) throws -> (since: UInt64, limit: Int, scope: String?) {
        let wire: UserRecordChangesRequestWire = try decodeFamily(data, "node-sync.user-record-changes-request.v1")
        guard let since = decimal(wire.since), (NodeSyncV1PlatformSchema.userRecordChangesRequestLimitMinimum...NodeSyncV1PlatformSchema.userRecordChangesRequestLimitMaximum).contains(wire.limit),
              validRecordScope(wire.scope) else { throw NodeSyncError.invalidValue }
        return (since, wire.limit, wire.scope)
    }

    static func decodeUserRecordChanges(_ data: Data) throws -> NodeSyncUserRecordChanges {
        let wire: UserRecordChangesResultWire = try decodeFamily(data, "node-sync.user-record-changes-result.v1")
        guard let revision = decimal(wire.revision), revision <= maximumRecordRevision, wire.records.count <= NodeSyncV1PlatformSchema.userRecordChangesResultRecordsMaxItems else { throw NodeSyncError.invalidValue }
        let records = try wire.records.map(userRecord(from:))
        var generation: UInt64?
        if let text = wire.generation {
            guard let parsed = decimal(text) else { throw NodeSyncError.invalidValue }
            generation = parsed
        }
        return NodeSyncUserRecordChanges(records: records, revision: revision, more: wire.more, generation: generation)
    }

    static func encodeUserRecordChanges(_ value: NodeSyncUserRecordChanges) throws -> Data {
        try canonical(UserRecordChangesResultWire(generation: value.generation.map(String.init), kind: "node-sync.user-record-changes-result.v1", more: value.more, records: value.records.map(userRecordWire), revision: String(value.revision)))
    }

    /// `expectedRevision` (nil: last arrival wins) is the record's revision the writer last saw, 0 for none;
    /// `scope` nil is the member records. Both are omitted when nil, so the defaults write today's bytes.
    static func encodeUserRecordPutRequest(operationID: String, payload: Data, expectedRevision: UInt64? = nil, scope: String? = nil) throws -> Data {
        guard validRecordIdentifier(operationID), (2...maximumRecordPayloadBytes).contains(payload.count), validRecordScope(scope),
              (expectedRevision ?? 0) <= maximumRecordRevision else { throw NodeSyncError.invalidValue }
        return try canonical(UserRecordPutRequestWire(expectedRevision: expectedRevision.map { String($0) }, kind: "node-sync.user-record-put-request.v1",
                                                      operationID: operationID, payload: NodeSyncCodec.encodeBase64URLForPlatform(payload), scope: scope))
    }

    static func decodeUserRecordPutRequest(_ data: Data) throws -> (operationID: String, payload: Data, expectedRevision: UInt64?, scope: String?) {
        let wire: UserRecordPutRequestWire = try decodeFamily(data, "node-sync.user-record-put-request.v1")
        guard validRecordIdentifier(wire.operationID), let payload = NodeSyncCodec.decodeBase64URLForPlatform(wire.payload),
              (2...maximumRecordPayloadBytes).contains(payload.count), validRecordScope(wire.scope) else { throw NodeSyncError.invalidValue }
        let expected = try expectedRevision(wire.expectedRevision)
        return (wire.operationID, payload, expected, wire.scope)
    }

    static func encodeUserRecordDeleteRequest(operationID: String, expectedRevision: UInt64? = nil, scope: String? = nil) throws -> Data {
        guard validRecordIdentifier(operationID), validRecordScope(scope), (expectedRevision ?? 0) <= maximumRecordRevision else { throw NodeSyncError.invalidValue }
        return try canonical(UserRecordDeleteRequestWire(expectedRevision: expectedRevision.map { String($0) }, kind: "node-sync.user-record-delete-request.v1",
                                                         operationID: operationID, scope: scope))
    }

    static func decodeUserRecordDeleteRequest(_ data: Data) throws -> (operationID: String, expectedRevision: UInt64?, scope: String?) {
        let wire: UserRecordDeleteRequestWire = try decodeFamily(data, "node-sync.user-record-delete-request.v1")
        guard validRecordIdentifier(wire.operationID), validRecordScope(wire.scope) else { throw NodeSyncError.invalidValue }
        let expected = try expectedRevision(wire.expectedRevision)
        return (wire.operationID, expected, wire.scope)
    }

    static func decodeUserRecordConflict(_ data: Data) throws -> NodeSyncUserRecordConflict {
        let wire: UserRecordConflictWire = try decodeFamily(data, "node-sync.user-record-conflict.v1")
        let current = try wire.userRecord.map(userRecord(from:))
        return NodeSyncUserRecordConflict(current: current)
    }

    static func encodeUserRecordConflict(_ value: NodeSyncUserRecordConflict) throws -> Data {
        try canonical(UserRecordConflictWire(kind: "node-sync.user-record-conflict.v1", userRecord: value.current.map(userRecordWire)))
    }

    static func decodeUserRecordResult(_ data: Data) throws -> NodeSyncUserRecordResult {
        let wire: UserRecordResultWire = try decodeFamily(data, "node-sync.user-record-result.v1")
        guard let revision = decimal(wire.revision), revision > 0, revision <= maximumRecordRevision, validRecordKind(wire.recordKind), validRecordIdentifier(wire.recordID) else { throw NodeSyncError.invalidValue }
        return NodeSyncUserRecordResult(kind: wire.recordKind, recordID: wire.recordID, revision: revision, deleted: wire.deleted)
    }

    static func encodeUserRecordResult(_ value: NodeSyncUserRecordResult) throws -> Data {
        try canonical(UserRecordResultWire(deleted: value.deleted, kind: "node-sync.user-record-result.v1", recordID: value.recordID, recordKind: value.kind, revision: String(value.revision)))
    }

    private static func decimal(_ value: String) -> UInt64? {
        guard let parsed = UInt64(value), String(parsed) == value else { return nil }
        return parsed
    }

    /// An optional `expectedRevision`: absent is nil; present, a canonical decimal up to `maximumRecordRevision`.
    private static func expectedRevision(_ value: String?) throws -> UInt64? {
        guard let value else { return nil }
        guard let parsed = decimal(value), parsed <= maximumRecordRevision else { throw NodeSyncError.invalidValue }
        return parsed
    }

    private static func userRecord(from item: UserRecordWire) throws -> NodeSyncUserRecord {
        guard let revision = decimal(item.revision) else { throw NodeSyncError.invalidValue }
        let payload = try item.payload.map { encoded -> Data in
            guard let data = NodeSyncCodec.decodeBase64URLForPlatform(encoded) else { throw NodeSyncError.invalidValue }
            return data
        }
        return try NodeSyncUserRecord(kind: item.recordKind, recordID: item.recordID, revision: revision, payload: payload, deleted: item.deleted)
    }

    private static func userRecordWire(_ record: NodeSyncUserRecord) -> UserRecordWire {
        UserRecordWire(deleted: record.deleted, payload: record.payload.map(NodeSyncCodec.encodeBase64URLForPlatform), recordID: record.recordID, recordKind: record.kind, revision: String(record.revision))
    }
}

private struct UserRecordChangesRequestWire: Codable, PlatformKindWire { let kind: String; let limit: Int; let scope: String?; let since: String }
private struct UserRecordWire: Codable { let deleted: Bool; let payload: String?; let recordID: String; let recordKind: String; let revision: String }
private struct UserRecordChangesResultWire: Codable, PlatformKindWire { let generation: String?; let kind: String; let more: Bool; let records: [UserRecordWire]; let revision: String }
private struct UserRecordPutRequestWire: Codable, PlatformKindWire { let expectedRevision: String?; let kind: String; let operationID: String; let payload: String; let scope: String? }
private struct UserRecordDeleteRequestWire: Codable, PlatformKindWire { let expectedRevision: String?; let kind: String; let operationID: String; let scope: String? }
private struct UserRecordConflictWire: Codable, PlatformKindWire { let kind: String; let userRecord: UserRecordWire? }
private struct UserRecordResultWire: Codable, PlatformKindWire { let deleted: Bool; let kind: String; let recordID: String; let recordKind: String; let revision: String }

public struct NodeSyncScheduledJob: Equatable, Sendable {
    public let jobID: String
    public let jobKind: String
    public let dueAt: String
    /// The job's payload; nil when the Node listed a bulk_mail job's summary instead (#46, `bulk_mail_listing_summary.v1`).
    public let payload: Data?
    /// The payload's size: its length, or a summary's `payloadBytes`.
    public let payloadBytes: Int
    /// A bulk_mail summary's SHA-256 of the payload; nil when the payload is listed.
    public let payloadDigest: Data?
    public let state: String
    public let lateBySeconds: UInt64?
    public let lastError: String?
    public init(jobID: String, jobKind: String, dueAt: String, payload: Data, state: String, lateBySeconds: UInt64?, lastError: String?) {
        self.jobID = jobID; self.jobKind = jobKind; self.dueAt = dueAt; self.payload = payload; self.payloadBytes = payload.count; self.payloadDigest = nil
        self.state = state; self.lateBySeconds = lateBySeconds; self.lastError = lastError
    }
    /// A bulk_mail job listed as its payload's size and SHA-256 (`node-sync-platform.schema.json` scheduledJob).
    public init(jobID: String, jobKind: String, dueAt: String, payloadBytes: Int, payloadDigest: Data, state: String, lateBySeconds: UInt64?, lastError: String?) throws {
        guard jobKind == NodeSyncScheduledJob.bulkMailJobKind, payloadDigest.count == 32,
              (NodeSyncV1PlatformSchema.scheduledJobPayloadBytesMinimum...NodeSyncV1PlatformSchema.scheduledJobPayloadBytesMaximum).contains(payloadBytes)
        else { throw NodeSyncError.invalidValue }
        self.jobID = jobID; self.jobKind = jobKind; self.dueAt = dueAt; self.payload = nil; self.payloadBytes = payloadBytes; self.payloadDigest = payloadDigest
        self.state = state; self.lateBySeconds = lateBySeconds; self.lastError = lastError
    }
    /// The only job kind the Node lists as a summary.
    public static let bulkMailJobKind = "bulk_mail"
}

/// The app's request that the service sign and submit one scheduled-job operation
/// (`POST /v1/app/scheduled-jobs/operations`, answered by the broker, never sent to the Node).
public struct NodeAppScheduledJobOperationRequest: Equatable, Sendable {
    public let idempotencyKey: String
    public let logicalMailboxID: LogicalMailboxID
    public let variant: NodeSyncOperationVariant

    public init(idempotencyKey: String, logicalMailboxID: LogicalMailboxID, variant: NodeSyncOperationVariant) throws {
        guard variant.isScheduledJobOperation, NodeSyncPlatformCodec.validRecordIdentifier(idempotencyKey) else { throw NodeSyncError.invalidValue }
        self.idempotencyKey = idempotencyKey; self.logicalMailboxID = logicalMailboxID; self.variant = variant
    }
}

public extension NodeSyncPlatformCodec {
    static let appScheduledJobOperationPath = "/v1/app/scheduled-jobs/operations"

    static func encodeScheduledJobsReadRequest(jobKind: String, logicalMailboxID: LogicalMailboxID) throws -> Data {
        try canonical(ScheduledJobsReadRequestWire(jobKind: jobKind, kind: "node-sync.scheduled-jobs-read-request.v1", logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(logicalMailboxID)))
    }

    static func decodeScheduledJobsReadRequest(_ data: Data) throws -> (jobKind: String, logicalMailboxID: LogicalMailboxID) {
        let wire: ScheduledJobsReadRequestWire = try decodeFamily(data, "node-sync.scheduled-jobs-read-request.v1")
        guard wire.jobKind.range(of: #"^[a-z][a-z0-9_]{0,63}$"#, options: .regularExpression) != nil else { throw NodeSyncError.invalidValue }
        return (wire.jobKind, try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID))
    }

    static func decodeScheduledJobs(_ data: Data) throws -> [NodeSyncScheduledJob] {
        let wire: ScheduledJobsResultWire = try decodeFamily(data, "node-sync.scheduled-jobs-result.v1")
        let states: Set<String> = ["scheduled", "running", "done", "failed", "cancelled"]
        guard wire.jobs.count <= NodeSyncV1PlatformSchema.scheduledJobsResultJobsMaxItems else { throw NodeSyncError.invalidValue }
        return try wire.jobs.map { item in
            guard states.contains(item.state), validRecordIdentifier(item.jobID),
                  item.jobKind.range(of: #"^[a-z][a-z0-9_]{0,63}$"#, options: .regularExpression) != nil else { throw NodeSyncError.invalidValue }
            if let lastError = item.lastError, lastError.isEmpty || lastError.utf8.count > NodeSyncV1PlatformSchema.scheduledJobLastErrorMaxUTF8Bytes { throw NodeSyncError.invalidValue }
            let late = try item.lateBySeconds.map { value -> UInt64 in
                guard let parsed = UInt64(value), String(parsed) == value else { throw NodeSyncError.invalidValue }
                return parsed
            }
            // Exactly one of the payload and a bulk_mail job's summary (payloadBytes with payloadDigest), as the schema and
            // the core's wire.DecodeScheduledJobs hold it.
            switch (item.payload, item.payloadBytes, item.payloadDigest) {
            case let (encoded?, nil, nil):
                guard let payload = NodeSyncCodec.decodeBase64URLForPlatform(encoded) else { throw NodeSyncError.invalidValue }
                return NodeSyncScheduledJob(jobID: item.jobID, jobKind: item.jobKind, dueAt: item.dueAt, payload: payload, state: item.state, lateBySeconds: late, lastError: item.lastError)
            case let (nil, size?, encoded?):
                guard let digest = NodeSyncCodec.decodeBase64URLForPlatform(encoded) else { throw NodeSyncError.invalidValue }
                return try NodeSyncScheduledJob(jobID: item.jobID, jobKind: item.jobKind, dueAt: item.dueAt, payloadBytes: size, payloadDigest: digest,
                                                state: item.state, lateBySeconds: late, lastError: item.lastError)
            default:
                throw NodeSyncError.invalidValue
            }
        }
    }

    static func encodeScheduledJobs(_ jobs: [NodeSyncScheduledJob]) throws -> Data {
        try canonical(ScheduledJobsResultWire(jobs: jobs.map {
            ScheduledJobWire(dueAt: $0.dueAt, jobID: $0.jobID, jobKind: $0.jobKind, lastError: $0.lastError, lateBySeconds: $0.lateBySeconds.map { String($0) },
                            payload: $0.payload.map(NodeSyncCodec.encodeBase64URLForPlatform), payloadBytes: $0.payload == nil ? $0.payloadBytes : nil,
                            payloadDigest: $0.payload == nil ? $0.payloadDigest.map(NodeSyncCodec.encodeBase64URLForPlatform) : nil, state: $0.state)
        }, kind: "node-sync.scheduled-jobs-result.v1"))
    }

    static func encodeAppScheduledJobOperation(_ value: NodeAppScheduledJobOperationRequest) throws -> Data {
        var wire = AppScheduledJobOperationWire(dueAt: nil, idempotencyKey: value.idempotencyKey, jobID: "", jobKind: nil, kind: "plainpost.app.scheduled-job-operation.v1", logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(value.logicalMailboxID), operation: "", payload: nil)
        switch value.variant {
        case let .scheduleJob(jobID, jobKind, dueAt, payload):
            wire.operation = "schedule_job"; wire.jobID = jobID; wire.jobKind = jobKind; wire.dueAt = dueAt; wire.payload = NodeSyncCodec.encodeBase64URLForPlatform(payload)
        case let .updateScheduledJob(jobID, dueAt, payload):
            wire.operation = "update_scheduled_job"; wire.jobID = jobID; wire.dueAt = dueAt; wire.payload = payload.map(NodeSyncCodec.encodeBase64URLForPlatform)
        case let .cancelScheduledJob(jobID):
            wire.operation = "cancel_scheduled_job"; wire.jobID = jobID
        default:
            throw NodeSyncError.invalidValue
        }
        return try canonical(wire)
    }

    static func decodeAppScheduledJobOperation(_ data: Data) throws -> NodeAppScheduledJobOperationRequest {
        let wire: AppScheduledJobOperationWire = try decodeFamily(data, "plainpost.app.scheduled-job-operation.v1")
        let payload = try wire.payload.map { encoded -> Data in
            guard let data = NodeSyncCodec.decodeBase64URLForPlatform(encoded) else { throw NodeSyncError.invalidValue }
            return data
        }
        let variant: NodeSyncOperationVariant
        switch wire.operation {
        case "schedule_job":
            guard let jobKind = wire.jobKind, let dueAt = wire.dueAt, let payload else { throw NodeSyncError.invalidValue }
            variant = .scheduleJob(jobID: wire.jobID, jobKind: jobKind, dueAt: dueAt, payload: payload)
        case "update_scheduled_job": variant = .updateScheduledJob(jobID: wire.jobID, dueAt: wire.dueAt, payload: payload)
        case "cancel_scheduled_job": variant = .cancelScheduledJob(jobID: wire.jobID)
        default: throw NodeSyncError.invalidValue
        }
        return try NodeAppScheduledJobOperationRequest(idempotencyKey: wire.idempotencyKey, logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID), variant: variant)
    }
}

private struct ScheduledJobsReadRequestWire: Codable, PlatformKindWire { let jobKind: String; let kind: String; let logicalMailboxID: String }
private struct ScheduledJobWire: Codable { let dueAt: String; let jobID: String; let jobKind: String; let lastError: String?; let lateBySeconds: String?; let payload: String?; let payloadBytes: Int?; let payloadDigest: String?; let state: String }
private struct ScheduledJobsResultWire: Codable, PlatformKindWire { let jobs: [ScheduledJobWire]; let kind: String }
private struct AppScheduledJobOperationWire: Codable, PlatformKindWire {
    var dueAt: String?; var idempotencyKey: String; var jobID: String; var jobKind: String?; var kind: String
    var logicalMailboxID: String; var operation: String; var payload: String?
}

/// A mail account's own body index choice in `node-sync.search-settings.v1`.
public enum NodeSyncSearchOverride: String, Equatable, Sendable, CaseIterable {
    /// Follows the Plainpost account's default.
    case inherit
    /// Keeps a body index for the mail account.
    case on
    /// Indexes the mail account's sender, recipients and subject only.
    case off
}

/// One mail account's search setting. `bodyIndex` is the setting in force (its override,
/// else the account default); `rebuilding` is whether its mail is still being reindexed.
public struct NodeSyncSearchAccountState: Equatable, Sendable {
    public let logicalMailboxID: LogicalMailboxID
    public let override: NodeSyncSearchOverride
    public let bodyIndex: Bool
    public let rebuilding: Bool

    public init(logicalMailboxID: LogicalMailboxID, override: NodeSyncSearchOverride, bodyIndex: Bool, rebuilding: Bool) {
        self.logicalMailboxID = logicalMailboxID; self.override = override; self.bodyIndex = bodyIndex; self.rebuilding = rebuilding
    }
}

/// `node-sync.search-settings.v1` (`GET /v1/search/settings`): whether the Node keeps a
/// body search index. `bodyIndex` is the account default: its stored choice, else the
/// Node's configured default. `accounts` holds every mail account, sorted by ID bytes.
public struct NodeSyncSearchSettings: Equatable, Sendable {
    public static let maximumAccounts = NodeSyncV1PlatformSchema.searchSettingsAccountsMaxItems

    public let bodyIndex: Bool
    public let accounts: [NodeSyncSearchAccountState]

    public init(bodyIndex: Bool, accounts: [NodeSyncSearchAccountState]) throws {
        guard NodeSyncPlatformCodec.validSearchAccounts(accounts.map(\.logicalMailboxID)) else { throw NodeSyncError.invalidValue }
        self.bodyIndex = bodyIndex; self.accounts = accounts
    }
}

/// One override to change in an update.
public struct NodeSyncSearchAccountOverride: Equatable, Sendable {
    public let logicalMailboxID: LogicalMailboxID
    public let override: NodeSyncSearchOverride

    public init(logicalMailboxID: LogicalMailboxID, override: NodeSyncSearchOverride) {
        self.logicalMailboxID = logicalMailboxID; self.override = override
    }
}

/// `node-sync.search-settings-update.v1` (`PUT /v1/search/settings`). It always carries the
/// default, which the Node stores as the account's own choice: from the first update on, a
/// change of the Node's configured default no longer applies. `accounts` lists the overrides
/// to change, sorted by ID bytes; unlisted mail accounts keep theirs, `.inherit` clears one.
public struct NodeSyncSearchSettingsUpdate: Equatable, Sendable {
    public let bodyIndex: Bool
    public let accounts: [NodeSyncSearchAccountOverride]

    public init(bodyIndex: Bool, accounts: [NodeSyncSearchAccountOverride]) throws {
        guard NodeSyncPlatformCodec.validSearchAccounts(accounts.map(\.logicalMailboxID)) else { throw NodeSyncError.invalidValue }
        self.bodyIndex = bodyIndex; self.accounts = accounts
    }
}

public extension NodeSyncCapabilities {
    /// The Node answers `GET` and `PUT /v1/search/settings`.
    static let searchSettings = "search_settings.v1"
    /// `POST /v1/search` answers search v2 (`NodeSyncClient.searchV2`): provider text search
    /// merged with the server index, and `bodySearched` on every page.
    static let providerSearch = "provider_search.v1"
}

public extension NodeSyncPlatformCodec {
    static let searchSettingsPath = "/v1/search/settings"

    /// Read forward-compatibly: a newer Node may add members (`NodeSyncReaderDecoding`).
    /// Every member this reader knows stays strict, `override` included.
    static func decodeSearchSettings(_ data: Data) throws -> NodeSyncSearchSettings {
        let wire: SearchSettingsWire = try NodeSyncReaderDecoding.decode(
            data, knownNames: ["accounts", "bodyIndex", "kind", "logicalMailboxID", "override", "rebuilding"],
            validText: { NodeSyncValidation.text($0, maximum: NodeSyncLimits.maximumRequestBodyBytes) },
            canonical: { try canonical($0) }
        )
        guard wire.kind == "node-sync.search-settings.v1" else { throw NodeSyncError.invalidValue }
        return try NodeSyncSearchSettings(bodyIndex: wire.bodyIndex, accounts: wire.accounts.map { account in
            guard let override = NodeSyncSearchOverride(rawValue: account.override) else { throw NodeSyncError.invalidValue }
            return NodeSyncSearchAccountState(logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(account.logicalMailboxID),
                                              override: override, bodyIndex: account.bodyIndex, rebuilding: account.rebuilding)
        })
    }

    static func encodeSearchSettings(_ value: NodeSyncSearchSettings) throws -> Data {
        try canonical(SearchSettingsWire(accounts: try value.accounts.map {
            SearchAccountStateWire(bodyIndex: $0.bodyIndex, logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID($0.logicalMailboxID),
                                   override: $0.override.rawValue, rebuilding: $0.rebuilding)
        }, bodyIndex: value.bodyIndex, kind: "node-sync.search-settings.v1"))
    }

    static func encodeSearchSettingsUpdate(_ value: NodeSyncSearchSettingsUpdate) throws -> Data {
        try canonical(SearchSettingsUpdateWire(accounts: try value.accounts.map {
            SearchAccountOverrideWire(logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID($0.logicalMailboxID), override: $0.override.rawValue)
        }, bodyIndex: value.bodyIndex, kind: "node-sync.search-settings-update.v1"))
    }

    static func decodeSearchSettingsUpdate(_ data: Data) throws -> NodeSyncSearchSettingsUpdate {
        let wire: SearchSettingsUpdateWire = try decodeFamily(data, "node-sync.search-settings-update.v1")
        return try NodeSyncSearchSettingsUpdate(bodyIndex: wire.bodyIndex, accounts: wire.accounts.map { account in
            guard let override = NodeSyncSearchOverride(rawValue: account.override) else { throw NodeSyncError.invalidValue }
            return NodeSyncSearchAccountOverride(logicalMailboxID: try NodeSyncCodec.decodeLogicalMailboxID(account.logicalMailboxID), override: override)
        })
    }

    /// At most 200 mail accounts, each a valid ID named once, in ID byte order.
    internal static func validSearchAccounts(_ ids: [LogicalMailboxID]) -> Bool {
        ids.count <= NodeSyncSearchSettings.maximumAccounts
            && ids.allSatisfy(NodeSyncMailModeValidation.logicalMailboxID)
            && NodeSyncMailModeValidation.sortedUniqueBytes(ids.map { Array($0.rawValue) })
    }
}

private struct SearchAccountStateWire: Codable { let bodyIndex: Bool; let logicalMailboxID: String; let override: String; let rebuilding: Bool }
private struct SearchSettingsWire: Codable, PlatformKindWire { let accounts: [SearchAccountStateWire]; let bodyIndex: Bool; let kind: String }
private struct SearchAccountOverrideWire: Codable { let logicalMailboxID: String; let override: String }
private struct SearchSettingsUpdateWire: Codable, PlatformKindWire { let accounts: [SearchAccountOverrideWire]; let bodyIndex: Bool; let kind: String }

// MARK: Device activity

/// `node-sync.device-activity.v1` (`GET /v1/devices/activity`): when the Node last heard from
/// each member device, as the UTC day of that device's last accepted signed request. Only the
/// head's Mac and iPhone/iPad members the Node has heard from are listed, sorted by
/// `deviceID`, each once. A day, never a time: the device list needs no more, and the Node
/// hands out no finer record of when a device is in use.
public struct NodeSyncDeviceActivity: Equatable, Sendable {
    public static let maximumDevices = NodeSyncV1PlatformSchema.deviceActivityDevicesMaxItems

    public struct Device: Equatable, Sendable {
        /// The member's device ID, lowercase.
        public let deviceID: String
        /// `YYYY-MM-DD`, a UTC calendar day.
        public let lastSeenDay: String

        public init(deviceID: String, lastSeenDay: String) {
            self.deviceID = deviceID; self.lastSeenDay = lastSeenDay
        }
    }

    public let devices: [Device]

    public init(devices: [Device]) throws {
        guard devices.count <= Self.maximumDevices,
              devices.allSatisfy({ NodeSyncPlatformCodec.validDeviceID($0.deviceID) && NodeSyncPlatformCodec.validDay($0.lastSeenDay) }),
              NodeSyncMailModeValidation.sortedUniqueBytes(devices.map { Array($0.deviceID.utf8) })
        else { throw NodeSyncError.invalidValue }
        self.devices = devices
    }
}

public extension NodeSyncCapabilities {
    /// The Node answers `GET /v1/devices/activity`.
    static let deviceActivity = "device_activity.v1"
}

public extension NodeSyncPlatformCodec {
    static let deviceActivityPath = "/v1/devices/activity"

    /// Read forward-compatibly: a newer Node may add members (`NodeSyncReaderDecoding`).
    /// Every member this reader knows stays strict.
    static func decodeDeviceActivity(_ data: Data) throws -> NodeSyncDeviceActivity {
        let wire: DeviceActivityWire = try NodeSyncReaderDecoding.decode(
            data, knownNames: ["devices", "deviceID", "kind", "lastSeenDay"],
            validText: { NodeSyncValidation.text($0, maximum: NodeSyncLimits.maximumRequestBodyBytes) },
            canonical: { try canonical($0) }
        )
        guard wire.kind == "node-sync.device-activity.v1" else { throw NodeSyncError.invalidValue }
        return try NodeSyncDeviceActivity(devices: wire.devices.map { .init(deviceID: $0.deviceID, lastSeenDay: $0.lastSeenDay) })
    }

    static func encodeDeviceActivity(_ value: NodeSyncDeviceActivity) throws -> Data {
        try canonical(DeviceActivityWire(devices: value.devices.map { DeviceActivityDeviceWire(deviceID: $0.deviceID, lastSeenDay: $0.lastSeenDay) },
                                         kind: "node-sync.device-activity.v1"))
    }

    /// A lowercase UUID, not all zeros.
    internal static func validDeviceID(_ value: String) -> Bool {
        value.utf8.count == NodeSyncV1PlatformSchema.deviceIDMaxLength
            && value.range(of: #"^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$"#, options: .regularExpression) != nil
            && value != "00000000-0000-0000-0000-000000000000"
    }

    /// `YYYY-MM-DD` naming a real Gregorian calendar day.
    internal static func validDay(_ value: String) -> Bool {
        guard value.utf8.count == NodeSyncV1PlatformSchema.dayMaxLength,
              value.range(of: #"^[0-9]{4}-[0-9]{2}-[0-9]{2}$"#, options: .regularExpression) != nil else { return false }
        let parts = value.split(separator: "-").compactMap { Int($0) }
        guard parts.count == 3, (1...12).contains(parts[1]) else { return false }
        let (year, month, day) = (parts[0], parts[1], parts[2])
        let leap = year % 4 == 0 && (year % 100 != 0 || year % 400 == 0)
        let lengths = [31, leap ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31]
        return (1...lengths[month - 1]).contains(day)
    }
}

private struct DeviceActivityDeviceWire: Codable { let deviceID: String; let lastSeenDay: String }
private struct DeviceActivityWire: Codable, PlatformKindWire { let devices: [DeviceActivityDeviceWire]; let kind: String }
