import PlainpostCore
import SwiftUI

/// Settings > Snippets on iPhone and Mac: snippets by name, each a row that opens its editor,
/// and Add Snippet as the list's last row. Swipe (iPhone) or the context menu (Mac) deletes one.
/// The editor is a kit sheet on both apps.
struct SnippetsSettingsPage: View {
    static let addTitle = "Add Snippet…"

    @ObservedObject var model: SnippetsViewModel

    var body: some View {
        SettingsPage(.snippets) {
            FormSection {
                ForEach(model.alphabetical) { template in
                    row(template)
                }
                .onDelete { offsets in
                    let listed = model.alphabetical
                    for index in offsets { model.delete(id: listed[index].id) }
                }
                if let failure = model.failure {
                    FormStatus(.error, failure)
                }
                FormActionRow {
                    FormButton(Self.addTitle, systemImage: "plus", identifier: "snippets.add") { model.beginNew() }
                }
            } footer: {
                if model.templates.isEmpty || model.syncFooter != nil {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                    if model.templates.isEmpty {
                        Text(SnippetsViewModel.settingsEmptyText).accessibilityIdentifier("snippets.empty")
                    }
                    if let syncFooter = model.syncFooter {
                        Text(syncFooter).accessibilityIdentifier("snippets.sync-footer")
                    }
                }
                }
            }
        }
        .sheet(item: $model.editor) { draft in
            SnippetEditorView(model: model, draft: draft)
        }
        .task { model.reload() }
    }

    private func row(_ template: MailTemplate) -> some View {
        FormLink(template.name, subtitle: Self.preview(of: template)) { model.beginEditing(template) }
            .accessibilityIdentifier("snippets.row.\(template.id)")
            .contextMenu {
                Button("Delete", systemImage: "trash", role: .destructive) { model.delete(id: template.id) }
            }
    }

    /// The row's second line: the subject, else the body's first line.
    static func preview(of template: MailTemplate) -> String {
        let subject = template.subject.trimmingCharacters(in: .whitespacesAndNewlines)
        if !subject.isEmpty { return subject }
        return template.bodyMarkdown
            .split(separator: "\n", omittingEmptySubsequences: true)
            .first.map(String.init) ?? ""
    }
}
