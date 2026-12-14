import Foundation
import PlainpostCore
import PlainpostNodeMailMode
import PlainpostProtocolTypes
import os

private let formerReleaseLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "node-former-release")

/// The release of a former Node's accounts, the same on both hosts (the Mac service's `ServiceNodeClient`, the
/// iPhone's `IOSCoreNodeClient`; #76): `NodeAccountBrokerRuntime.formerNodeRelease` decides from the memberships and
/// their verified trust, and the core's `ReleaseNodeAccounts` releases one ended membership's Node at a time, or every
/// former Node's once no membership is live. The core keeps the data-loss guard across memberships. A Node this
/// device erased is named in `erasedNodeIDs`, so the core drops its unsent conversation-object writes; any other
/// released Node's stay queued for this device joining that Node again (owner decision 2026-11-21).
public enum CoreNodeFormerRelease {
    /// What a run did.
    public enum Outcome: Equatable, Sendable {
        /// Nothing to release (or the decision kept everything).
        case kept
        /// Every asked-for account was released.
        case released
        /// Some accounts stay for a later run (the core's `failed`), or a request failed.
        case incomplete
        /// The decision found Node-backed accounts with no membership (`membershipMissing`): nothing was released.
        case membershipMissing
    }

    /// Decides and runs the release over the Node-backed sources the store holds now.
    public static func run(
        runtime: NodeAccountBrokerRuntime, sources: [AccountMailSource],
        release: @Sendable (_ nodeID: String?, _ erasedNodeIDs: [String]) async throws -> CoreAPIV1.ReleaseNodeAccountsResult
    ) async -> Outcome {
        let nodeBacked = sources.filter { $0.kind == .nodeBacked }
        let nodes = Set(nodeBacked.compactMap { $0.nodeID?.lowercased() })
        let decision = await runtime.formerNodeRelease(nodeBackedAccounts: nodeBacked.count, nodeBackedNodes: nodes)
        let targets: [String?]
        switch decision {
        case .keep: return .kept
        case .membershipMissing: return .membershipMissing
        case .release: targets = [nil]
        case .releaseNodes(let ids): targets = ids
        }
        let erased = runtime.erasedNodes()
        var complete = true
        for nodeID in targets {
            do {
                let result = try await release(nodeID, erasedNodeIDs(releasing: nodeID, erased: erased))
                // That Node's accounts are all gone: a membership this device left there goes too.
                if result.failed.isEmpty, let nodeID { runtime.formerNodeReleased(nodeID: nodeID) }
                if !result.failed.isEmpty {
                    complete = false
                    // Codes only: an account ID and its code, never an address.
                    let codes = Set(result.failed.map(\.code)).sorted().joined(separator: ",")
                    formerReleaseLogger.error("node_release_incomplete count=\(result.failed.count, privacy: .public) codes=\(codes, privacy: .public)")
                }
            } catch {
                complete = false
                formerReleaseLogger.error("node_release_failed error=\(String(reflecting: error), privacy: .public)")
            }
        }
        // A recorded leave or missing membership is settled only by the whole release.
        if complete, decision == .release { runtime.formerNodeReleased() }
        return complete ? .released : .incomplete
    }

    /// The erased Nodes a release of `nodeID` (nil: every former Node's) names: that Node when this device erased it,
    /// every erased Node for the whole release. Sorted.
    static func erasedNodeIDs(releasing nodeID: String?, erased: Set<String>) -> [String] {
        guard let nodeID else { return erased.sorted() }
        return erased.contains(nodeID.lowercased()) ? [nodeID.lowercased()] : []
    }
}
