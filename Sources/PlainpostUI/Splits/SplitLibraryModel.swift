import Combine
import Foundation
import PlainpostCore

/// A filter split being written or edited. `id` is nil for a new split.
struct SplitFilterDraft: Equatable {
    /// One condition row; its id stays with it when rows above it are removed.
    struct Row: Identifiable, Equatable {
        let id: UUID
        var criterion: InboxSplitFilterCriterion
    }

    var id: InboxSplitID?
    var title: String
    var rows: [Row]
    var alsoShowInImportant: Bool

    init(id: InboxSplitID?, title: String, criteria: [InboxSplitFilterCriterion], alsoShowInImportant: Bool) {
        self.id = id
        self.title = title
        self.rows = criteria.map { Row(id: UUID(), criterion: $0) }
        self.alsoShowInImportant = alsoShowInImportant
    }

    /// The conditions in order. Setting them starts new rows.
    var criteria: [InboxSplitFilterCriterion] {
        get { rows.map(\.criterion) }
        set { rows = newValue.map { Row(id: UUID(), criterion: $0) } }
    }

    mutating func appendCriterion(_ criterion: InboxSplitFilterCriterion) {
        rows.append(Row(id: UUID(), criterion: criterion))
    }

    mutating func removeRow(_ id: UUID) {
        rows.removeAll { $0.id == id }
    }
}

/// Why a draft can't be saved, shown inline: under the name, under a condition row (by the
/// row's id, so it stays with its row), or under the conditions.
struct SplitFilterDraftError: Error, Equatable {
    var title: String?
    var criteria: [UUID: String] = [:]
    var general: String?
}

/// The split library (spec §5.7): category splits not yet added, Smart Inbox labels not yet
/// split, "New label…", and filter splits. Every write goes through `InboxSplitsModel`, so it
/// syncs at once and the lists reload.
@MainActor
final class SplitLibraryModel: ObservableObject {
    static let softLimitNote = "More than 7 splits make the Inbox harder to scan."

    let splits: InboxSplitsModel
    private let labels: () -> [MailLabelDefinition]
    private let createLabel: (String, String) async throws -> MailLabelDefinition
    private var forwarding: AnyCancellable?

    init(
        splits: InboxSplitsModel,
        labels: @escaping () -> [MailLabelDefinition],
        createLabel: @escaping (String, String) async throws -> MailLabelDefinition
    ) {
        self.splits = splits
        self.labels = labels
        self.createLabel = createLabel
        // The choices follow the splits, so a sheet showing them redraws with them.
        forwarding = splits.objectWillChange.sink { [weak self] _ in self?.objectWillChange.send() }
    }

    /// Labels (the splits model's cached read) and new labels through the splits' own store.
    convenience init(splits: InboxSplitsModel) {
        self.init(
            splits: splits,
            labels: { [weak splits] in splits?.labels() ?? [] },
            createLabel: { [weak splits] title, description in
                guard let splits else { throw PlainpostError.validationFailed("Splits aren't available here.") }
                return try splits.createSmartLabel(title: title, description: description)
            }
        )
    }

    var isAvailable: Bool { splits.isConnected }

    /// Library categories not yet added, in library order.
    var categoryChoices: [InboxSplitChoice] {
        let present = Set(splits.splits.map(\.id))
        return InboxSplitCatalog.choices(labels: []).filter { !present.contains($0.id) }
    }

    /// Smart Inbox labels without a split yet.
    var labelChoices: [InboxSplitChoice] {
        let present = Set(splits.splits.map(\.id))
        let labelled = Set(splits.splits.compactMap { split -> String? in
            if case .label(let id) = split.source { return id }
            return nil
        })
        return InboxSplitCatalog.choices(labels: labels()).filter { choice in
            guard case .label(let id) = choice.split.source else { return false }
            return !present.contains(choice.id) && !labelled.contains(id)
        }
    }

    /// Every label, for a filter's Label condition.
    var allLabels: [MailLabelDefinition] { labels() }

    /// At 7 tabs or more, Important counted. It never blocks.
    var showsSoftLimitNote: Bool {
        splits.splits.count + 1 >= InboxSplitCatalog.softLimit
    }

    /// Adds a category or label split where "first match in order" still reaches it.
    func add(_ choice: InboxSplitChoice) throws {
        let current = splits.currentSplits()
        guard !current.contains(where: { $0.id == choice.id }) else { return }
        var split = choice.split
        split.position = InboxSplitCatalog.position(inserting: split.source, into: current)
        split.updatedAt = splits.currentDate
        try splits.save(split)
    }

