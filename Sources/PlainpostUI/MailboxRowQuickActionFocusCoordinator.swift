import SwiftUI
import Combine

/// A request for one mail row's Label action to take the keyboard focus, taken once by that row.
@MainActor
final class MailboxRowQuickActionFocusCoordinator: ObservableObject {
    @Published private(set) var requestedLabelMessageID: String?

    func requestLabelFocus(for messageID: String) {
        requestedLabelMessageID = messageID
    }

    func consumeLabelFocusRequest(for messageID: String) -> Bool {
        guard requestedLabelMessageID == messageID else { return false }
        requestedLabelMessageID = nil
        return true
    }
}
