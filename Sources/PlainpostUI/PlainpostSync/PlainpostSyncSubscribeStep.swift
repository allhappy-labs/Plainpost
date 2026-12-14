import PlainpostAccountProtocol
import PlainpostAccountRuntime
import SwiftUI

/// Choose a plan. Only billing's offer reaches it. iPhone lists what StoreKit prices, and buys in
/// the app; the Mac opens the web merchant, which shows its own price and has no link on iPhone
/// (§8.3).
struct PlainpostSyncSubscribeStep: View {
    @ObservedObject var model: PlainpostSyncModel

    private var plans: [String] { model.billing?.products.filter { $0.hasPrefix("hosted_") } ?? [] }

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            SheetHeader(title: PlainpostSyncCopy.subscribeTitle, identifier: "plainpost-sync.subscribe.title")
            ForEach(plans, id: \.self) { product in
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                    // No price, no buying (3.1.2): iPhone waits for StoreKit's (apps review M7).
                    Button(PlainpostSyncCopy.planName(product)) { Task { await model.buy(product: product) } }
                        .buttonStyle(.plainpost(.secondary))
                        .disabled(model.purchasing || !model.canBuy(product))
                        .accessibilityIdentifier("plainpost-sync.subscribe.\(product)")
                    if let offer = model.offers.first(where: { $0.product == product }) {
                        Text(PlainpostSyncCopy.offerLine(offer)).font(PlainpostTokens.Typography.callout).foregroundStyle(.secondary)
                    }
                }
            }
            if !plans.isEmpty, !plans.contains(where: model.canBuy), model.purchaseMessage == nil {
                Text(PlainpostSyncCopy.pricesUnavailable).font(PlainpostTokens.Typography.callout)
                    .accessibilityIdentifier("plainpost-sync.subscribe.no-prices")
            }
            // The Mac's checkout shows its own price; a trial only when Central says it gives one.
            if model.platform == .macos, let trial = PlainpostSyncCopy.webTrialLine(model.billing) {
                Text(trial).font(PlainpostTokens.Typography.callout).foregroundStyle(.secondary)
                    .accessibilityIdentifier("plainpost-sync.subscribe.trial")
            }
            if let message = model.purchaseMessage {
                Text(message).font(PlainpostTokens.Typography.callout)
                    .accessibilityIdentifier("plainpost-sync.subscribe.message")
                if message == PlainpostSyncCopy.purchaseElsewhere {
                    PlainpostSyncBillingActionRow(model: model, action: .manageSubscriptions, label: PlainpostSyncCopy.manage, identifier: "plainpost-sync.subscribe.manage")
                }
            }
            #if os(iOS)
            Button(PlainpostSyncCopy.restorePurchases) { Task { await model.restorePurchases() } }
                .buttonStyle(.plainpost(.secondary))
                .disabled(model.purchasing)
                .accessibilityIdentifier("plainpost-sync.subscribe.restore")
            #endif
            Text(PlainpostSyncCopy.autoRenewStatement(platform: model.platform)).font(PlainpostTokens.Typography.footnote).foregroundStyle(.secondary)
            HStack(spacing: PlainpostTokens.Spacing.m) {
                Link(PlainpostSyncCopy.termsLabel, destination: PlainpostSyncCopy.termsURL)
                Link(PlainpostSyncCopy.privacyLabel, destination: PlainpostSyncCopy.privacyURL)
            }
            .font(PlainpostTokens.Typography.footnote)
        }
    }
}
