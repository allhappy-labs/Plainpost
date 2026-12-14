import Foundation
import PlainpostCore

/// What the Sync Node page says first, on both platforms: an icon, a title, a few lines of
/// detail and the actions that move the state on. A pure value read from the Node-account
/// page's state (`SyncNodeOverview(nodeAccount:)`), so every state the page can be in is
/// unit tested.
struct SyncNodeOverview: Equatable {
    enum State: Equatable {
        case loading
        case notSetUp
        case connecting
        case connected
        case unreachable
        case notReady
        case failed
        /// In the chain, but no session on this device (§6.5).
        case joinAvailable
        /// The verified chain removed this device.
        case removed
        /// The Node serves an older head than this device holds.
        case rollbackDetected
        /// Your own server no longer knows this device: it was reset, or replaced.
        case notKnown
        /// Node-backed accounts kept, but this device's membership is gone: nothing was released.
        case membershipMissing
    }

    enum Tint: Equatable {
        case positive
        case attention
        case failure
        case neutral
    }

    enum Action: Hashable {
        case tryAgain
        case retry
        case setUpSyncNode
        case joinWithCode
        case connectThisDevice
        case sendAgain
        /// A hosted Node with no membership here: Turn on Plainpost Sync (where it's offered).
        case turnOnPlainpostSync
        /// Your own server no longer knows this device: a new Server Setup file sets it up again.
        case setUpAgain
        /// This device stops using its server, here alone.
        case stopUsingServer
        /// The membership is gone but this device's own verified chain still admits it: rebuild it.
        case reconnectThisDevice

        var title: String {
            switch self {
            case .tryAgain: "Try Again"
            case .retry: "Retry"
            case .setUpSyncNode: "Set Up Your Own Server…"
            case .joinWithCode: "Join with a Code…"
            case .connectThisDevice:
                #if os(macOS)
                "Connect This Mac…"
                #else
                "Connect This iPhone…"
                #endif
            case .sendAgain: "Send Again"
            case .turnOnPlainpostSync: PlainpostSyncCopy.turnOn
            case .setUpAgain: "Set Up Again…"
            case .stopUsingServer: NodeAccountCopy.stopUsingButton
            case .reconnectThisDevice:
                #if os(macOS)
                "Reconnect This Mac"
                #else
                "Reconnect This iPhone"
                #endif
            }
        }

        var accessibilityIdentifier: String {
            switch self {
            case .tryAgain: "sync-node.overview.try-again"
            case .retry: "sync-node-retry"
            case .setUpSyncNode: "sync-node.overview.set-up"
            case .joinWithCode: "sync-node.overview.join-with-code"
            case .connectThisDevice: "sync-node.overview.connect-this-device"
            case .sendAgain: "sync-node.overview.send-again"
            case .turnOnPlainpostSync: "plainpost-sync.overview.turn-on"
            case .setUpAgain: "sync-node.overview.set-up-again"
            case .stopUsingServer: "sync-node.overview.stop-using"
            case .reconnectThisDevice: "sync-node.overview.reconnect"
            }
        }
    }

    var state: State
    var title: String
    var detail: [String] = []
    var tint: Tint = .neutral
    var symbol: String
    var actions: [Action] = []
    var showsProgress = false
    /// A check is running, so its actions wait.
    var actionsDisabled = false

    static var explanation: String { explanation(for: .current) }

    static func explanation(for wording: NodeWording) -> String {
        wording.isHosted ? PlainpostSyncCopy.explainer : "Your own server keeps mail synced while your devices are off."
    }
    static let unreachableDetail = "Make sure it’s running and online."

    init(
        state: State,
        title: String,
        detail: [String] = [],
        tint: Tint = .neutral,
        symbol: String,
        actions: [Action] = [],
        showsProgress: Bool = false,
        actionsDisabled: Bool = false
    ) {
        self.state = state
        self.title = title
        self.detail = detail
        self.tint = tint
        self.symbol = symbol
        self.actions = actions
        self.showsProgress = showsProgress
        self.actionsDisabled = actionsDisabled
    }

    /// A page with no Node-account model (previews and tests).
    static var noSyncNode: SyncNodeOverview { noSyncNode(for: .current) }

    static func noSyncNode(for wording: NodeWording) -> SyncNodeOverview {
        SyncNodeOverview(state: .notSetUp, title: wording.isHosted ? PlainpostSyncCopy.notOnTitle : "Not Set Up", detail: [explanation(for: wording)], symbol: "server.rack")
    }
}
