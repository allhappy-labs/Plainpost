import Foundation
import PlainpostAccountRuntime
import PlainpostDB
import PlainpostCore

extension NodeAccountReconnect.Evidence {
    /// The legacy user-record sync's last Node (`LegacyNodeUserRecordSyncState`), while the defaults still hold it.
    public static let lastNodeDefaultsKey = "PlainpostNodeUserRecords.lastNode"

    /// What this device's app DB and defaults say about the Node it used (both hosts): the Node of every kept
    /// Node-backed account (a hard filter), and the last Node it synced user records with. Throws when the
    /// sources don't read: Reconnect then waits, never guessing past accounts it couldn't see.
    public static func local(store: SQLiteMailStore, defaults: UserDefaults = .standard) throws -> Self {
        let kept = try store.mailSources().filter { $0.kind == .nodeBacked }.compactMap { $0.nodeID?.lowercased() }
        let recent = defaults.string(forKey: lastNodeDefaultsKey).map { [$0.lowercased()] } ?? []
        return Self(keptNodeIDs: Set(kept), recentNodeIDs: recent)
    }
}
