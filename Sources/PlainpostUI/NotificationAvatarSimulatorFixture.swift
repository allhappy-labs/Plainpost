#if DEBUG && os(iOS) && targetEnvironment(simulator)
import CryptoKit
import Foundation
import PlainpostAccountProtocol
import PlainpostNotificationAvatar
@preconcurrency import UserNotifications

/// Simulator-only check of the notification service extension's sender photo (issue #5), as the
/// push from a Sync Node reaches it: launched with `PLAINPOST_DEBUG_NOTIFICATION_AVATAR_FIXTURE=1`,
/// the app saves a test Node context (fixed test keys, never a real Node's) for the extension,
/// caches a contact photo for ada@example.test, and writes two pushes to its Documents folder
/// (`avatar-push-ada.apns`, the cached photo; `avatar-push-bob.apns`, the monogram) for
/// `xcrun simctl push`. The simulator may not run service extensions for such a push, so the app
/// also runs the extension's own steps on a copy of each (saved context, presentation, avatar,
/// intent) and posts the result as a local notification 8 and 16 seconds later.
/// It replaces this simulator's saved Node context; never built for a device.
public enum NotificationAvatarSimulatorFixture {
    public static func installIfRequested() {
        guard ProcessInfo.processInfo.environment["PLAINPOST_DEBUG_NOTIFICATION_AVATAR_FIXTURE"] == "1" else { return }
        do {
            try install()
        } catch {
            print("Notification avatar fixture failed: \(error)")
        }
    }

    private static func install() throws {
        let producerKey = try P256.Signing.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([3]))
        let recipientKey = try P256.KeyAgreement.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([2]))
        let recipient = try AccountDeviceID("20000000-0000-4000-8000-000000000002")
        let producer = try AccountDeviceID("30000000-0000-4000-8000-000000000003")
        let trustHead = Data(repeating: 1, count: 32)
        let record = try NotificationMailboxContextRecord(
            logicalMailboxID: NotificationMailboxContextRecord.anyMailbox,
            recipientAgreementPrivateKey: recipientKey.rawRepresentation,
            recipientDeviceID: recipient.rawValue, producerDeviceID: producer.rawValue,
            producerSigningPublicKey: producerKey.publicKey.x963Representation,
            assignmentGeneration: 1, trustEpoch: 1, trustRevision: 1, trustHead: trustHead, policy: .rich
        )
        let group = Bundle.main.object(forInfoDictionaryKey: "PLAINPOST_NOTIFICATION_KEYCHAIN_GROUP") as? String
        try NotificationSharedKeychainStore(accessGroup: group)
            .save(try JSONEncoder().encode(record), account: NotificationServicePresentation.nodeAccountContextAccount)

        if let photo = SenderAvatarImage.monogramPNG(SenderMonogram(sender: "x@github.com")) {
            NotificationAvatarCache.shared()?.syncContactPhotos([.init(address: "ada@example.test", imageData: photo)])
        }

        let documents = try FileManager.default.url(for: .documentDirectory, in: .userDomainMask, appropriateFor: nil, create: true)
        let seal: (String, String, String) throws -> Data = { name, sender, subject in try RichNotificationEnvelope.seal(
                recipientRoutingHandle: Data(repeating: 8, count: 32), recipientAgreementPublicKey: recipientKey.publicKey.x963Representation,
                recipientDeviceID: recipient, producerDeviceID: producer, logicalMailboxID: Data(repeating: 4, count: 32),
                trustEpoch: 1, trustRevision: 1, producerAssignmentGeneration: 1, trustHead: trustHead, policyVersion: 1,
                messageDigest: Data(repeating: 5, count: 32), replayID: Data((0..<32).map { _ in UInt8.random(in: 1...255) }),
                collapseDigest: Data(repeating: 6, count: 32),
                mailboxToken: "mailbox", threadToken: "thread-\(name)", messageToken: "message-\(name)",
                sender: sender, subject: subject, preview: "Sent from the avatar fixture.", badge: 1,
                kind: .newMail, hints: .init(accountAddress: "me@example.test", fromAddress: SenderMonogram.address(from: sender)),
                producerSigningPublicKey: producerKey.publicKey.x963Representation,
                sign: { try producerKey.signature(for: $0).rawRepresentation }
            )
        }
        for (index, (name, sender, subject)) in [
            ("ada", "Ada Lovelace <ada@example.test>", "Notes on the engine"),
            ("bob", "Bob Stone <bob@example.test>", "Lunch on Friday?"),
        ].enumerated() {
            let wire = try seal(name, sender, subject)
            let payload: [String: Any] = [
                "Simulator Target Bundle": Bundle.main.bundleIdentifier ?? "",
                "aps": ["alert": ["body": "New mail is available."], "mutable-content": 1, "sound": "default"],
                "plainpost.envelope": AccountWireCodec.encodeBase64URL(wire),
            ]
            try JSONSerialization.data(withJSONObject: payload, options: [.prettyPrinted])
                .write(to: documents.appendingPathComponent("avatar-push-\(name).apns"), options: .atomic)
            let copy: [AnyHashable: Any] = ["plainpost.envelope": AccountWireCodec.encodeBase64URL(try seal(name, sender, subject))]
            postAsTheExtensionWould(copy, keychainGroup: group, identifier: "avatar-fixture-\(name)", delay: Double(8 * (index + 1)))
        }
        print("Notification avatar fixture installed in \(documents.path)")
    }

    /// NotificationService.didReceive's steps, in the app, posted as a local notification.
    private static func postAsTheExtensionWould(_ userInfo: [AnyHashable: Any], keychainGroup: String?, identifier: String, delay: TimeInterval) {
        guard case let .success(context) = NotificationServicePresentation.loadSharedContext(store: NotificationSharedKeychainStore(accessGroup: keychainGroup)),
              case let .presented(presentation) = NotificationServicePresentation.evaluate(userInfo: userInfo, context: context),
              let address = presentation.senderAddress, let name = presentation.senderName else {
            print("Notification avatar fixture: the presentation named no sender")
            return
        }
        let content = UNMutableNotificationContent()
        content.title = presentation.title ?? ""
        content.body = presentation.body
        content.sound = .default
        if let thread = presentation.threadIdentifier { content.threadIdentifier = thread }
        let sender = NotificationSender(name: name, address: address)
            .withAvatar(from: NotificationAvatarCache.shared(), includeSiteIcons: true)
        CommunicationNotification.update(content, sender: sender, conversationIdentifier: presentation.threadIdentifier) { updated in
            let request = UNNotificationRequest(
                identifier: identifier, content: updated,
                trigger: UNTimeIntervalNotificationTrigger(timeInterval: delay, repeats: false))
            UNUserNotificationCenter.current().add(request) { error in
                print("Notification avatar fixture: \(identifier) \(error.map { "failed: \($0)" } ?? "scheduled")")
            }
        }
    }
}
#endif
