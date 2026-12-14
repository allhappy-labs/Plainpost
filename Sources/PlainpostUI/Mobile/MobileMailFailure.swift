import Foundation

/// A failure the iPhone shell shows in an alert, titled for what failed.
struct MobileMailFailure: Equatable {
    let title: String
    let message: String

    /// Archive, delete or a read-state change (from a row, a conversation or Ask Mail).
    static func messageAction(_ message: String) -> MobileMailFailure {
        MobileMailFailure(title: "Unable to update message", message: message)
    }

    /// Marking the opened message read was refused; `message` says why (`MailSessionLog.readFailureMessage`).
    static func markRead(_ message: String) -> MobileMailFailure {
        MobileMailFailure(title: "Unable to mark as read", message: message)
    }

    /// Opening an attachment (downloading it first when it isn't on the device): the shared wording.
    static func attachment(_ failure: PlainpostAttachmentFailure) -> MobileMailFailure {
        MobileMailFailure(title: failure.title, message: failure.message)
    }
}
