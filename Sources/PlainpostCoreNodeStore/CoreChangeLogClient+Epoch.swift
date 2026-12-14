import Foundation
import PlainpostCore
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes

extension CoreChangeLogClient {
    /// `ChangesSince` with the core file's epoch, so the replay notices a store the core started
    /// over while this process wasn't listening (R4, store epoch).
    public func changePage(since seq: Int64, limit: Int) throws -> CoreChangePage {
        let result = try core.call(.changesSince(.init(
            seq: Int(max(0, seq)),
            limit: min(max(limit, CoreAPIV1.changesSinceLimitMinimum), CoreAPIV1.changesSinceLimitMaximum))))
        guard case .changesSinceResult(let answer) = result else {
            throw PlainpostCore.CoreError.undecodable("ChangesSince answered \(result)")
        }
        return CoreChangePage(
            entries: answer.changes.map(CoreReadMapping.change),
            epoch: answer.epoch
        )
    }
}
