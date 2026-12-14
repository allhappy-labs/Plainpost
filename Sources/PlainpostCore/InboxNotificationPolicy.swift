/// Which new mail an account's alerts are for (Settings › Inbox › Notifications). Local alerts
/// are decided at sync time from the rule category and the split plan, never after AI; the
/// iPhone's extension decides a Sync push the same way (`NotificationMailFilter`).
public enum InboxNotificationPolicy: String, Codable, CaseIterable, Sendable {
    /// Mail the Important tab lists: unclaimed mail, Always Important senders, conversations
    /// the user wrote in, and splits that also show in Important.
    case important
    case all
    case none

    public static let `default`: InboxNotificationPolicy = .important
}
