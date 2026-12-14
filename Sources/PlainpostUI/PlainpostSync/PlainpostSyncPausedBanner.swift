import PlainpostAccountRuntime
import SwiftUI

/// What the banner says for a pause or a suspension; nil otherwise. Grace shows only in Settings.
struct PlainpostSyncPausedBannerContent: Equatable {
    let title: String
    let detail: String
    let renew: PlainpostSyncBillingAction
    /// A pause's way out is renewing or erasing. A suspension's is support, and Settings says so.
    let offersErase: Bool

    init?(notice: PlainpostSyncLapseNotice?, renew: PlainpostSyncBillingAction = .none) {
        switch notice {
        case .paused(let erasesAt):
            title = PlainpostSyncCopy.paused
            detail = PlainpostSyncCopy.pausedDetail(erasesAt: erasesAt)
            self.renew = renew
            offersErase = true
        case .suspended:
            title = PlainpostSyncCopy.suspendedBannerTitle
            detail = PlainpostSyncCopy.suspendedBannerDetail
            self.renew = .none
            offersErase = false
        case .grace, nil:
            return nil
        }
    }
}

/// A free beta's end, once announced, with no price. It offers only what billing offers.
struct PlainpostSyncBetaBannerContent: Equatable {
    let detail: String
    let offersPlan: Bool

    init?(endsAt: Date?, billing: HostedBilling?) {
        guard let endsAt, let billing, !billing.sources.contains(where: { $0.isHosted && $0.isLive }) else { return nil }
        detail = PlainpostSyncCopy.betaEnding(endsAt)
        offersPlan = billing.offered
    }
}

/// "Plainpost Sync is paused" above the mail: what happens next and what can be done. It goes away
/// for this launch when closed; mail stays usable under it.
struct PlainpostSyncPausedBanner: View {
    @ObservedObject var model: PlainpostSyncModel

    /// The launch read is the model's `resumeIfNeeded`: a task here never ran with no banner showing.
    var body: some View {
        banner
    }

    @ViewBuilder
    private var banner: some View {
        if let beta = model.betaEndingBanner {
            PlainpostNotice(
                .neutral, message: beta.detail, systemImage: "calendar", style: .strip,
                dismiss: { model.dismissPausedBanner() }, dismissLabel: PlainpostSyncCopy.dismissBanner,
                dismissIdentifier: "plainpost-sync.beta-banner.dismiss"
            ) {
                if beta.offersPlan {
                    Button(PlainpostSyncCopy.choosePlan) { Task { await model.perform(model.renewAction) } }
                        .buttonStyle(.plainpost(.secondary, size: .small))
                        .accessibilityIdentifier("plainpost-sync.beta-banner.choose-plan")
                }
            }
            .accessibilityIdentifier("plainpost-sync.beta-banner")
        } else if let content = model.pausedBanner {
            PlainpostNotice(
                .warning, title: content.title, message: content.detail, systemImage: "pause.circle.fill", style: .strip,
                actionsPlacement: .below, dismiss: { model.dismissPausedBanner() },
                dismissLabel: PlainpostSyncCopy.dismissBanner, dismissIdentifier: "plainpost-sync.paused-banner.dismiss"
            ) {
                Group {
                    PlainpostSyncBillingActionRow(model: model, action: content.renew, label: PlainpostSyncCopy.renew, identifier: "plainpost-sync.paused-banner.renew")
                    if content.offersErase {
                        Button(PlainpostSyncCopy.eraseConfirm) { model.eraseFromBanner() }
                            .accessibilityIdentifier("plainpost-sync.paused-banner.erase")
                    } else {
                        Link(PlainpostSyncCopy.emailSupport, destination: PlainpostSyncCopy.supportEmailURL)
                            .accessibilityIdentifier("plainpost-sync.paused-banner.email-support")
                        Button(PlainpostSyncCopy.openSettings) { model.requestSettings() }
                            .accessibilityIdentifier("plainpost-sync.paused-banner.settings")
                    }
                }
                .buttonStyle(.plainpost(.secondary, size: .small))
            }
            .accessibilityIdentifier("plainpost-sync.paused-banner")
        }
    }
}
