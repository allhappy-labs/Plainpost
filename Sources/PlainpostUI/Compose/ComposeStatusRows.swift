import SwiftUI
import PlainpostCore

/// Below compose's fields, on both apps: a reply's quote toggle (the iPhone's page), the
/// attachments, the files being read, the reply being prepared, AI's progress or result, a
/// forward's files loading, a draft conflict's choices, and (where the footer doesn't carry it)
/// what the composer reports.
struct ComposeStatusRows: View {
    @Bindable var composer: ComposerViewModel
    let aiMenu: ComposeAIMenuModel?
    /// "AI changed your text" with Undo. The iPhone leaves it out: its AI text waits for Keep or
    /// Undo in the AI bar first, so that question is already answered.
    var offersAIUndo = true
    /// The iPhone's page offers •••; its card and the Mac leave the quote as it is.
    var showsQuoteToggle = false
    var isPreparingPhotos = false
    /// The status line here (the iPhone); the Mac's sits in its footer.
    var reportsStatus = false
    /// Where the rows' text starts (the Mac reader's text column); nil keeps compose's margin.
    var leading: CGFloat? = nil

    var body: some View {
        // A reopened saved draft already holds its quote, so it has nothing to toggle.
        if showsQuoteToggle, let reply = composer.replyContext, !reply.quotedBody.isEmpty {
            // •••, as in Superhuman: the quoted message goes below the reply when it's sent; a
            // tap leaves it out.
            Toggle(isOn: $composer.includesQuotedHistory) {
                Text("•••")
                    .font(PlainpostTokens.Typography.footnote.weight(.bold))
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .padding(.horizontal, PlainpostTokens.Spacing.xs)
                    .frame(minWidth: ComposeStatusRowsMetrics.quoteToggleWidth, minHeight: ComposeStatusRowsMetrics.quoteToggleHeight)
                    .background(PlainpostTokens.Palette.softFill, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.tag, style: .continuous))
                    .opacity(composer.includesQuotedHistory ? 1 : 0.4)
            }
            .toggleStyle(.button)
            .buttonStyle(.plain)
            .frame(maxWidth: .infinity, minHeight: ComposeStatusRowsMetrics.quoteRowHeight, alignment: .leading)
            .padding(.leading, leading ?? PlainpostTokens.Metrics.pageMargin)
            .padding(.trailing, PlainpostTokens.Metrics.pageMargin)
            .accessibilityLabel("Quote \(reply.senderName)'s message")
            .accessibilityIdentifier("compose.quote.\(reply.sourceMessageID.rawValue)")
        }
        if !composer.attachmentItems.isEmpty {
            ComposeAttachmentStrip(
                items: composer.attachmentItems,
                data: { [composer] id in composer.attachmentData(id: id) },
                remove: { [composer] item in composer.attachments.removeAll { $0.id == item.id } }
            )
        }
        if isPreparingPhotos {
            row(LoadingRow("Preparing attachments…"))
                .accessibilityIdentifier("compose.preparingPhotos")
        }
        if let progress = composer.attachmentImport {
            // An iCloud file that isn't on the iPhone yet downloads here.
            row(
                ProgressView(value: Double(progress.completed), total: Double(progress.total)) {
                    Text(progress.total == 1
                        ? "Attaching \(progress.filename)…"
                        : "Attaching \(progress.filename) (\(progress.completed + 1) of \(progress.total))…")
                        .lineLimit(1)
                }
                .font(PlainpostTokens.Typography.footnote)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            )
            .accessibilityIdentifier("compose.attaching")
        }
        if composer.isPreparingContext {
            row(LoadingRow(ComposerViewModel.preparingContextStatus))
                .accessibilityIdentifier("compose.preparing")
        }
        if let aiMenu { ComposeAIStatusRow(model: aiMenu, offersUndo: offersAIUndo) }
        if composer.isLoadingForwardAttachments {
            row(LoadingRow("Loading the forwarded files…"))
        }
        // A save refused by the draft's revision (#37): what happened and keep mine / keep both, on both apps.
        if let conflict = composer.draftConflict {
            row(ComposeDraftConflictRow(composer: composer, conflict: conflict))
        }
        // Only something to report (a failure, a forward's missing files), not the standing
        // "Unsaved changes": the header says where the draft stands.
        if reportsStatus, let message = composer.reportedStatusMessage {
            ComposeStatusLine(kind: composer.statusKind, message: message)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.leading, leading ?? PlainpostTokens.Metrics.pageMargin)
                .padding(.trailing, PlainpostTokens.Metrics.pageMargin)
                .padding(.vertical, PlainpostTokens.Spacing.s)
        }
    }

    private func row(_ content: some View) -> some View {
        content
            .padding(.leading, leading ?? PlainpostTokens.Metrics.pageMargin)
            .padding(.trailing, PlainpostTokens.Metrics.pageMargin)
            .padding(.vertical, ComposeStatusRowsMetrics.rowVerticalPadding)
    }
}

/// What compose reports, in a row or its footer: the words in the kind's colour when they say
/// something failed or needs a look (with its glyph), else secondary.
struct ComposeStatusLine: View {
    let kind: StatusKind
    let message: String
    var lineLimit: Int? = nil

    var body: some View {
        StatusMessage(kind, message, showsGlyph: kind == .error || kind == .warning, size: .compact)
            .lineLimit(lineLimit)
            .accessibilityIdentifier("compose.status")
    }
}

/// The rows' measures; the platform forks live here.
enum ComposeStatusRowsMetrics {
    static let rowVerticalPadding: CGFloat = {
        #if os(macOS)
        PlainpostTokens.Spacing.s
        #else
        PlainpostTokens.Spacing.m
        #endif
    }()
    static let quoteToggleWidth: CGFloat = 30
    static let quoteToggleHeight: CGFloat = 18
    static let quoteRowHeight: CGFloat = 36
}
