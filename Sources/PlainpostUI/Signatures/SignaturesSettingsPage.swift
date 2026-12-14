import PlainpostCore
import SwiftUI

/// Settings › Signatures: the library (each signature a row that opens its editor, Add
/// Signature last), then each account's defaults for new mail and for replies and forwards, a
/// group per account.
struct SignaturesSettingsPage: View {
    static let addTitle = "Add Signature…"
    static let emptyFooter = "No signatures yet. Add one, then pick which accounts use it."

    @ObservedObject var model: SignaturesViewModel
    @State private var editing: SignatureDraft?
    @State private var failure: String?

    var body: some View {
        SettingsPage(.signatures) {
            FormSection {
                ForEach(model.signatures) { row($0) }
                if let message = failure ?? model.failure {
                    FormStatus(.error, message)
                }
                FormActionRow {
                    FormButton(Self.addTitle, systemImage: "plus", identifier: "signatures.add") {
                        editing = SignatureDraft()
                    }
                }
            } footer: {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                    if model.signatures.isEmpty {
                        Text(Self.emptyFooter).accessibilityIdentifier("signatures.empty")
                    }
                    Text(model.syncFooter).accessibilityIdentifier("signatures.sync-footer")
                }
            }
            if !model.signatures.isEmpty {
                ForEach(model.accounts(), id: \.id) { account in
                    FormSection(Self.defaultsTitle(account.address)) {
                        picker("New messages", account: account, mode: .newMail, suffix: "new")
                        picker("Replies and forwards", account: account, mode: .replyOrForward, suffix: "reply")
                    }
                }
            }
        }
        .sheet(item: $editing) { SignatureEditorView(model: model, draft: $0) }
        .task { model.reload() }
    }

    /// An account's defaults group: "Defaults for sam@rivera.example".
    static func defaultsTitle(_ address: String) -> String {
        "Defaults for \(address)"
    }

    /// A row's second line: the signature's first line of text.
    static func preview(_ signature: MailSignature) -> String {
        MarkdownEmailRenderer.plainText(from: signature.bodyMarkdown).split(separator: "\n").first.map(String.init) ?? ""
    }

    private func row(_ signature: MailSignature) -> some View {
        FormLink(signature.name, subtitle: Self.preview(signature)) {
            editing = SignatureDraft(id: signature.id, name: signature.name, bodyMarkdown: signature.bodyMarkdown)
        }
        .accessibilityIdentifier("signatures.row.\(signature.id)")
    }

    private func picker(
        _ title: String, account: (id: AccountID, address: String, title: String), mode: SignatureMode, suffix: String
    ) -> some View {
        FormPicker(
            title,
            selection: Binding<String?>(
                get: { model.defaultSignature(accountAddress: account.address, mode: mode)?.id },
                set: { id in
                    do {
                        try model.setDefault(id, mode: mode, accountAddress: account.address)
                        failure = nil
                    } catch {
                        failure = "That default couldn't be saved. Try again."
                    }
                }
            ),
            options: [FormPickerOption(String?.none, "None")]
                + model.signatures.map { FormPickerOption(String?.some($0.id), $0.name) },
            identifier: "signatures.default.\(account.id.rawValue).\(suffix)"
        )
    }
}
