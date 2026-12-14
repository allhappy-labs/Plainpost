import Foundation
import os
import PlainpostAccountProtocol
import PlainpostNotificationAvatar
import UserNotifications

/// Why a push kept the generic alert: fixed reason labels only, never mail, keys, or tokens.
private let notificationServiceLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "notification-service")

/// The service extension is deliberately a local-only adapter. It does not
/// own an App Attest key, make network requests, or access mail storage. The
/// sender's photo comes from the avatar cache the app fills in the App Group
/// (contact photos, site icons), else it draws the sender's monogram.
final class NotificationService: UNNotificationServiceExtension {
    private var completionGate: NotificationCompletionGate<UNNotificationContent>?
    private var bestAttemptContent: UNMutableNotificationContent?

    override func didReceive(_ request: UNNotificationRequest, withContentHandler contentHandler: @escaping (UNNotificationContent) -> Void) {
        let gate = NotificationCompletionGate<UNNotificationContent>(contentHandler)
        completionGate = gate
        guard let content = request.content.mutableCopy() as? UNMutableNotificationContent else {
            notificationServiceLogger.error("Kept the push as sent: its content isn't mutable")
            deliver(request.content)
            return
        }
        bestAttemptContent = content
        // New mail sounds like any other alert: the producer's sound, or the default one.
        if content.sound == nil { content.sound = .default }
        guard let presentation = applyPresentation(to: content, userInfo: request.content.userInfo),
              let sender = Self.sender(of: presentation) else {
            deliver(content)
            return
        }
        // New mail from a named sender goes as a communication notification: the sender's
        // photo in place of the app icon. Refused (no entitlement), it goes as it was.
        CommunicationNotification.update(content, sender: sender, conversationIdentifier: presentation.threadIdentifier) { updated in
            _ = gate.finish(updated)
        }
    }

    /// Who the photo shows, with it: only when the presentation names the sender (Rich, or
    /// Sender and Subject; never a generic or hidden preview, never quiet mail). Site icons
    /// only while the app's Load Site Icons is on (the cache carries the setting).
    private static func sender(of presentation: NotificationPresentation) -> NotificationSender? {
        guard let address = presentation.senderAddress, let name = presentation.senderName else { return nil }
        return NotificationSender(name: name, address: address)
            .withAvatar(from: NotificationAvatarCache.shared(), includeSiteIcons: true)
    }

    override func serviceExtensionTimeWillExpire() {
        notificationServiceLogger.notice("Ran out of time: delivering the best attempt")
        if let bestAttemptContent { deliver(bestAttemptContent) }
    }

    private func deliver(_ content: UNNotificationContent) {
        let gate = completionGate
        completionGate = nil
        _ = gate?.finish(content)
    }

    /// The presentation applied, or nil when the push keeps its generic alert.
    private func applyPresentation(to content: UNMutableNotificationContent, userInfo: [AnyHashable: Any]) -> NotificationPresentation? {
        // What this iPhone's Node accounts saved for the extension (Batch 7; #76): one context per membership whose
        // Sync Node pushes here, each for every mailbox of its Node; the push's envelope names which. Without one
        // every push keeps the Node's generic alert.
        let accessGroup = Bundle.main.object(forInfoDictionaryKey: "PLAINPOST_NOTIFICATION_KEYCHAIN_GROUP") as? String
        let context: NotificationServicePresentation.Context
        switch NotificationServicePresentation.loadSharedContext(store: NotificationSharedKeychainStore(accessGroup: accessGroup), userInfo: userInfo) {
        case let .success(loaded):
            context = loaded
            if loaded.mailFilterUnreadable {
                notificationServiceLogger.error("The new-mail filter didn't read: every new mail alerts")
            }
        case let .failure(reason):
            notificationServiceLogger.notice("Kept the generic alert: \(reason.rawValue, privacy: .public)")
            return nil
        }
        let outcome = NotificationServicePresentation.evaluate(userInfo: userInfo, context: context)
        guard case let .presented(presentation) = outcome else {
            let reason = outcome.fallbackReason ?? .threw
            notificationServiceLogger.notice("Kept the generic alert: \(reason.rawValue, privacy: .public) policy=\(context.policy.rawValue, privacy: .public)")
            // Invalid envelopes retain the producer's fixed generic alert.
            // Only an authenticated Off policy is allowed to blank it.
            if NotificationServicePresentation.shouldSuppressFallback(policy: context.policy) {
                suppressFallback(on: content)
            }
            return nil
        }
        notificationServiceLogger.debug("Opened the envelope: policy=\(context.policy.rawValue, privacy: .public) quiet=\(presentation.isQuiet, privacy: .public)")
        if let title = presentation.title { content.title = title }
        if let subtitle = presentation.subtitle { content.subtitle = subtitle }
        content.body = presentation.body
        // The other accounts' part of the app's count plus the Node's own badge (its unread inbox
        // conversations), or the app's count plus this new mail from a Node that can't stand for a
        // part, until the app counts again (`NotificationBadgeLedger`).
        let ledger = NotificationBadgeLedger(store: NotificationSharedKeychainStore(accessGroup: accessGroup))
        content.badge = ledger.badge(
            forCategory: presentation.categoryIdentifier, nodeID: context.badgeNodeID, nodeBadge: presentation.badge?.intValue
        ).map { NSNumber(value: $0) }
        if let thread = presentation.threadIdentifier { content.threadIdentifier = thread }
        if let category = presentation.categoryIdentifier { content.categoryIdentifier = category }
        if let deepLink = presentation.deepLinkToken {
            var updated = content.userInfo
            updated["plainpost.deepLinkToken"] = deepLink
            content.userInfo = updated
        }
        if presentation.isQuiet {
            // Filtered mail goes to Notification Center with its real text, without a
            // sound or lighting the screen: iOS won't let the extension hide a push.
            content.sound = nil
            content.interruptionLevel = .passive
            content.relevanceScore = 0
        }
        return presentation
    }

    /// Blanks an alert the authenticated Off policy silences (iOS may still show the push's
    /// generic text: hiding it needs Apple's filtering entitlement).
    private func suppressFallback(on content: UNMutableNotificationContent) {
        content.title = ""
        content.subtitle = ""
        content.body = ""
        content.badge = nil
        content.sound = nil
        content.threadIdentifier = ""
        content.categoryIdentifier = ""
        var userInfo = content.userInfo
        userInfo.removeValue(forKey: "plainpost.envelope")
        userInfo.removeValue(forKey: "plainpost.deepLinkToken")
        userInfo.removeValue(forKey: "envelope")
        content.userInfo = userInfo
    }
}
