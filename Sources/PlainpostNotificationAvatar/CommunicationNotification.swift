import Foundation
import Intents
import UserNotifications
#if os(macOS)
import Security
#endif

/// The sender a new-mail notification shows with its photo, as Apple Mail's do: whoever sent the
/// mail, never set when the notification names no sender (a generic or hidden preview).
public struct NotificationSender: Equatable, Sendable {
    /// The display name, as the notification's title shows it.
    public let name: String
    /// The From address the photo is looked up by.
    public let address: String
    /// The photo (contact photo, site icon, or the drawn monogram); nil when none could be made.
    public let imageData: Data?

    public init(name: String, address: String, imageData: Data? = nil) {
        self.name = name
        self.address = address
        self.imageData = imageData
    }

    /// This sender with its photo, in the app's order: the cached contact photo for the exact
    /// address, else the cached site icon of its domain (only when `includeSiteIcons`), else
    /// the monogram the mail list draws for it.
    public func withAvatar(from cache: NotificationAvatarCache?, includeSiteIcons: Bool) -> NotificationSender {
        let cached = cache?.avatar(forSender: address, includeSiteIcons: includeSiteIcons)
        // A sender shown by its address has no name: the monogram humanizes the address then, as
        // the mail list does.
        let displayName = name.caseInsensitiveCompare(address) == .orderedSame ? nil : name
        let image = cached ?? SenderAvatarImage.monogramPNG(SenderMonogram(sender: address, displayName: displayName))
        return NotificationSender(name: name, address: address, imageData: image)
    }
}

/// Turns a notification into a communication notification: the system then shows the sender's
/// photo in place of the app icon (with a small app badge), on the iPhone and the Mac. Needs the
/// Communication Notifications capability and `INSendMessageIntent` in `NSUserActivityTypes`;
/// without them the system refuses and the notification goes as it was.
public enum CommunicationNotification {
    /// The incoming-message intent for `sender`. It carries no mail text: the donation feeds the
    /// system's suggestions, which need only who wrote. `conversationIdentifier` is opaque (the
    /// notification's thread group), never a mailbox or message ID.
    public static func intent(for sender: NotificationSender, conversationIdentifier: String?) -> INSendMessageIntent {
        let image = sender.imageData.map { INImage(imageData: $0) }
        let person = INPerson(
            personHandle: INPersonHandle(value: sender.address, type: .emailAddress),
            nameComponents: nil,
            displayName: sender.name,
            image: image,
            contactIdentifier: nil,
            customIdentifier: nil
        )
        let intent = INSendMessageIntent(
            recipients: nil,
            outgoingMessageType: .outgoingMessageText,
            content: nil,
            speakableGroupName: nil,
            conversationIdentifier: conversationIdentifier,
            serviceName: nil,
            sender: person,
            attachments: nil
        )
#if !os(macOS)
        if let image { intent.setImage(image, forParameterNamed: \.sender) }
#endif
        return intent
    }

    /// The Info.plist key saying the build was signed with the Communication Notifications
    /// entitlement (`PLAINPOST_NOTIFICATION_AVATARS_ENTITLED`, iPhone app and extension).
    public static let entitledInfoKey = "PlainpostCommunicationNotifications"

    /// Whether this process may send communication notifications. The Mac reads its own
    /// entitlement; an iPhone process can't, so its Info.plist says how it was signed (the
    /// simulator always carries the entitlement: ad hoc signing needs no profile).
    public static var isEntitled: Bool {
#if os(macOS)
        guard let task = SecTaskCreateFromSelf(nil),
              let value = SecTaskCopyValueForEntitlement(task, "com.apple.developer.usernotifications.communication" as CFString, nil)
        else { return false }
        return (value as? Bool) == true
#elseif targetEnvironment(simulator)
        return true
#else
        return (Bundle.main.object(forInfoDictionaryKey: entitledInfoKey) as? String) == "YES"
#endif
    }

    /// `content` as a communication notification from `sender`, the intent donated as an
    /// incoming interaction. `content` unchanged, and nothing donated, when the process isn't
    /// entitled (`isEntitled`) or the system refuses the update.
    public static func updating(
        _ content: UNNotificationContent, sender: NotificationSender, conversationIdentifier: String?,
        entitled: Bool = isEntitled
    ) async -> UNNotificationContent {
        guard entitled else { return content }
        let intent = intent(for: sender, conversationIdentifier: conversationIdentifier)
        guard let updated = try? content.updating(from: intent) else { return content }
        try? await incomingInteraction(intent).donate()
        return updated
    }

    /// `updating`, for a caller with a completion handler (the notification service
    /// extension): `completion` gets the updated content, or `content` when not entitled or refused.
    public static func update(
        _ content: UNNotificationContent, sender: NotificationSender, conversationIdentifier: String?,
        entitled: Bool = isEntitled,
        completion: @escaping @Sendable (UNNotificationContent) -> Void
    ) {
        let intent = intent(for: sender, conversationIdentifier: conversationIdentifier)
        guard entitled, let updated = try? content.updating(from: intent) else {
            completion(content)
            return
        }
        // The donation's callback may come on any queue; the content is only passed on.
        let pending = UncheckedSendable(updated)
        incomingInteraction(intent).donate { _ in completion(pending.value) }
    }

    private static func incomingInteraction(_ intent: INSendMessageIntent) -> INInteraction {
        let interaction = INInteraction(intent: intent, response: nil)
        interaction.direction = .incoming
        return interaction
    }
}

private struct UncheckedSendable<Value>: @unchecked Sendable {
    let value: Value
    init(_ value: Value) { self.value = value }
}
