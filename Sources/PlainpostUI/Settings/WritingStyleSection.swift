import PlainpostAI
import PlainpostCore
import SwiftUI

enum WritingStyleSectionText {
    static func status(
        style: WritingStyle?, state: WritingStyleState, progress: WritingStyleLearningProgress?, error: String?, locale: Locale
    ) -> String {
        if let progress { return "Reading \(progress.read) of \(progress.total)…" }
        if let error { return error }
        guard let style else { return "Not learned yet" }
        switch style.origin {
        case .edited:
            return "Edited by you"
        case .learned:
            let count = style.sampleCount ?? 0
            let emails = count == 1 ? "1 sent email" : "\(count) sent emails"
            guard let learnedAt = style.learnedAt else { return "Learned from \(emails)" }
            let date = learnedAt.formatted(Date.FormatStyle().day().month(.abbreviated).locale(locale))
            return "Learned from \(emails) on \(date)"
        }
    }

    static func providerNote(providerName: String) -> String {
        "Learning reads your recent sent emails with \(providerName)."
    }

    /// With AI off (`providerName` nil) nothing reads the mail, so there is no provider note.
    static func footer(providerName: String?, isNodeUser: Bool, wording: NodeWording = .current) -> String {
        let note = providerName.map(providerNote) ?? ""
        let sync = isNodeUser ? " It syncs to your other devices through \(wording.yourName)." : ""
        return (note + sync).trimmingCharacters(in: .whitespaces)
    }
}

@MainActor
extension WritingStyleSectionText {
    /// The section's footer: the explanation while nothing is learned, why learning is off, and
    /// who reads the mail.
    static func sectionFooter(isEmpty: Bool, isAIOff: Bool, providerName: String?, isNodeUser: Bool) -> [String] {
        var lines: [String] = []
        if isEmpty { lines.append(WritingStyleSectionMode.emptyExplanation) }
        let notes = [
            isAIOff ? WritingStyleCoordinator.turnOnAIMessage + "." : "",
            footer(providerName: isAIOff ? nil : providerName, isNodeUser: isNodeUser),
        ].filter { !$0.isEmpty }.joined(separator: " ")
        if !notes.isEmpty { lines.append(notes) }
        return lines
    }
}

/// What the Writing style section shows: an explanation and Learn when there is no style, one
/// progress row while learning, or the editable style with its status.
enum WritingStyleSectionMode: Equatable {
    case empty(error: String?)
    case learning(label: String, fraction: Double?)
    case saved(status: String, error: String?)

    static let emptyExplanation = "Plainpost hasn't learned how you write yet. AI drafts use a neutral tone until it does."
    static let startingLabel = "Reading your sent mail…"

    static func make(
        style: WritingStyle?, state: WritingStyleState, isLearning: Bool, progress: WritingStyleLearningProgress?,
        error: String?, isWritingByHand: Bool, locale: Locale
    ) -> WritingStyleSectionMode {
        if isLearning {
            guard let progress, progress.total > 0 else { return .learning(label: startingLabel, fraction: nil) }
            return .learning(
                label: "Reading \(progress.read) of \(progress.total)…",
                fraction: min(1, Double(progress.read) / Double(progress.total))
            )
        }
        if style == nil {
            return isWritingByHand ? .saved(status: "Not saved yet", error: error) : .empty(error: error)
        }
        return .saved(
            status: WritingStyleSectionText.status(style: style, state: state, progress: nil, error: nil, locale: locale),
            error: error
        )
    }
}

/// The Writing style section of the AI settings page: the style every AI reply draft is
/// written in, learned from sent mail or written by hand, editable and clearable (spec §5).
struct WritingStyleSection: View {
    @ObservedObject var coordinator: WritingStyleCoordinator
    @State private var draft = ""
    @State private var saveError: String?
    @State private var confirmsReplace = false
    @State private var isWritingByHand = false
    @FocusState private var isEditing: Bool
    @Environment(\.locale) private var locale

    private var mode: WritingStyleSectionMode {
        WritingStyleSectionMode.make(
            style: coordinator.style, state: coordinator.state, isLearning: coordinator.isLearning,
            progress: coordinator.progress, error: saveError ?? coordinator.lastError,
            isWritingByHand: isWritingByHand, locale: locale
        )
    }

