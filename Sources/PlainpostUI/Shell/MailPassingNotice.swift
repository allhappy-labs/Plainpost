import SwiftUI

/// A passing line from the host (a push for mail that's gone, or why blocking failed), with
/// Dismiss: a neutral card in the notices' stack. VoiceOver reads it as it appears.
struct MailPassingNotice: View {
    static let identifier = "mailbox.notice"

    let message: String
    let dismiss: () -> Void

    var body: some View {
        PlainpostNotice(.neutral, message: message, style: .card, actionsPlacement: .trailing) {
            Button("Dismiss", action: dismiss)
                .buttonStyle(.plainpost(.secondary, size: .small))
        }
        // The card reads as its message, as the line it replaced did.
        .accessibilityLabel(message)
        .accessibilityIdentifier(Self.identifier)
        .task(id: message) { MailAnnouncement.post(message) }
    }
}
