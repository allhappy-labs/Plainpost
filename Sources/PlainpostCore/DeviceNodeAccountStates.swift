/// How each Sync Node account is syncing on a device, as its account rows say it. The
/// iPhone's in-app mirror and the Mac's service mirror answer it the same way.
public enum DeviceNodeAccountStates {
    /// Every account in Node mode, `.ready` or `.unreachable` as the mirror reports, every
    /// Node-backed account (in Node mode or fallback) the Node's catalog no longer lists, and every
    /// one the Node names as unavailable. A Node that doesn't answer is what is said first: its
    /// last word on an account it couldn't serve may be stale.
    public static func states(
        sources: [AccountMailSource], reachable: Bool, unlisted: Set<AccountID>, unavailable: Set<AccountID> = []
    ) -> [AccountID: DeviceNodeAccountState] {
        let state: DeviceNodeAccountState = reachable ? .ready : .unreachable
        var states: [AccountID: DeviceNodeAccountState] = [:]
        for source in sources where source.kind == .nodeBacked {
            if unlisted.contains(source.accountID) {
                states[source.accountID] = .noLongerOnSyncNode
            } else if source.mode == .node {
                states[source.accountID] = reachable && unavailable.contains(source.accountID) ? .unavailableOnSyncNode : state
            }
        }
        return states
    }
}
