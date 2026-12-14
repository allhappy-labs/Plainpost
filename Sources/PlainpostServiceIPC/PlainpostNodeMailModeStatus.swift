import Foundation
import PlainpostXPCObjC

/// The service's Sync Node mail-mode state as the app renders it. It carries
/// no credential, identity, address or path: only a state and two counts.
public struct PlainpostNodeMailModeStatus: Equatable, Sendable, Codable, CustomStringConvertible {
    public enum State: String, Codable, Sendable, CaseIterable {
        /// No account on this Mac is Node-backed.
        case noNode = "no_node"
        case connected
        /// "Sync Node unavailable — connected directly": Node-backed accounts
        /// sync with their providers until the Node is reachable again.
        case connectedDirectly = "connected_directly"
        /// The Node does not serve the mail-mode routes: "Update your Sync Node".
        case updateRequired = "update_required"
        /// The Node answered `unauthorized`; the app shows "Reconnect Sync Node".
        case reconnectRequired = "reconnect_required"
        /// The Node refuses this device's signed requests because the device clock is more than 4 minutes off its
        /// own (the core's `clockWrong`, ENG-4): reconnecting can't help, correcting the date and time does.
        case clockWrong = "clock_wrong"
        /// The Node serves no client at this app's protocol level (the core's `appUpdateRequired`, the version
        /// handshake): the person has to update Plainpost. Mail stays on the Node meanwhile.
        case appUpdateRequired = "app_update_required"
    }

    /// Upper bound for either count on the wire.
    public static let maximumCount = 1_000_000

    public let state: State
    public let nodeBackedAccountCount: Int
    /// Node-backed mail changes not yet confirmed by the Node or the
    /// provider (queued, in flight, admitted or uncertain).
    public let waitingIntentCount: Int

    public init(state: State, nodeBackedAccountCount: Int, waitingIntentCount: Int) {
        self.state = state
        self.nodeBackedAccountCount = min(max(0, nodeBackedAccountCount), Self.maximumCount)
        self.waitingIntentCount = min(max(0, waitingIntentCount), Self.maximumCount)
    }

    public static let noNode = PlainpostNodeMailModeStatus(state: .noNode, nodeBackedAccountCount: 0, waitingIntentCount: 0)

    public var description: String {
        "PlainpostNodeMailModeStatus(state: \(state.rawValue), nodeBackedAccountCount: \(nodeBackedAccountCount), waitingIntentCount: \(waitingIntentCount))"
    }
}
