import Parley
import SwiftUI

/// The conversation's lines' phases.
extension AIStatusPhase {
    /// The summary's line: "Summarizing…" while it's written, then its text; nothing otherwise.
    static func summary(_ line: ThreadSummaryLine?) -> AIStatusPhase {
        switch line {
        case .loading: .working("Summarizing…")
        case .text: .done
        case nil: .hidden
        }
    }

    /// The translation's line: "Translating 1 of 3…" while it runs, then the result or why it
    /// didn't happen; nothing while the original shows.
    static func translation(progressText: String?, isTranslated: Bool, failure: String?) -> AIStatusPhase {
        if let progressText {
            return .working(TranslationStatusLine.label(sourceLanguageName: nil, progressText: progressText))
        }
        return isTranslated || failure != nil ? .done : .hidden
    }
}

/// The conversation's AI summary as an AI status line, in full however many lines it takes. The summary is the model's
/// text as written, a shimmering "Summarizing…" while it's written; a failure hides it. A tap
/// (or I on the Mac) opens the full summary in the conversation's chat.
struct ThreadSummaryStatusLine: View {
    static let identifier = "mailbox.reader.summary"
    static let loadingIdentifier = "mailbox.reader.summary.loading"
    /// No limit: the summary shows in full under the subject (Mac) or over the newest message
    /// (iPhone).
    static let lineLimit: Int? = nil
    @ObservedObject var summaries: ThreadSummaryModel
    let openSummary: () -> Void

    var body: some View {
        AIStatusLine(
            systemImage: "sparkles",
            phase: .summary(summaries.line),
            workingIdentifier: Self.loadingIdentifier
        ) {
            if case let .text(text) = summaries.line {
                Button(action: openSummary) {
                    Text(text)
                        .foregroundStyle(.secondary)
                        // The whole summary, wrapped to as many lines as it takes, on both
                        // apps: cut to one line on the Mac it ended mid-sentence in "…".
                        .lineLimit(Self.lineLimit)
                        .multilineTextAlignment(.leading)
                        .fixedSize(horizontal: false, vertical: true)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityHint("Opens the full summary in the conversation's chat")
                .accessibilityIdentifier(Self.identifier)
            }
        }
    }
}

/// The conversation's translation as an AI status line: "Translating 1 of 3…" while it runs,
/// then "Translated from German · Show original"; a failure says why in the same place.
struct TranslationStatusLine: View {
    @ObservedObject var translation: ThreadTranslationViewModel
    let sourceLanguageName: String?

    static func label(sourceLanguageName: String?, progressText: String?) -> String {
        if let progressText {
            return "Translating \(progressText)…"
        }
        if let sourceLanguageName {
            return "Translated from \(sourceLanguageName)"
        }
        return "Translated"
    }

    private var isTranslated: Bool { translation.displayMode == .translated }

    var body: some View {
        AIStatusLine(
            systemImage: !isTranslated && translation.statusMessage != nil ? "exclamationmark.triangle" : "translate",
            phase: .translation(
                progressText: translation.progressText, isTranslated: isTranslated, failure: translation.statusMessage
            ),
            workingIdentifier: "conversation.translation-pill"
        ) {
            if isTranslated {
                // "Translated from German · Show original" on one line where it fits whole; else
                // the words on the full width and "Show original" under them, no separator. Not
                // ValueActionRow: that one pushes the action to the trailing edge, and here the
                // link follows the words.
                ViewThatFits(in: .horizontal) {
                    HStack(alignment: .firstTextBaseline, spacing: 6) {
                        translatedText
                            .lineLimit(1)
                        Text("·")
                            .foregroundStyle(.tertiary)
                            .accessibilityHidden(true)
                        showOriginalButton
                            .lineLimit(1)
                    }
                    .fixedSize()
                    VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs) {
                        translatedText
                            .fixedSize(horizontal: false, vertical: true)
                        showOriginalButton
                            .fixedSize(horizontal: false, vertical: true)
                    }
                }
                .accessibilityElement(children: .contain)
                .accessibilityIdentifier("conversation.translation-pill")
            } else if let reason = translation.statusMessage {
                Text(reason)
                    .foregroundStyle(.secondary)
                    .accessibilityIdentifier("conversation.translation-failure")
            }
        }
    }

    private var translatedText: some View {
        Text(Self.label(sourceLanguageName: sourceLanguageName, progressText: nil))
            .foregroundStyle(.secondary)
    }

    private var showOriginalButton: some View {
        Button("Show original") { translation.showOriginal() }
            .buttonStyle(.borderless)
            #if os(macOS)
            // A link in the line, as the iPhone's tinted button reads.
            .foregroundStyle(.tint)
            #endif
            .accessibilityIdentifier("conversation.translation-pill.show-original")
    }
}

/// The translation's line for a host that doesn't observe the ✦ pane's model: it names the
/// conversation's language as the pane detected it.
struct ConversationTranslationStatusLine: View {
    @ObservedObject var conversationAI: ConversationAIPaneModel

    var body: some View {
        TranslationStatusLine(translation: conversationAI.translation, sourceLanguageName: conversationAI.sourceLanguageName)
    }
}
