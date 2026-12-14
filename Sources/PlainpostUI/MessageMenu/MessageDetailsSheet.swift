import SwiftUI

/// The rows of Details: who a message is from and to, when, its subject, where it is filed and
/// its Message-ID, each copied with a tap, with Copy Headers. A sheet wraps it in its own stack; the iPhone's Ask Mail
/// source reader pushes it onto the stack it already has.
struct MessageDetailsList: View {
    let details: MessageDetails
    @State private var copied = false
    @State private var copies = 0
    static let copiedDuration: Duration = .seconds(2)

    var body: some View {
        List {
            Section("From") {
                CopyableDetailRow(value: details.fromName)
                if details.fromName != details.fromAddress {
                    CopyableDetailRow(value: details.fromAddress, secondary: true)
                }
            }
            if let replyTo = details.replyTo {
                Section("Reply-To") { CopyableDetailRow(value: replyTo) }
            }
            if !details.to.isEmpty {
                Section("To") { ForEach(details.to, id: \.self) { CopyableDetailRow(value: $0) } }
            }
            if !details.cc.isEmpty {
                Section("Cc") { ForEach(details.cc, id: \.self) { CopyableDetailRow(value: $0) } }
            }
            if !details.bcc.isEmpty {
                Section("Bcc") { ForEach(details.bcc, id: \.self) { CopyableDetailRow(value: $0) } }
            }
            if !details.date.isEmpty {
                Section("Date") { CopyableDetailRow(value: details.date) }
            }
            if !details.subject.isEmpty {
                Section("Subject") { CopyableDetailRow(value: details.subject) }
            }
            if let mailbox = details.mailbox {
                Section("Mailbox") { CopyableDetailRow(value: mailbox) }
            }
            if let messageID = details.messageID {
                Section("Message-ID") { CopyableDetailRow(value: messageID, monospaced: true) }
            }
            Section {
                Button(copied ? "Copied" : "Copy Headers", systemImage: copied ? "checkmark" : "doc.on.doc") {
                    MailClipboard.copy(details.headerText)
                    copied = true
                    copies &+= 1
                    MailAnnouncement.post("Copied")
                }
                .accessibilityIdentifier("message-details.copy-headers")
                // "Copied" goes back to Copy Headers after a moment, timed from the last copy.
                .task(id: copies) {
                    guard copied else { return }
                    try? await Task.sleep(for: Self.copiedDuration)
                    guard !Task.isCancelled else { return }
                    copied = false
                }
            }
        }
        .navigationTitle("Details")
        #if os(iOS)
        .navigationBarTitleDisplayMode(.inline)
        #endif
    }
}

/// One Details row. A tap copies its value and marks the row Copied for a moment.
private struct CopyableDetailRow: View {
    let value: String
    var secondary = false
    var monospaced = false
    @State private var copied = false
    @State private var copies = 0

    var body: some View {
        Button {
            MailClipboard.copy(value)
            copied = true
            copies &+= 1
            MailAnnouncement.post("Copied")
        } label: {
            HStack {
                Text(value)
                    .font(monospaced ? .footnote.monospaced() : .body)
                    .foregroundStyle(secondary ? Color.secondary : Color.primary)
                    .multilineTextAlignment(.leading)
                Spacer(minLength: 8)
                if copied {
                    Image(systemName: "checkmark")
                        .foregroundStyle(Color.secondary)
                        .accessibilityHidden(true)
                }
            }
            .contentShape(Rectangle())
        }
        #if os(macOS)
        .buttonStyle(.plain)
        #endif
        .accessibilityValue(copied ? "Copied" : "")
        .accessibilityHint("Copies")
        .accessibilityIdentifier("message-details.row")
        // The checkmark goes away after a moment, timed from the last copy.
        .task(id: copies) {
            guard copied else { return }
            try? await Task.sleep(for: MessageDetailsList.copiedDuration)
            guard !Task.isCancelled else { return }
            copied = false
        }
    }
}

/// Details in its own sheet. The iPhone and the Mac show this same sheet.
struct MessageDetailsSheet: View {
    let details: MessageDetails
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        NavigationStack {
            MessageDetailsList(details: details)
                .toolbar {
                    ToolbarItem(placement: .confirmationAction) {
                        Button("Done") { dismiss() }
                            .accessibilityIdentifier("message-details.done")
                    }
                }
        }
        #if os(iOS)
        .presentationDetents([.medium, .large])
        #else
        .frame(minWidth: 420, minHeight: 480)
        #endif
    }
}
