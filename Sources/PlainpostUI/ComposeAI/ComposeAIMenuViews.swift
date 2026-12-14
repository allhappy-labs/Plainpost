import SwiftUI

/// The writing menu's progress, failure, notice, or Undo for the text it replaced.
struct ComposeAIStatusRow: View {
    @ObservedObject private var model: ComposeAIMenuModel
    private let composer: ComposerViewModel
    /// "AI changed your text" with Undo once AI's text is in. The iPhone leaves it out: its AI
    /// text waits for Keep or Undo in the AI bar first, so that question is already answered.
    private let offersUndo: Bool

    init(model: ComposeAIMenuModel, offersUndo: Bool = true) {
        _model = ObservedObject(wrappedValue: model)
        composer = model.composer
        self.offersUndo = offersUndo
    }

    var body: some View {
        if let progress = model.progressText {
            Group {
                if progress == ComposeAIMenuModel.draftProgress {
                    // "Drafting a reply with AI…" and Stop on one line where both fit whole;
                    // else Stop under the words.
                    ValueActionRow(spacing: PlainpostTokens.Spacing.s) {
                        progressRow(progress)
                    } action: {
                        Button("Stop") { model.cancelDraftReply() }
                            .buttonStyle(.plainpost(.quiet, size: .small))
                            .accessibilityIdentifier("compose.ai.stop-draft")
                    }
                } else {
                    progressRow(progress)
                }
            }
            .padding(.horizontal, PlainpostTokens.Spacing.l)
            .frame(minHeight: 44)
        } else if let failure = model.failure {
            line(StatusMessage(.error, failure, size: .compact), identifier: "compose.ai-failure")
        } else if let notice = model.notice {
            line(StatusMessage(.info, notice, size: .compact), identifier: "compose.ai-notice")
        } else if offersUndo, model.showsUndo, let undo = model.undo {
            // The message and Undo on one line where both fit whole; else Undo under it.
            ValueActionRow(spacing: PlainpostTokens.Spacing.s, stackedSpacing: 0) {
                StatusMessage(.neutral, undo.message, systemImage: "sparkles", size: .compact)
            } action: {
                Button("Undo", action: model.undoLastChange)
                    .buttonStyle(.plainpost(.quiet, size: .small))
                    .frame(minHeight: 44)
                    .accessibilityIdentifier("compose.ai-undo")
            }
            .padding(.horizontal, PlainpostTokens.Spacing.l)
        }
    }

    private func progressRow(_ progress: String) -> some View {
        LoadingRow(progress, style: .shimmer, systemImage: "sparkles")
            .accessibilityIdentifier("compose.ai-progress")
    }

    private func line(_ message: StatusMessage, identifier: String) -> some View {
        message
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.horizontal, PlainpostTokens.Spacing.l)
            .padding(.vertical, PlainpostTokens.Spacing.s)
            .accessibilityIdentifier(identifier)
    }
}

/// The writing menu's two questions: Adjust's instruction, and whether Draft reply may
/// replace text. These are alerts, not dialogs: a confirmationDialog nested in the iPhone
/// sheet drops its Cancel (see `MobileComposeSheet`).
struct ComposeAIAlerts: ViewModifier {
    @ObservedObject var model: ComposeAIMenuModel

    func body(content: Content) -> some View {
        content
            .alert("Adjust with AI", isPresented: $model.isAskingForInstruction) {
                TextField("Describe the change", text: $model.instruction)
                    .accessibilityIdentifier("compose.ai-adjust-field")
                Button("Rewrite") { model.submitInstruction() }
                Button("Cancel", role: .cancel) { model.instruction = "" }
            } message: {
                Text("Only your text is sent, never the quoted message.")
            }
            .alert("Replace your message with an AI draft?", isPresented: $model.isConfirmingDraftReply) {
                Button("Replace with AI Draft") { Task { await model.runDraftReply() } }
                Button("Cancel", role: .cancel) {}
            } message: {
                Text("Recipients, subject and attachments stay. You can undo this.")
            }
    }
}

extension View {
    /// The writing menu's alerts, when this composer has a menu.
    @ViewBuilder
    func composeAIAlerts(_ model: ComposeAIMenuModel?) -> some View {
        if let model {
            modifier(ComposeAIAlerts(model: model))
        } else {
            self
        }
    }
}
