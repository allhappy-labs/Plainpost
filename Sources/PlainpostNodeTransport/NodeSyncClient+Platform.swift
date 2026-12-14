import Foundation
import PlainpostAccountProtocol

/// Node platform routes: capabilities (this plan), user records and scheduled
/// jobs (later platform plans), and the search settings.
public extension NodeSyncClient {
    /// The Node's feature list. An older Node answers 404 (`NodeSyncClientError.notFound`);
    /// callers treat that as no features.
    func capabilities() async throws -> NodeSyncCapabilities {
        let response = try await execute(method: "GET", path: "/v1/capabilities", body: Data(), retryable: true)
        return try decoded(response, NodeSyncPlatformCodec.decodeCapabilities)
    }

    /// Records changed after `since` (tombstones included). A cursor the Node
    /// doesn't know answers `.problem(.staleCursor)`; start over from 0.
    func userRecordChanges(since: UInt64, limit: Int = 200) async throws -> NodeSyncUserRecordChanges {
        let body = try NodeSyncPlatformCodec.encodeUserRecordChangesRequest(since: since, limit: limit)
        let response = try await execute(method: "POST", path: "/v1/user-records/changes", body: body, retryable: true)
        return try decoded(response, NodeSyncPlatformCodec.decodeUserRecordChanges)
    }

    /// Idempotent by `operationID`: a retry with the same body returns the first result.
    func putUserRecord(kind: String, recordID: String, operationID: String, payload: Data) async throws -> NodeSyncUserRecordResult {
        let body = try NodeSyncPlatformCodec.encodeUserRecordPutRequest(operationID: operationID, payload: payload)
        let response = try await execute(method: "PUT", path: try userRecordPath(kind, recordID), body: body, retryable: true)
        return try decoded(response, NodeSyncPlatformCodec.decodeUserRecordResult)
    }

    func deleteUserRecord(kind: String, recordID: String, operationID: String) async throws -> NodeSyncUserRecordResult {
        let body = try NodeSyncPlatformCodec.encodeUserRecordDeleteRequest(operationID: operationID)
        let response = try await execute(method: "DELETE", path: try userRecordPath(kind, recordID), body: body, retryable: true)
        return try decoded(response, NodeSyncPlatformCodec.decodeUserRecordResult)
    }

    /// Scheduled jobs of one kind for an owned mailbox, newest state included.
    func scheduledJobs(jobKind: String, logicalMailboxID: LogicalMailboxID) async throws -> [NodeSyncScheduledJob] {
        let body = try NodeSyncPlatformCodec.encodeScheduledJobsReadRequest(jobKind: jobKind, logicalMailboxID: logicalMailboxID)
        let response = try await execute(method: "POST", path: "/v1/scheduled-jobs/read", body: body, retryable: true)
        return try decoded(response, NodeSyncPlatformCodec.decodeScheduledJobs)
    }

    /// A draft an active scheduled_send job holds, in `save_draft`'s encoding, with the
    /// revision a save must expect. An unheld or unknown draft answers
    /// `NodeSyncClientError.notFound` (the Node's 404). A draft over the inline cap is read
    /// in pieces at the revision the read named; one saved again meanwhile answers 404 too.
    func heldDraft(id: String, logicalMailboxID: LogicalMailboxID) async throws -> NodeSyncHeldDraft {
        let body = try NodeSyncPlatformCodec.encodeHeldDraftReadRequest(draftID: id, logicalMailboxID: logicalMailboxID)
        let response = try await execute(method: "POST", path: NodeSyncPlatformCodec.heldDraftReadPath, body: body, retryable: true)
        let head = try decoded(response, NodeSyncPlatformCodec.decodeHeldDraftHead)
        let content = if let inline = head.rfc5322 { inline } else { try await heldDraftContent(head, logicalMailboxID: logicalMailboxID) }
        return try NodeSyncHeldDraft(draftID: head.draftID, revision: head.revision, rfc5322: content, bcc: head.bcc, bodyMarkdown: head.bodyMarkdown)
    }

    /// Whether the Node keeps a body search index, for the account and each mail account.
    /// Ask only a Node that lists `NodeSyncCapabilities.searchSettings`; an older Node answers
    /// `NodeSyncClientError.notFound`.
    func searchSettings() async throws -> NodeSyncSearchSettings {
        let response = try await execute(method: "GET", path: NodeSyncPlatformCodec.searchSettingsPath, body: Data(), retryable: true)
        return try decoded(response, NodeSyncPlatformCodec.decodeSearchSettings)
    }

    /// Stores the default and the listed overrides, and answers the settings after them. A
    /// mail account whose setting changed reads `rebuilding` until its mail is reindexed. The
    /// update replaces state, so a retry is safe.
    func updateSearchSettings(_ update: NodeSyncSearchSettingsUpdate) async throws -> NodeSyncSearchSettings {
        let body = try NodeSyncPlatformCodec.encodeSearchSettingsUpdate(update)
        let response = try await execute(method: "PUT", path: NodeSyncPlatformCodec.searchSettingsPath, body: body, retryable: true)
        return try decoded(response, NodeSyncPlatformCodec.decodeSearchSettings)
    }

    private func userRecordPath(_ kind: String, _ recordID: String) throws -> String {
        guard NodeSyncPlatformCodec.validRecordKind(kind), NodeSyncPlatformCodec.validRecordIdentifier(recordID) else { throw NodeSyncError.invalidValue }
        return "/v1/user-records/\(kind)/\(recordID)"
    }
}
