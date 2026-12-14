import Foundation
import PlainpostAccountRuntime

public enum PlainpostSyncRoute: Equatable, Sendable {
    case signIn, invite, provision(newRequest: Bool), waitForTenant(id: String), genesis(SyncNodeBootstrapProfile)
    case resumeGenesis, link, search, warningEmail, recoveryKey, accounts, ready, secondDevice, startOverScheduled(erasesAt: Date), failed(retryable: Bool), suspended, paused(erasesAt: Date?), erasing(tenantID: String?)
    /// There is no tenant to follow and the person didn't tap Turn on: only they start one.
    case turnOn
    /// Sign-up is open, nothing has been bought, and billing has something to offer.
    case subscribe
}

/// Picks the next Plainpost Sync screen from what Central says and what this device holds. First match wins.
/// `turnOnTapped`: the person asked for this step (Turn on, an invite, Try again); never at a launch
/// or a foreground, so only they ever create a tenant.
public enum PlainpostSyncRouter {
    public static func next(status: HostedStatus, localNodeID: String?, genesisPending: Bool, linked: Bool?, journal: PlainpostSyncJournal, turnOnTapped: Bool) -> PlainpostSyncRoute {
        let tenant = status.tenant
        // The device that started this turn-on and is still running it (as the model's founder).
        let founder = journal.started && journal.clientRequestID != nil
        if status.account == .inviteRequired { return .invite }
        if status.account == .none, status.billing?.offered == true, tenant == nil || tenant?.state == .erased, turnOnTapped { return .subscribe }
        if status.account == .erasing || tenant?.state == .erasing {
            return .erasing(tenantID: tenant?.id ?? journal.erasingTenantID)
        }
        if status.account == .suspended { return .suspended }
        // No turn-on step runs while paused; a member's mail keeps working (its banner says so).
        // An erased tenant has no date and nothing left to move.
        if status.account == .paused {
            return .paused(erasesAt: tenant == nil || tenant?.state == .erased ? nil : status.erasesAt)
        }
        // Genesis (here and below) may run at a launch: only to continue a turn-on the person
        // tapped (the founder: `started` with its `clientRequestID`, or a genesis this device
        // already sent), never to start one. Only a tap creates a tenant (`.turnOn`).
        if genesisPending { return .resumeGenesis }
        guard let tenant, tenant.state != .erased else { return turnOnTapped ? .provision(newRequest: tenant != nil) : .turnOn }
        if tenant.state == .failed { return .failed(retryable: tenant.failure?.retryable ?? false) }
        if tenant.state == .provisioning, tenant.bootstrap == nil { return .waitForTenant(id: tenant.id) }
        // Only the device that started this turn-on (its journal holds the request, still started) runs genesis; any
        // other device without a Node is a second device, and may start over (Rulings).
        if let bootstrap = tenant.bootstrap, localNodeID == nil {
            return founder ? .genesis(bootstrap) : .secondDevice
        }
        // Right after this device finishes genesis, Sync Control can still say provisioning (with the
        // bootstrap) until its next Watch or Refresh: this device is the founder, not a second device.
        if tenant.state == .provisioning, let localNodeID, localNodeID == tenant.nodeID { return .waitForTenant(id: tenant.id) }
        // This device started turning on Plainpost Sync but already belongs to another Node (your own
        // server): P1 never moves it, so the flow ends here instead of offering a second device.
        if founder, let localNodeID, localNodeID != tenant.nodeID {
            return .failed(retryable: false)
        }
        // A device is a member when its Node is this tenant's Node. Any other device, including one
        // whose tenant has not finished setting up, never provisions again: it offers to join.
        let isMember = localNodeID != nil && localNodeID == tenant.nodeID && tenant.state == .ready
        if !isMember {
            if tenant.state == .ready, let erasesAt = tenant.eraseScheduledAt { return .startOverScheduled(erasesAt: erasesAt) }
            return .secondDevice
        }
        if linked == false { return .link }
        if !journal.searchAnswered { return .search }
        // Asked once and skippable. Central with no sender sends no `email`, and the step hides.
        if !journal.warningEmailAsked, let email = status.email, email.state == .none || email.state == .pending { return .warningEmail }
        if !journal.recoveryKeyAsked { return .recoveryKey }
        if !journal.accountsOffered { return .accounts }
        return .ready
    }
}
