import PlainpostCore
import SwiftUI

/// Create or edit a snippet: a name, then a small compose card (To, Cc, Bcc, Subject, Body).
/// Insert Variable puts a marker at the cursor of the subject or body, whichever was edited
/// last. The menu sits above the keyboard on iPhone and at the leading end of the sheet's
/// button bar on the Mac (`FormSheet`'s accessory).
struct SnippetEditorView: View {
    static let newTitle = "New Snippet"
    static let editTitle = "Edit Snippet"
    static let deleteTitle = "Delete Snippet"
    static let deleteConfirmation = "Delete this snippet?"

    @ObservedObject var model: SnippetsViewModel
    @State private var draft: SnippetDraft
    @State private var subjectSelection: TextSelection?
    @State private var bodySelection: TextSelection?
    @State private var lastTextField: Field = .body
    @State private var isConfirmingDelete = false
    @FocusState private var isSubjectFocused: Bool
    @FocusState private var isBodyFocused: Bool

    enum Field: Hashable { case subject, body }

    init(model: SnippetsViewModel, draft: SnippetDraft) {
        self.model = model
        self._draft = State(initialValue: draft)
    }

    var body: some View {
        FormSheet(
            draft.existingID == nil ? Self.newTitle : Self.editTitle,
            cancel: .cancel { model.cancelEditing() },
            confirm: FormSheetAction("Save", identifier: "snippets.editor.save") { model.save(draft) },
            macWidth: 560, macHeight: 720
        ) {
            variablesMenu
        } content: {
            FormSection {
                FormTextField("Name", text: $draft.name, prompt: "Follow-up", identifier: "snippets.editor.name")
            }
            FormSection(footer: SnippetsViewModel.variablesFootnote) {
                FormTextField("To", text: $draft.to, kind: .email, identifier: "snippets.editor.to")
                FormTextField("Cc", text: $draft.cc, kind: .email, identifier: "snippets.editor.cc")
                FormTextField("Bcc", text: $draft.bcc, kind: .email, identifier: "snippets.editor.bcc")
                FormTextField("Subject", text: $draft.subject, selection: $subjectSelection, focus: $isSubjectFocused,
                              identifier: "snippets.editor.subject")
                FormTextEditor("Body", text: $draft.bodyMarkdown, selection: $bodySelection, height: 200, lines: 6...16,
                               focus: $isBodyFocused, identifier: "snippets.editor.body")
            }
            if let message = model.editorMessage {
                FormSection {
                    FormStatus(.error, message)
                        .accessibilityIdentifier("snippets.editor.message")
                }
            }
            if let existingID = draft.existingID {
                FormSection {
                    FormActionRow {
                        FormButton(Self.deleteTitle + "…", role: .destructive, identifier: "snippets.editor.delete") {
                            isConfirmingDelete = true
                        }
                    }
                }
                .alert(Self.deleteConfirmation, isPresented: $isConfirmingDelete) {
                    Button("Delete", role: .destructive) { model.delete(id: existingID) }
                    Button("Cancel", role: .cancel) {}
                } message: {
                    Text("Drafts that used it are not changed.")
                }
            }
        }
        .onChange(of: isSubjectFocused) { _, focused in if focused { lastTextField = .subject } }
        .onChange(of: isBodyFocused) { _, focused in if focused { lastTextField = .body } }
    }

    private var variablesMenu: some View {
        Menu {
            ForEach(TemplateVariable.allCases, id: \.self) { variable in
                Button(variable.title) { insert(variable) }
            }
            Divider()
            Text(SnippetsViewModel.variablesFootnote)
        } label: {
            Label("Insert Variable", systemImage: "curlybraces")
        }
        .accessibilityIdentifier("snippets.editor.variables")
    }

    private func insert(_ variable: TemplateVariable) {
        if lastTextField == .subject {
            let result = SnippetMarkerInsertion.insert(variable.marker, into: draft.subject, replacing: Self.range(subjectSelection))
            draft.subject = result.text
            subjectSelection = TextSelection(insertionPoint: result.cursor)
        } else {
            let result = SnippetMarkerInsertion.insert(variable.marker, into: draft.bodyMarkdown, replacing: Self.range(bodySelection))
            draft.bodyMarkdown = result.text
            bodySelection = TextSelection(insertionPoint: result.cursor)
        }
    }

    private static func range(_ selection: TextSelection?) -> Range<String.Index>? {
        guard let selection, case let .selection(range) = selection.indices else { return nil }
        return range
    }
}
