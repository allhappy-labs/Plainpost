import Combine
import Foundation
import PlainpostCore

/// The Sync Node feature list on the iPhone's device-wide runtime, which has no Node
/// authority and so no Sync Node Settings model to read it from: what the enrolled Sync Node
/// page lists. Display only: the feature gate asks the core, which keeps the Node's list
/// itself (CR-8), so nothing is cached here across launches. It re-reads the Node when a
/// Node-backed account first has its Node, and again when it comes back from fallback.
///
/// Observable, so the enrolled Sync Node page shows the list once it arrives.
@MainActor
public final class DeviceNodeFeatureSource: ObservableObject {
    private let read: @Sendable () async -> [String]?
    private var needsRead = true
    private var wasAway = false

    /// The last known list; nil until a Node has answered once.
    @Published public private(set) var features: Set<String>?

    /// - Parameter read: the Node's current list; nil when it could not be read, which keeps
    ///   the last known list. A Node without the capabilities route answers `[]`.
    public init(read: @escaping @Sendable () async -> [String]?) {
        self.read = read
    }

    /// Reads the Node's list now. A failed read keeps the last known list.
    @discardableResult
    public func refresh() async -> Bool {
        guard let list = await read() else { return false }
        let value = Set(list)
        features = value
        return true
    }

    /// Called with the account sources whenever they may have changed. Reads the Node
    /// while a Node-backed account follows it, when that has not worked yet, or when the
    /// accounts have just come back from fallback.
    public func observe(_ sources: [AccountMailSource]) async {
        let nodeBacked = sources.filter { $0.kind == .nodeBacked }
        if nodeBacked.contains(where: { $0.mode == .node }) {
            guard needsRead || wasAway else { return }
            if await refresh() {
                needsRead = false
                wasAway = false
            }
        } else if !nodeBacked.isEmpty {
            wasAway = true
        }
    }
}
