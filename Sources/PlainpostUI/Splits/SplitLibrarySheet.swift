import PlainpostCore
import SwiftUI

/// What the split sheet opens on: the library, or the filter editor (⌘K › New Split with the
/// sender filled in, or Edit in Settings › Inbox).
enum SplitLibraryRoute: Identifiable, Equatable {
    case library
    case filter(SplitFilterDraft)

    var id: String {
        switch self {
        case .library: "library"
        case .filter(let draft): "filter.\(draft.id?.rawValue ?? "new")"
        }
    }
}

/// "New Split": Categories and Labels to add, "New label…", and "Filter…" (spec §5.7).
struct SplitLibrarySheet: View {
    private enum Page: Equatable {
        case library
        case newLabel
        case filter
    }

    @ObservedObject var library: SplitLibraryModel
    let close: () -> Void
    @State private var page: Page
    @State private var draft: SplitFilterDraft
    @State private var draftErrors: SplitFilterDraftError?
    @State private var labelTitle = ""
    @State private var labelDescription = ""
    @State private var message: String?
    /// Opened straight on the editor: Cancel and Save close the sheet.
    private let opensOnEditor: Bool

    init(library: SplitLibraryModel, route: SplitLibraryRoute, close: @escaping () -> Void) {
        self.library = library
        self.close = close
        switch route {
        case .library:
            _page = State(initialValue: .library)
            _draft = State(initialValue: library.draftFilter(prefillSender: nil))
            opensOnEditor = false
        case .filter(let draft):
            _page = State(initialValue: .filter)
            _draft = State(initialValue: draft)
            opensOnEditor = true
        }
    }

    var body: some View {
        Group {
            switch page {
            case .library:
                libraryPage
            case .newLabel:
                newLabelPage
            case .filter:
                SplitFilterEditor(
                    draft: $draft, labels: library.allLabels, errors: draftErrors,
                    cancel: { opensOnEditor ? close() : show(.library) },
                    save: saveDraft
                )
            }
        }
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("splitLibrary.sheet")
    }

    private var libraryPage: some View {
        FormSheet(
            "New Split", cancel: nil, confirm: FormSheetAction("Done", action: close), macWidth: 480, macHeight: 560,
            identifier: "splitLibrary.heading"
        ) {
            FormSection("Categories", footer: categoriesFooter) {
                ForEach(library.categoryChoices) { choice in
                    addRow(choice, id: "splitLibrary.category.\(choice.id.rawValue)")
                }
            }
            FormSection("Labels", footer: "Smart Inbox labels. The AI sorts mail into them.") {
                ForEach(library.labelChoices) { choice in
                    addRow(choice, id: "splitLibrary.label.\(labelID(choice))")
                }
                FormLink("New Label…") { show(.newLabel) }
                    .accessibilityIdentifier("splitLibrary.newLabel")
            }
            FormSection(footer: "Mail from a sender, a domain, to an address, with a subject, a label, or a search.") {
                FormLink("Filter…") {
                    draft = library.draftFilter(prefillSender: nil)
                    show(.filter)
                }
                .accessibilityIdentifier("splitLibrary.filter")
            }
            if let message {
                FormSection { FormStatus(.error, message) }
            }
        }
    }

    private var newLabelPage: some View {
        FormSheet(
            "New Label", cancel: .cancel { show(.library) }, confirm: FormSheetAction("Add", action: addLabel),
            macWidth: 480, macHeight: 340, identifier: "splitLibrary.newLabel.heading"
        ) {
            FormSection(footer: "The AI sorts mail that matches the description into the label.") {
                FormTextField("Name", text: $labelTitle, prompt: "Receipts", identifier: "splitLibrary.newLabel.name")
                FormTextField("Description", text: $labelDescription, prompt: "What mail belongs here?", lines: 2...4,
                              identifier: "splitLibrary.newLabel.description")
            }
            if let message {
                FormSection { FormStatus(.error, message) }
            }
        }
    }

    /// Under the categories: that there are none left to add, and the soft limit when it's near.
    private var categoriesFooter: String? {
        let notes = [
            library.categoryChoices.isEmpty ? "Every category is a split." : nil,
            library.showsSoftLimitNote ? SplitLibraryModel.softLimitNote : nil,
        ].compactMap { $0 }
        return notes.isEmpty ? nil : notes.joined(separator: " ")
    }

    private func addRow(_ choice: InboxSplitChoice, id: String) -> some View {
        FormActionRow(item: choice.title) {
            FormButton("Add", identifier: id) { perform { try library.add(choice) } }
        }
    }

    private func labelID(_ choice: InboxSplitChoice) -> String {
        if case .label(let id) = choice.split.source { return id }
        return choice.id.rawValue
    }

    private func show(_ next: Page) {
        message = nil
        draftErrors = nil
        page = next
    }

    private func perform(_ write: () throws -> Void) {
        do {
            try write()
            message = nil
        } catch {
            message = SplitLibraryModel.message(for: error)
        }
    }

    private func addLabel() {
        let title = labelTitle
        let description = labelDescription
        Task {
            do {
                try await library.addNewLabel(title: title, description: description)
                labelTitle = ""
                labelDescription = ""
                show(.library)
            } catch {
                message = SplitLibraryModel.message(for: error)
            }
        }
    }

    private func saveDraft() {
        do {
            try library.save(draft)
            draftErrors = nil
            close()
        } catch let error as SplitFilterDraftError {
            draftErrors = error
        } catch {
            draftErrors = SplitFilterDraftError(general: SplitLibraryModel.message(for: error))
        }
    }
}
