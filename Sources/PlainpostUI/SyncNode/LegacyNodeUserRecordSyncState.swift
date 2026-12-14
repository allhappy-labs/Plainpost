import Foundation
import PlainpostProtocolTypes

/// What Swift's own user-record sync (`NodeUserRecordSync`, deleted in P6-u4) kept in UserDefaults: per Node, the
/// shared cursor, the kinds uploaded and the kinds it found inactive, and the last Node. Read once to merge it into the
/// core's sync state (`ImportUserRecordSyncState`), then removed: the core runs the pass now.
struct LegacyNodeUserRecordSyncState: @unchecked Sendable {
    static let prefix = "PlainpostNodeUserRecords."
    private static let maximumNodes = CoreAPIV1.importUserRecordSyncStateNodesMaxItems
    private static let maximumKinds = CoreAPIV1.userRecordSyncNodeStateUploadedMaxItems

    let defaults: UserDefaults

    /// The stored state as the core's request; nil when there is none. Values the request can't carry (a kind that
    /// isn't `name.vN`, an over-long Node ID) are left out: the core would refuse the whole import for them.
    func importRequest() -> CoreAPIV1.ImportUserRecordSyncState? {
        let keys = engineKeys()
        guard !keys.isEmpty else { return nil }
        var nodes = Set<String>()
        for key in keys {
            for part in ["cursor.", "uploaded.", "inactive."] where key.hasPrefix(Self.prefix + part) {
                nodes.insert(String(key.dropFirst(Self.prefix.count + part.count)))
            }
        }
        let last = defaults.string(forKey: Self.prefix + "lastNode").flatMap { Self.validNodeID($0) ? $0 : nil }
        // The last Node first, so the bound never drops it.
        let ordered = nodes.filter(Self.validNodeID).sorted { a, b in
            a == last ? true : b == last ? false : a < b
        }.prefix(Self.maximumNodes)
        let states = ordered.map { node in
            CoreAPIV1.UserRecordSyncNodeState(
                nodeID: node,
                cursor: defaults.string(forKey: Self.prefix + "cursor." + node).flatMap { Int($0) }.map { max(0, $0) } ?? 0,
                uploaded: kinds(Self.prefix + "uploaded." + node),
                inactive: kinds(Self.prefix + "inactive." + node)
            )
        }
        return CoreAPIV1.ImportUserRecordSyncState(lastNodeID: last, nodes: states)
    }

    /// Forgets the state once the core merged it. Only the sync's own keys: a consumer's state under the same prefix
    /// (the notification filter's `notificationFilter.uploaded`) is the consumer's and stays.
    func removeAll() {
        for key in engineKeys() { defaults.removeObject(forKey: key) }
    }

    private func engineKeys() -> [String] {
        let parts = ["cursor.", "uploaded.", "inactive."].map { Self.prefix + $0 }
        return defaults.dictionaryRepresentation().keys.filter { key in
            key == Self.prefix + "lastNode" || parts.contains { key.hasPrefix($0) }
        }
    }

    private func kinds(_ key: String) -> [String] {
        Array((defaults.stringArray(forKey: key) ?? []).filter(Self.validKind).sorted().prefix(Self.maximumKinds))
    }

    private static func validNodeID(_ id: String) -> Bool { !id.isEmpty && id.count <= 128 }

    private static func validKind(_ kind: String) -> Bool {
        kind.count >= 4 && kind.count <= 64 && kind.range(of: #"^[a-z][a-z0-9_]*\.v[0-9]+$"#, options: .regularExpression) != nil
    }
}
