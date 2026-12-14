// DEBUG test seeding (CR-9): a Node's capabilities as the core last read them. The core's Node client stores them
// when its mirror reads the Node's capabilities (core_store_meta, `client.node-features.<node>`, Go
// `core/store/sqlite` SetNodeFeatures); tests without a Node seed them here. They are the input of the core's
// FeatureAvailability and MailRuleRoutes. Seeding only, not a twin of the core.
#if DEBUG
import Foundation
import GRDB
import PlainpostDB

extension SQLiteMailStore {
    /// The core read `nodeID`'s capabilities as `features`; nil: it has read none (connecting).
    public func seedNodeFeatures(nodeID: String, _ features: [String]?) throws {
        let key = "client.node-features.\(nodeID.lowercased())"
        let value = try features.map { String(decoding: try JSONEncoder().encode(Array(Set($0)).sorted()), as: UTF8.self) }
        try databasePool.write { database in
            try database.execute(sql: "DELETE FROM core.core_store_meta WHERE key = ?", arguments: [key])
            if let value {
                try database.execute(sql: "INSERT INTO core.core_store_meta (key, value) VALUES (?, ?)", arguments: [key, value])
            }
        }
    }
}
#endif
