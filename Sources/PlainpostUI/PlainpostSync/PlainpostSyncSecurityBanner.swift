import PlainpostServiceIPC
import SwiftUI
#if canImport(UserNotifications)
import UserNotifications
#endif

/// What a device must be told about its account's trust, above the mail, on every device: Settings
/// alone is a page nobody may open, and nothing delays a recovery key's use.
struct PlainpostSyncSecurityBannerContent: Equatable {
    enum Kind: Equatable { case finishRecovery, notices, replaceKey, membershipMissing }
    let kind: Kind
    let title: String
    let lines: [String]

    @MainActor
    init?(state: PlainpostNodeAccountState?, pendingRecovery: Bool, replaceDismissed: Bool) {
        if pendingRecovery {
            kind = .finishRecovery
            title = PlainpostSyncCopy.useRecoveryKeyPendingTitle
            lines = [PlainpostSyncCopy.useRecoveryKeyPendingMessage]
        } else if state?.membership == PlainpostNodeAccountState.Membership.none, state?.membershipMissing == true {
            // The accounts were kept, not released: say so above the mail, not only in Settings.
            kind = .membershipMissing
            title = NodeAccountCopy.membershipMissingTitle(device: NodeAccountCopy.thisDevice, wording: .current)
            lines = [NodeAccountCopy.membershipMissingDetail(device: NodeAccountCopy.thisDevice, wording: .current)]
        } else if let notices = state?.notices, !notices.isEmpty {
            kind = .notices
            title = PlainpostSyncCopy.securityBannerTitle
            lines = notices.map(NodeAccountCopy.notice)
        } else if state?.recoveryKeyMadeByRemovedDevice == true, !replaceDismissed {
            kind = .replaceKey
            title = PlainpostSyncCopy.securityBannerReplaceTitle
            lines = [PlainpostSyncCopy.recoveryKeyMadeByRemovedDevice]
        } else {
            return nil
        }
    }
}

/// The system's own alert, where the app may post one: the Mac has no push, and an iPhone's push may
/// be off. Nothing here is needed for the banner.
public enum PlainpostSyncSecurityAlert {
    public static func post(_ text: String) {
        #if canImport(UserNotifications)
        guard Bundle.main.bundleURL.pathExtension == "app" else { return }
        let content = UNMutableNotificationContent()
        content.title = PlainpostSyncCopy.securityBannerTitle
        content.body = text
        content.sound = .default
        content.categoryIdentifier = "PLAINPOST_SERVICE"
        // A stable identifier (`hashValue` is seeded per process): the same alert replaces itself, never stacks.
        let request = UNNotificationRequest(identifier: "plainpost-security-\(stableIdentifier(text))", content: content, trigger: nil)
        UNUserNotificationCenter.current().add(request)
        #endif
    }

    /// FNV-1a over the text's UTF-8, in hex: the same across launches.
    static func stableIdentifier(_ text: String) -> String {
        var hash: UInt64 = 0xcbf2_9ce4_8422_2325
        for byte in text.utf8 { hash = (hash ^ UInt64(byte)) &* 0x0000_0100_0000_01b3 }
        return String(hash, radix: 16)
    }
}

struct PlainpostSyncSecurityBanner: View {
    @ObservedObject var page: NodeAccountPageModel
    let openSettings: @MainActor () -> Void
    @State private var replaceDismissed = false

    var body: some View {
        if let content = PlainpostSyncSecurityBannerContent(state: page.state, pendingRecovery: page.pendingRecoveryPrompt, replaceDismissed: replaceDismissed) {
            PlainpostNotice(
                .warning, title: content.title, message: content.lines.joined(separator: "\n"),
                systemImage: "exclamationmark.shield.fill", style: .strip, actionsPlacement: .below
            ) {
                Group {
                    switch content.kind {
                    case .finishRecovery:
                        Button(PlainpostSyncCopy.useRecoveryKeyFinish) { Task { await page.finishPendingRecovery() } }
                            .accessibilityIdentifier("plainpost-sync.security-banner.finish")
                        Button(PlainpostSyncCopy.cancel) { page.cancelPendingRecovery() }
                            .accessibilityIdentifier("plainpost-sync.security-banner.cancel")
                    case .notices:
                        Button(PlainpostSyncCopy.openSettings, action: openSettings)
                            .accessibilityIdentifier("plainpost-sync.security-banner.settings")
                        Button(PlainpostSyncCopy.securityBannerSeen) { Task { await page.acknowledgeNotices() } }
                            .accessibilityIdentifier("plainpost-sync.security-banner.seen")
                    case .membershipMissing:
                        Button(PlainpostSyncCopy.openSettings, action: openSettings)
                            .accessibilityIdentifier("plainpost-sync.security-banner.settings")
                    case .replaceKey:
                        Button(PlainpostSyncCopy.openSettings, action: openSettings)
                            .accessibilityIdentifier("plainpost-sync.security-banner.settings")
                        Button(PlainpostSyncCopy.securityBannerLater) { replaceDismissed = true }
                            .accessibilityIdentifier("plainpost-sync.security-banner.later")
                    }
                }
                .buttonStyle(.plainpost(.secondary, size: .small))
            }
            .accessibilityIdentifier("plainpost-sync.security-banner")
        }
    }
}
