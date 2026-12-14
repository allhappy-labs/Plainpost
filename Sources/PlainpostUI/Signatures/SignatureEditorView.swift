import PlainpostCore
import SwiftUI

/// Create or edit a signature: a name, its Markdown, and how it will read. A kit sheet
/// (`FormSheet`): Cancel and Save in the bar, Delete in a group of its own.
struct SignatureEditorView: View {
    @ObservedObject var model: SignaturesViewModel
    @State private var draft: SignatureDraft
    @State private var message: String?
    @State private var isConfirmingDelete = false
    @Environment(\.dismiss) private var dismiss

    init(model: SignaturesViewModel, draft: SignatureDraft) {
        self.model = model
        self._draft = State(initialValue: draft)
    }

    var body: some View {
        FormSheet(
            draft.id == nil ? "New Signature" : "Edit Signature",
            cancel: .cancel { dismiss() },
            confirm: FormSheetAction("Save", identifier: "signatures.editor.save", action: save),
            macHeight: 540
        ) {
            FormSection {
                FormTextField("Name", text: $draft.name, prompt: "Work", identifier: "signatures.editor.name")
            }
            FormSection {
                FormTextEditor("Signature", text: $draft.bodyMarkdown, prompt: "Sam Rivera", height: 120, lines: 3...10,
                               identifier: "signatures.editor.body")
            }
            if !draft.bodyMarkdown.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                FormSection("Preview") {
                    Text(AISummaryMarkdown.attributedString(from: draft.bodyMarkdown))
                        .font(PlainpostTokens.Typography.body)
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                        .textSelection(.enabled)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .accessibilityIdentifier("signatures.editor.preview")
                }
            }
            if let message {
                FormSection {
                    FormStatus(.error, message)
                        .accessibilityIdentifier("signatures.editor.message")
                }
            }
            if let id = draft.id {
                FormSection {
                    FormActionRow {
                        FormButton("Delete Signature…", role: .destructive, identifier: "signatures.editor.delete") {
                            isConfirmingDelete = true
                        }
                    }
                }
                .alert("Delete this signature?", isPresented: $isConfirmingDelete) {
                    Button("Delete", role: .destructive) { delete(id) }
                    Button("Cancel", role: .cancel) {}
                } message: {
                    Text("Mail you already wrote keeps it. Accounts that use it as a default go to None.")
                }
            }
        }
        .onChange(of: draft) { message = nil }
    }

    private func save() {
        do {
            try model.save(draft)
            dismiss()
        } catch {
            message = SignaturesViewModel.message(for: error)
        }
    }

    private func delete(_ id: String) {
        do {
            try model.delete(id: id)
            dismiss()
        } catch {
            message = "The signature couldn't be deleted. Try again."
        }
    }
}
