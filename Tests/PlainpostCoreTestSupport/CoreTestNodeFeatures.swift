#if DEBUG
import Foundation
import PlainpostCoreBridge
import PlainpostDB
import PlainpostProtocolTypes

/// A Node's feature list in a test store's core (CR-8): what a capability read of its lane would have stored, so the
/// core's `FeatureAvailability` (the apps' feature gate, the rules check) answers for a Node-backed account without a
/// Node. A writer core with the Debug hooks opens on the store's core directory for the write and closes after it,
/// as the test writers do.
public enum CoreTestNodeFeatures {
    public static func seed(_ features: [String], nodeID: String, forDatabaseAt path: String) throws {
        let directory = URL(fileURLWithPath: SQLiteMailStore.testCoreStoreDirectory(forDatabaseAt: path), isDirectory: true)
        let core = try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true))
        defer { core.close() }
        _ = try core.call(.debugSeedNodeFeatures(.init(nodeID: nodeID, features: features)))
    }
}
#endif
