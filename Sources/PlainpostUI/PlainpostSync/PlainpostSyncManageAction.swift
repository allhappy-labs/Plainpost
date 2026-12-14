import PlainpostAccountProtocol
import PlainpostAccountRuntime
#if os(iOS)
import StoreKit
#endif
import SwiftUI

/// What Renew, Update payment or Manage does, by platform and by where the money comes from (P3-6
/// Task 3). iPhone has no way to a web purchase: the routes that answer one are macOS only, and a
/// web-paying person there reads plain text (§8.3, index C9). No billing is nothing at all.
public enum PlainpostSyncBillingAction: Equatable, Sendable {
    case none
    case manageSubscriptions
    case purchase
    case portal
    case checkout
    case text(String)

    public static func action(platform: AccountPlatform, billing: HostedBilling?, pausesAt: Date? = nil) -> PlainpostSyncBillingAction {
        guard let billing else { return .none }
        let hosted = billing.sources.filter(\.isHosted)
        let live = hosted.filter(\.isLive)
        let buy: PlainpostSyncBillingAction = billing.offered ? (platform == .macos ? .checkout : .purchase) : .none
        switch platform {
        case .macos:
            if live.contains(where: { $0.kind == .web }) { return .portal }
            if live.contains(where: { $0.kind == .apple }) { return .text(PlainpostSyncCopy.appleRenewalOnMac) }
            return buy
        default:
            if live.contains(where: { $0.kind == .apple }) { return .manageSubscriptions }
            // Only a renewal Central says failed is "couldn't renew"; a healthy one needs nothing
            // here, and iPhone has no route to it (apps review I2).
            if live.contains(where: { $0.kind == .web && $0.state == .grace }) { return .text(PlainpostSyncCopy.webRenewalOnIPhone(until: pausesAt)) }
            if live.contains(where: { $0.kind == .web }) { return .none }
            return buy
        }
    }
}

public extension PlainpostSyncBillingAction {
    /// Settings' Manage, beside what was bought. Paying twice with one of the two on the web, of
    /// any product: the Mac's portal reaches it, and iPhone says where, as text (apps review I3).
    static func manageActions(platform: AccountPlatform, billing: HostedBilling?, pausesAt: Date? = nil) -> [PlainpostSyncBillingAction] {
        let base = action(platform: platform, billing: billing, pausesAt: pausesAt)
        guard let billing, billing.payingTwice, billing.sources.contains(where: { $0.isLive && $0.kind == .web }) else { return [base] }
        switch platform {
        case .macos: return [.portal]
        default: return [base, .text(PlainpostSyncCopy.payingTwiceOnIPhone)].filter { $0 != .none }
        }
    }

    /// The push add-on on your own server: the Mac's only, once it's on offer. iPhone never (§8.3).
    static func addOnProduct(platform: AccountPlatform, billing: HostedBilling?) -> String? {
        guard platform == .macos, let billing, billing.offered else { return nil }
        return billing.products.first { $0.hasPrefix("push_") }
    }
}

/// A row that does the action, or says it, or isn't there.
struct PlainpostSyncBillingActionRow: View {
    @ObservedObject var model: PlainpostSyncModel
    let action: PlainpostSyncBillingAction
    let label: String
    let identifier: String

    var body: some View {
        Group {
            switch action {
            case .none:
                EmptyView()
            case .text(let text):
                Text(text).foregroundStyle(.secondary)
            default:
                Button(label) { Task { await model.perform(action) } }
            }
        }
        .accessibilityIdentifier(identifier)
        #if os(iOS)
        .manageSubscriptionsSheet(isPresented: $model.showingManageSubscriptions)
        #endif
    }
}
