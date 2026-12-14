import Foundation
import PlainpostCore
import SwiftUI

/// What a tapped alert said: its sender, and its subject (a new-mail alert's body is
/// "Subject — preview"; other alerts have the subject as their subtitle). A generic alert
/// (no sender) names neither.
public struct MobileNotificationPreview: Equatable, Sendable {
    public let sender: String?
    public let subject: String?
    public let date: Date

    public init(title: String?, subtitle: String? = nil, body: String, date: Date) {
        let sender = title?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        self.sender = sender.isEmpty ? nil : sender
        let subtitle = subtitle?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let subject = !subtitle.isEmpty ? subtitle
            : body.components(separatedBy: " — ").first?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        self.subject = sender.isEmpty || subject.isEmpty ? nil : subject
        self.date = date
    }
}

#if os(iOS)
/// Shown the moment a notification is tapped, over the mail, until its message opens: the
/// alert's sender and subject laid out as the reader lays out the message, over a spinner
/// for the body. Back gives up on the open. The message may still be on its way from the
/// Sync Node, which can take a few seconds on a slow connection.
public struct MobileNotificationOpeningPage: View {
    let preview: MobileNotificationPreview?
    let close: () -> Void

    public init(preview: MobileNotificationPreview?, close: @escaping () -> Void) {
        self.preview = preview
        self.close = close
    }

    public var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 12) {
                    if let preview, let sender = preview.sender {
                        let header = ThreadMessageModel(
                            id: "notification-opening",
                            sender: sender,
                            senderDisplayName: sender,
                            dateLabel: MailTimestampFormatter.readerLabel(for: preview.date),
                            body: .plainText("")
                        )
                        MobileThreadMessage(
                            message: header,
                            subject: preview.subject ?? "(No subject)",
                            displayedBody: header.renderedBodySnapshot,
                            allowsRemoteContent: false,
                            bodyIsLoading: true,
                            openAttachment: { _ in }
                        )
                    } else {
                        LoadingRow("Opening message…")
                            .frame(maxWidth: .infinity)
                            .padding(.top, PlainpostTokens.Spacing.xxl * 2)
                    }
                }
                .padding(.horizontal, 16)
                .padding(.bottom, 8)
            }
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    Button("Back", systemImage: "chevron.left", action: close)
                        .accessibilityIdentifier("notification-opening.back")
                }
            }
        }
        .accessibilityIdentifier("notification-opening")
    }
}
#endif