    /// "New label…": a Smart Inbox label for every account, described for the AI, and its
    /// split.
    func addNewLabel(title: String, description: String) async throws {
        guard !description.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
            throw MailLabelValidationError.smartInboxDescriptionRequired
        }
        let label = try await createLabel(title, description)
        guard let choice = InboxSplitCatalog.choices(labels: [label]).first(where: { $0.id == InboxSplitCatalog.labelSplitID(labelID: label.id) })
        else { return }
        try add(choice)
    }

    /// A new filter. From ⌘K › New Split it starts with the focused conversation's sender;
    /// otherwise with one empty Sender row.
    func draftFilter(prefillSender: String?) -> SplitFilterDraft {
        let sender = prefillSender.map(EmailAddress.normalized) ?? ""
        return SplitFilterDraft(
            id: nil, title: "", criteria: [InboxSplitFilterCriterion(field: .sender, value: sender)],
            alsoShowInImportant: false
        )
    }

    /// The editor's draft for a filter split; nil for category and label splits.
    func draft(editing split: InboxSplit) -> SplitFilterDraft? {
        guard case .filter(let criteria) = split.source else { return nil }
        return SplitFilterDraft(
            id: split.id, title: split.title, criteria: criteria, alsoShowInImportant: split.alsoShowInImportant
        )
    }

    /// Saves a new or edited filter split. An edit keeps its id and position; a new one goes
    /// before the first category split. Throws `SplitFilterDraftError` with the fields to fix.
    func save(_ draft: SplitFilterDraft) throws {
        let split = try validated(draft)
        try splits.save(split)
    }

    func validated(_ draft: SplitFilterDraft) throws -> InboxSplit {
        var fields = SplitFilterDraftError()
        let title = draft.title.trimmingCharacters(in: .whitespacesAndNewlines)
        if title.isEmpty {
            fields.title = "Enter a name."
        } else if title.count > InboxSplit.maximumTitleLength {
            fields.title = "Keep the name to \(InboxSplit.maximumTitleLength) characters or fewer."
        }
        if draft.criteria.isEmpty {
            fields.general = "Add a condition."
        } else if draft.criteria.count > InboxSplit.maximumCriteria {
            fields.general = "Use \(InboxSplit.maximumCriteria) conditions or fewer."
        }
        // Each condition on its own, so every row that needs fixing says so (the core's
        // `ValidateInboxSplit` stops at the first).
        for row in draft.rows {
            let probe = InboxSplit(
                id: InboxSplitID("filter.check"), title: "Check", source: .filter([row.criterion]), position: 0,
                alsoShowInImportant: false, updatedAt: splits.currentDate
            )
            do {
                _ = try splits.validated(probe)
            } catch is InboxSplitValidationError {
                fields.criteria[row.id] = message(for: row.criterion.field)
            }
        }
        guard fields == SplitFilterDraftError() else { throw fields }
        let current = splits.currentSplits()
        let existing = draft.id.flatMap { id in current.first { $0.id == id } }
        let source = InboxSplitSource.filter(draft.rows.map(\.criterion))
        return try splits.validated(InboxSplit(
            id: draft.id ?? InboxSplitID("filter.\(UUID().uuidString.lowercased())"),
            title: title,
            source: source,
            position: existing?.position ?? InboxSplitCatalog.position(inserting: source, into: current),
            alsoShowInImportant: draft.alsoShowInImportant,
            // Newer than the record it replaces even when that came from a fast clock, so the
            // edit wins on every device.
            updatedAt: max(splits.currentDate, existing.map { $0.updatedAt.addingTimeInterval(0.001) } ?? .distantPast)
        ))
    }

    private func message(for field: InboxSplitFilterField) -> String {
        switch field {
        case .sender, .recipient: "Enter an email address, like anna@example.com."
        case .domain: "Enter a domain, like example.com."
        case .subjectContains: "Enter the words to look for."
        case .label: "Choose a label."
        case .query: "Search can't read this. It uses the same syntax as Search."
        }
    }

    /// What to say when a library write fails.
    static func message(for error: Error) -> String {
        switch error {
        case let error as MailLabelValidationError:
            switch error {
            case .missingTitle: "Enter a name for the label."
            case .titleTooLong: "Keep the label name to 64 characters or fewer."
            case .descriptionTooLong: "Keep the description to 280 characters or fewer."
            case .smartInboxDescriptionRequired: "Describe what mail belongs here."
            case .duplicateEffectiveTitle: "A label with this name already exists."
            case .effectiveSmartInboxLimitExceeded: "Smart Inbox already uses 24 labels."
            case .autoDoneNeedsSmartInbox: "Auto Done needs Smart Inbox to be on for this label."
            case .immutableScope, .unknownLabel, .outOfScopeLabel: "The label could not be saved."
            }
        case PlainpostError.validationFailed(let message):
            message
        default:
            "The split could not be saved."
        }
    }
}

extension InboxSplitFilterField {
    /// The editor's field picker.
    var title: String {
        switch self {
        case .sender: "Sender"
        case .domain: "Domain"
        case .recipient: "Recipient"
        case .subjectContains: "Subject contains"
        case .label: "Label"
        case .query: "Search"
        }
    }

    var placeholder: String {
        switch self {
        case .sender: "anna@example.com"
        case .domain: "example.com"
        case .recipient: "team@example.com"
        case .subjectContains: "invoice"
        case .label: ""
        case .query: "from:anna has:attachment"
        }
    }
}
