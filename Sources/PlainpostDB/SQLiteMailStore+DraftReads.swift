import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

// Draft and send-request reads of the store (phase 5 batch P5-r4): through the core's `Drafts` and `SendRequests`
// (decision 5). A payload is decoded here, as the store always did, whichever encoding wrote it.

extension SQLiteMailStore {
    public func draft(id: DraftID) throws -> Draft {
        guard let draft = try readDraft(id: id) else {
            throw PlainpostError.notFound("Draft not found.")
        }
        return draft
    }

    /// The revision the core's stored draft is at (#77; one more per save that changed its content), or nil when no
    /// draft is stored or the core named none: what a composer restoring the draft names as its first save's base.
    public func draftRevision(id: DraftID) -> Int64? {
        (try? coreReads().drafts(.init(ids: [id.rawValue])))?.first?.revision.map(Int64.init)
    }

    public func drafts(
        requiredIDPrefix: String,
        requiredCreatorID: String,
        accountID: AccountID,
        limit: Int
    ) throws -> [Draft] {
        let safeLimit = max(1, min(limit, 1_000))
        let rows = try coreReads().drafts(.init(scope: .init(
            idPrefix: requiredIDPrefix, createdBy: requiredCreatorID, accountID: accountID.rawValue, limit: safeLimit
        )))
        return try rows.map { row in
            let draft = try decodeJSON(Draft.self, from: row.payloadJSON)
            guard draft.id.rawValue.hasPrefix(requiredIDPrefix),
                  draft.createdBy == requiredCreatorID,
                  draft.accountID == accountID else {
                throw PlainpostError.validationFailed("The stored device draft scope is invalid.")
            }
            return draft
        }
    }

    /// A send request, read through the core this connection attaches (callers inside an app-DB transaction).
    func sendRequest(id: SendRequestID, database: Database) throws -> SendRequest? {
        try Self.coreReads(attachedTo: database).sendRequests(.init(ids: [id.rawValue])).first.map {
            try JSONDecoder().decode(SendRequest.self, from: Data($0.payloadJSON.utf8))
        }
    }

    public func sendRequest(id: SendRequestID) throws -> SendRequest {
        guard let request = try readSendRequest(id: id) else {
            throw PlainpostError.notFound("Send request not found.")
        }
        return request
    }

    public var approvalQueueRequests: [SendRequest] {
        (try? readSendRequests()) ?? []
    }

    private func readDraft(id: DraftID) throws -> Draft? {
        try coreReads().drafts(.init(ids: [id.rawValue])).first.map { try decodeJSON(Draft.self, from: $0.payloadJSON) }
    }

    private func readSendRequest(id: SendRequestID) throws -> SendRequest? {
        try coreReads().sendRequests(.init(ids: [id.rawValue])).first.map { try decodeJSON(SendRequest.self, from: $0.payloadJSON) }
    }

    private func readSendRequests() throws -> [SendRequest] {
        try coreReads().sendRequests(.init(all: true)).map { try decodeJSON(SendRequest.self, from: $0.payloadJSON) }
    }
}
