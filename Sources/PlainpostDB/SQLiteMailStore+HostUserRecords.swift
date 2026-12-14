import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// The host's record kinds through the core's user-record sync (phase 6 plan, decision 14; P6-u4): snippets, the
/// writing style, the writer profile, signatures, calendar preferences and links, Smart Inbox labels, the existing-mail
/// rule requests and the iPhone's notification filter stay Swift's data, and the core syncs them with the Node. The
/// core keeps each kind's inbox of what Swift must hear (`UserRecordChanges`, read through this store's core reader)
/// and the waiting changes Swift hands it (`PutUserRecord`/`DeleteUserRecord`, under Swift's own operation IDs); the
/// writes go through this store's core writer (the iPhone's and the Mac service's core, the Mac app's XPC channel),
/// as the definitions do. `CoreUserRecordPump` (PlainpostUI) drives them for both apps.
extension SQLiteMailStore {
    /// Whether this store can reach a core writer for the host kinds (the definitions' writer).
    public var hasHostUserRecordWriter: Bool { hasDefinitionsWriter }

    /// `UserRecordChanges`: the inbox entries of `kinds` not yet acknowledged, oldest first, at most `limit`.
    public func hostUserRecordChanges(kinds: [String], limit: Int) throws -> CoreAPIV1.UserRecordChangesResult {
        guard case .userRecordChangesResult(let result) = try coreReads().call(.userRecordChanges(.init(kinds: kinds, limit: limit))) else {
            throw CoreReadClient.ReadError.unexpectedResult
        }
        return result
    }

    /// `AckUserRecords`: each kind's entries through its `through` are handled.
    public func acknowledgeHostUserRecords(_ acks: [CoreAPIV1.UserRecordAck]) throws {
        guard !acks.isEmpty else { return }
        try withDefinitionsWriter { client in
            guard case .ackUserRecordsResult = try client.call(.ackUserRecords(.init(acks: acks))) else {
                throw CoreReadClient.ReadError.unexpectedResult
            }
        }
    }

    /// `PutUserRecord` (payload) or `DeleteUserRecord` (nil): the change waits in the core for the Node under
    /// `operationID`. Sent again with the same ID it changes nothing. A refusal throws `CoreReadClient.ReadError`.
    /// `accountID` (#76): the local account the record is about (`UserRecordAccountBinding`), so it goes to the
    /// membership that owns that account; nil: the person's personal membership's (or, for a deletion, the one the
    /// record came from).
    public func queueHostUserRecordChange(
        kind: String, recordID: String, operationID: String, payload: Data?, accountID: String? = nil
    ) throws {
        try withDefinitionsWriter { client in
            if let payload {
                guard case .putUserRecordResult = try client.call(.putUserRecord(.init(
                    recordKind: kind, recordID: recordID, operationID: operationID,
                    payloadJSON: String(decoding: payload, as: UTF8.self), accountID: accountID
                ))) else { throw CoreReadClient.ReadError.unexpectedResult }
            } else {
                guard case .deleteUserRecordResult = try client.call(.deleteUserRecord(.init(
                    recordKind: kind, recordID: recordID, operationID: operationID, accountID: accountID
                ))) else { throw CoreReadClient.ReadError.unexpectedResult }
            }
        }
    }

    /// The local account a host record is about (`UserRecordAccountBinding` over this store's accounts).
    public func hostUserRecordAccountID(kind: String, payload: Data?) -> String? {
        UserRecordAccountBinding.accountID(kind: kind, payload: payload) { [self] address in
            UserRecordAccountBinding.account(forAddress: address, in: accounts.map { (id: $0.id.rawValue, address: $0.email.rawValue) })
        }
    }

    /// `SetUserRecordKinds`: registers the host's kinds with their activity (and a kind's restart).
    public func setHostUserRecordKinds(_ kinds: [CoreAPIV1.UserRecordKindSetting]) throws {
        guard !kinds.isEmpty else { return }
        try withDefinitionsWriter { client in
            guard case .setUserRecordKindsResult = try client.call(.setUserRecordKinds(.init(kinds: kinds))) else {
                throw CoreReadClient.ReadError.unexpectedResult
            }
        }
    }

    /// `ImportUserRecordSyncState`: Swift's own sync state merged into the core's. False: a sync pass was running and
    /// nothing changed (send it again later).
    public func importUserRecordSyncState(_ request: CoreAPIV1.ImportUserRecordSyncState) throws -> Bool {
        try withDefinitionsWriter { client in
            guard case .importUserRecordSyncStateResult(let result) = try client.call(.importUserRecordSyncState(request)) else {
                throw CoreReadClient.ReadError.unexpectedResult
            }
            return result.merged
        }
    }
}
