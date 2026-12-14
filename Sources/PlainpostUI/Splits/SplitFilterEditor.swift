import PlainpostCore
import SwiftUI

/// A filter split's editor: a name, conditions that must all match, and "Also show in
/// Important". Errors show under the field they're about.
struct SplitFilterEditor: View {
    @Binding var draft: SplitFilterDraft
    let labels: [MailLabelDefinition]
    let errors: SplitFilterDraftError?
    let cancel: () -> Void
    let save: () -> Void

    /// "New Split", or "Edit Split" for a split already saved.
    static func heading(for draft: SplitFilterDraft) -> String {
        draft.id == nil ? "New Split" : "Edit Split"
    }

    var body: some View {
        FormSheet(
            Self.heading(for: draft),
            cancel: .cancel(action: cancel),
            confirm: FormSheetAction("Save", identifier: "splitEditor.save", action: save),
            macWidth: 480, macHeight: 460, identifier: "splitEditor.heading"
        ) {
            FormSection {
                FormTextField("Name", text: $draft.title, prompt: "Name", isInvalid: errors?.title != nil,
                              identifier: "splitEditor.title")
                fieldError(errors?.title)
            }
            FormSection("Mail that matches all of these", footer: queryFooter) {
                ForEach(Array(draft.rows.enumerated()), id: \.element.id) { index, row in
                    FormCriterionRow(
                        field: fieldBinding(row.id),
                        fields: InboxSplitFilterField.allCases.map { FormPickerOption($0, $0.title) },
                        value: value(for: row.criterion, id: row.id),
                        identifier: "splitEditor.criterion.\(index)",
                        onRemove: draft.rows.count > 1 ? { draft.removeRow(row.id) } : nil
                    )
                    fieldError(errors?.criteria[row.id])
                }
                FormActionRow {
                    FormButton("Add Condition", systemImage: "plus", identifier: "splitEditor.addCriterion") {
                        draft.appendCriterion(InboxSplitFilterCriterion(field: .sender, value: ""))
                    }
                    .disabled(draft.rows.count >= InboxSplit.maximumCriteria)
                }
                fieldError(errors?.general)
            }
            FormSection {
                FormToggle("Also show in Important", isOn: $draft.alsoShowInImportant, identifier: "splitEditor.alsoImportant")
            }
        }
    }

    /// A search condition's note: its syntax is Search's.
    private var queryFooter: String? {
        draft.rows.contains { $0.criterion.field == .query } ? "A search uses the same syntax as Search." : nil
    }

    private func value(for criterion: InboxSplitFilterCriterion, id: UUID) -> FormCriterionValue {
        guard criterion.field == .label else {
            return .text(valueBinding(id), prompt: criterion.field.placeholder)
        }
        var options = [FormPickerOption("", "Choose…")]
        if !criterion.value.isEmpty, !labels.contains(where: { $0.id == criterion.value }) {
            options.append(FormPickerOption(criterion.value, InboxSettingsSplitRow.removedLabel))
        }
        options += labels.map { FormPickerOption($0.id, $0.title) }
        return .choice(valueBinding(id), options: options)
    }

    @ViewBuilder
    private func fieldError(_ message: String?) -> some View {
        if let message {
            FormStatus(.error, message)
        }
    }

    private func fieldBinding(_ id: UUID) -> Binding<InboxSplitFilterField> {
        Binding(
            get: { draft.rows.first { $0.id == id }?.criterion.field ?? .sender },
            set: { field in
                guard let index = draft.rows.firstIndex(where: { $0.id == id }) else { return }
                let old = draft.rows[index].criterion
                // A label id means nothing as an address, and the reverse.
                let keep = (field == .label) == (old.field == .label)
                draft.rows[index].criterion = InboxSplitFilterCriterion(field: field, value: keep ? old.value : "")
            }
        )
    }

    private func valueBinding(_ id: UUID) -> Binding<String> {
        Binding(
            get: { draft.rows.first { $0.id == id }?.criterion.value ?? "" },
            set: { value in
                guard let index = draft.rows.firstIndex(where: { $0.id == id }) else { return }
                draft.rows[index].criterion = InboxSplitFilterCriterion(field: draft.rows[index].criterion.field, value: value)
            }
        )
    }
}
