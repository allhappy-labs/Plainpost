import Foundation
import PlainpostCore
import PlainpostProtocolTypes

// Triage reads of the store (phase 5 batch P5-T2a): the core's triage requests, with the app DB's definitions
// passed as the request's context (plan decision 8).

public extension SQLiteMailStore {
    /// Those of `messageIDs` whose stored rule category reads as unknown (unset or a value
    /// this build doesn't know, as `SmartCategory(rawValue:) ?? .unknown`) and whose sender
    /// isn't pinned anywhere. A pin to a split that no longer exists, or that this build can't
    /// read, is ignored, as everywhere (`UnknownCategoryMessages`).
    static func unknownCategoryMessageIDs(
        _ messageIDs: [MessageID], triage: CoreAPIV1.TriageContext, client: CoreReadClient
    ) throws -> [MessageID] {
        var unknown: [MessageID] = []
        let ids = messageIDs.map(\.rawValue)
        let size = CoreAPIV1.unknownCategoryMessagesMessageIDsMaxItems
        for start in stride(from: 0, to: ids.count, by: size) {
            let chunk = Array(ids[start..<min(start + size, ids.count)])
            guard case .unknownCategoryMessagesResult(let result) = try client.call(.unknownCategoryMessages(.init(
                messageIDs: chunk, triage: triage
            ))) else { throw CoreReadClient.ReadError.unexpectedResult }
            unknown += result.messageIDs.map { MessageID($0) }
        }
        return unknown
    }
}
