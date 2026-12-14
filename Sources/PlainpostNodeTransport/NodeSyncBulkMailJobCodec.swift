import Foundation
import PlainpostAccountProtocol
import PlainpostProtocolTypes

/// A core bulk intent's `bulk_mail` job as the Node reads it (`node-sync.bulk-mail-job-result.v1`, #46): its scheduler
/// state and, once its first run queued them, each payload message's outcome in the payload's order. The core reads it
/// (`core/nodeclient/wire/bulk_mail_job.go`); this is the same contract on the Swift side, checked against the
/// platform vectors.
public struct NodeSyncBulkMailJob: Equatable, Sendable {
    public enum State: String, Equatable, Sendable, CaseIterable { case scheduled, running, done, failed, cancelled }
    /// Queued: its change hasn't ended. Skipped: the job's mailbox doesn't hold it, so nothing was done.
    public enum Outcome: String, Equatable, Sendable, CaseIterable { case queued, done, failed, skipped }

    public struct Message: Equatable, Sendable {
        public let messageID: String
        public let outcome: Outcome

        public init(messageID: String, outcome: Outcome) {
            self.messageID = messageID; self.outcome = outcome
        }
    }

    public let jobID: String
    public let state: State
    public let messages: [Message]

    /// Throws for an invalid job ID, more than the schema's messages, or a message named twice.
    public init(jobID: String, state: State, messages: [Message]) throws {
        var seen = Set<Data>()
        guard NodeSyncPlatformCodec.validRecordIdentifier(jobID),
              messages.count <= NodeSyncV1PlatformSchema.bulkMailJobResultMessagesMaxItems,
              messages.allSatisfy({ NodeSyncValidation.identifier($0.messageID) && seen.insert(Data($0.messageID.utf8)).inserted })
        else { throw NodeSyncError.invalidValue }
        self.jobID = jobID; self.state = state; self.messages = messages
    }
}

public extension NodeSyncPlatformCodec {
    /// `POST /v1/bulk-mail-jobs/read`, on a Node that lists `bulk_mail_intents.v1`; a job the mailbox doesn't hold is 404.
    static let bulkMailJobReadPath = "/v1/bulk-mail-jobs/read"

    static func encodeBulkMailJobReadRequest(jobID: String, logicalMailboxID: LogicalMailboxID) throws -> Data {
        guard validRecordIdentifier(jobID) else { throw NodeSyncError.invalidValue }
        return try canonical(BulkMailJobReadRequestWire(
            jobID: jobID, kind: "node-sync.bulk-mail-job-read-request.v1",
            logicalMailboxID: try NodeSyncCodec.encodeLogicalMailboxID(logicalMailboxID)
        ))
    }

    static func decodeBulkMailJobReadRequest(_ data: Data) throws -> (jobID: String, logicalMailboxID: LogicalMailboxID) {
        let wire: BulkMailJobReadRequestWire = try decodeFamily(data, "node-sync.bulk-mail-job-read-request.v1")
        guard validRecordIdentifier(wire.jobID) else { throw NodeSyncError.invalidValue }
        return (wire.jobID, try NodeSyncCodec.decodeLogicalMailboxID(wire.logicalMailboxID))
    }

    static func decodeBulkMailJob(_ data: Data) throws -> NodeSyncBulkMailJob {
        let wire: BulkMailJobResultWire = try decodeFamily(data, "node-sync.bulk-mail-job-result.v1")
        guard let state = NodeSyncBulkMailJob.State(rawValue: wire.state) else { throw NodeSyncError.invalidValue }
        let messages = try wire.messages.map { item in
            guard let outcome = NodeSyncBulkMailJob.Outcome(rawValue: item.outcome) else { throw NodeSyncError.invalidValue }
            return NodeSyncBulkMailJob.Message(messageID: item.messageID, outcome: outcome)
        }
        return try NodeSyncBulkMailJob(jobID: wire.jobID, state: state, messages: messages)
    }

    static func encodeBulkMailJob(_ job: NodeSyncBulkMailJob) throws -> Data {
        try canonical(BulkMailJobResultWire(
            jobID: job.jobID, kind: "node-sync.bulk-mail-job-result.v1",
            messages: job.messages.map { BulkMailMessageOutcomeWire(messageID: $0.messageID, outcome: $0.outcome.rawValue) },
            state: job.state.rawValue
        ))
    }
}

private struct BulkMailJobReadRequestWire: Codable, PlatformKindWire { let jobID: String; let kind: String; let logicalMailboxID: String }
private struct BulkMailMessageOutcomeWire: Codable { let messageID: String; let outcome: String }
private struct BulkMailJobResultWire: Codable, PlatformKindWire {
    let jobID: String; let kind: String; let messages: [BulkMailMessageOutcomeWire]; let state: String
}