    private var isEmpty: Bool {
        if case .empty = mode { true } else { false }
    }

    var body: some View {
        FormSection("Writing style") {
            switch mode {
            case let .empty(error):
                FormActionRow(WritingStyleSectionText.status(
                    style: nil, state: coordinator.state, progress: nil, error: nil, locale: locale)) {
                    FormButton("Write It Yourself", identifier: "settings.writing-style.write") {
                        isWritingByHand = true
                        isEditing = true
                    }
                } primary: {
                    FormButton("Learn from Sent Mail", role: .primary, identifier: "settings.writing-style.learn") {
                        Task { await coordinator.learn() }
                    }
                    .disabled(coordinator.isAIOff)
                }
                errorLine(error)
            case let .learning(label, fraction):
                FormActionRow {
                    VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                        Text(label)
                            .accessibilityIdentifier("settings.writing-style.status")
                        Group {
                            if let fraction {
                                ProgressView(value: fraction)
                            } else {
                                ProgressView().progressViewStyle(.linear)
                            }
                        }
                        .frame(maxWidth: 280)
                    }
                    .padding(.vertical, PlainpostTokens.Spacing.xs)
                    .accessibilityIdentifier("settings.writing-style.progress")
                } secondary: {
                    FormButton("Cancel", identifier: "settings.writing-style.cancel") { coordinator.cancel() }
                } primary: {
                    EmptyView()
                }
            case let .saved(status, error):
                FormTextEditor(
                    "Describe how you write", text: $draft, prompt: "Short, warm, first names; no sign-off on quick replies.",
                    height: 200, lines: 3...12, focus: $isEditing, identifier: "settings.writing-style.text"
                )
                FormActionRow {
                    Text(status)
                        .font(PlainpostTokens.Typography.footnote)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .accessibilityIdentifier("settings.writing-style.status")
                } secondary: {
                    if coordinator.style != nil {
                        FormButton("Clear", role: .destructive, identifier: "settings.writing-style.clear") {
                            try? coordinator.clear()
                            draft = ""
                        }
                    } else {
                        FormButton("Cancel") {
                            isWritingByHand = false
                            draft = ""
                            saveError = nil
                        }
                    }
                } primary: {
                    if coordinator.style != nil {
                        FormButton("Learn Again", identifier: "settings.writing-style.learn") {
                            if coordinator.style?.origin == .edited {
                                confirmsReplace = true
                            } else {
                                Task { await coordinator.learn() }
                            }
                        }
                        .disabled(coordinator.isAIOff)
                    }
                }
                errorLine(error)
            }
        } footer: {
            let lines = WritingStyleSectionText.sectionFooter(
                isEmpty: isEmpty, isAIOff: coordinator.isAIOff, providerName: coordinator.providerName,
                isNodeUser: coordinator.isNodeUser)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                ForEach(Array(lines.enumerated()), id: \.offset) { index, line in
                    Text(line)
                        .accessibilityIdentifier(isEmpty && index == 0 ? "settings.writing-style.empty" : "")
                }
            }
        }
        .onAppear { draft = coordinator.style?.text ?? "" }
        .onChange(of: coordinator.style) { _, style in
            if !isEditing { draft = style?.text ?? "" }
            if style != nil { isWritingByHand = false }
        }
        .onChange(of: isEditing) { _, editing in
            if !editing { save() }
        }
        .confirmationDialog("Replace your edited writing style?", isPresented: $confirmsReplace) {
            Button("Replace", role: .destructive) { Task { await coordinator.learn() } }
            Button("Cancel", role: .cancel) {}
        } message: {
            Text("Learning replaces the style you wrote.")
        }
    }

    @ViewBuilder private func errorLine(_ error: String?) -> some View {
        if let error {
            FormStatus(.error, error)
                .accessibilityIdentifier("settings.writing-style.error")
        }
    }

    private func save() {
        let text = draft.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.isEmpty, text != coordinator.style?.text else {
            if text.isEmpty { draft = coordinator.style?.text ?? "" }
            return
        }
        do {
            try coordinator.save(text: text)
            saveError = nil
        } catch WritingStyleValidationError.tooLong {
            saveError = "A writing style can be up to \(WritingStyle.maximumTextLength.formatted()) characters."
        } catch {
            saveError = "Your writing style couldn't be saved."
        }
    }
}
