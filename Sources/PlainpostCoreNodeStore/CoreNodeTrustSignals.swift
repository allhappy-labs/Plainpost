import Foundation
import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostProtocolTypes

/// What a device's trust monitor does with one Node answer the core's lane saw (`NodeTrustSignal`; the Node-account
/// design's 4.3 and 6.3): the lane is in Go, so the core hands each answer that may mean the trust moved to the host,
/// which feeds its session's `NodeAccountTrustMonitor` as the Swift session's response observer did. One decision for
/// both shells (the Mac service's `ServiceNodeClient`, the iPhone's `IOSCoreNodeClient`).
public enum CoreNodeTrustSignals {
    public enum Action: Equatable, Sendable {
        /// Another Node's answer, or a status head that can't be read: nothing to do.
        case ignore
        /// A 401, a `403 device-removed`, a delta page's `trustHeadChanged`: sync the chain now.
        case sync
        /// A status answer's trust head: sync when it isn't this device's.
        case compare(NodeSyncTrustHead)
    }

    /// The action for `signal` on a device whose membership names the Node `membershipNodeID` (nil: none).
    public static func action(for signal: CoreAPIV1.NodeTrustSignal, membershipNodeID: String?) -> Action {
        guard let membershipNodeID, membershipNodeID.lowercased() == signal.nodeID.lowercased() else { return .ignore }
        switch signal.reason {
        case .statusHead:
            guard let digest = signal.commitDigest, let epoch = signal.epoch, let revision = signal.revision,
                  let head = try? NodeSyncTrustHead(commitDigest: digest, epoch: epoch, revision: revision)
            else { return .ignore }
            return .compare(head)
        case .unauthorized, .deviceRemoved, .trustHeadChanged:
            return .sync
        }
    }

    /// Applies `action` to the session's monitor.
    public static func apply(_ action: Action, to monitor: NodeAccountTrustMonitor) {
        switch action {
        case .ignore: return
        case .sync: monitor.observeLaneAnswer(statusHead: nil)
        case .compare(let head): monitor.observeLaneAnswer(statusHead: head)
        }
    }
}
