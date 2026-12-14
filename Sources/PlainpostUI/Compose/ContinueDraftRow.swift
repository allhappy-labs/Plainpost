import SwiftUI

/// Continue Draft, on both apps: a draft the conversation already has (`ComposeCoordinator.DraftOffer`), in the
/// reply's place. The Mac shows it where the inline reply goes, the iPhone over the conversation's glass rows. One
/// whose save failed (a reply set aside on the Mac) says so and offers Discard too.
struct ContinueDraftRow: View {
    let offer: ComposeCoordinator.DraftOffer
    let continueDraft: () -> Void
    var discard: (() -> Void)? = nil
    #if os(macOS)
    @Environment(\.readerStackEdges) private var readerStackEdges
    #endif

    var body: some View {
        HStack(spacing: PlainpostTokens.Spacing.m) {
            Image(systemName: offer.isSaved ? "square.and.pencil" : "exclamationmark.triangle.fill")
                .foregroundStyle(offer.isSaved ? AnyShapeStyle(PlainpostTokens.Palette.secondaryText) : AnyShapeStyle(PlainpostTokens.Palette.statusWarning))
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                Text(offer.title)
                    .font(PlainpostTokens.Typography.callout.weight(.semibold))
                Text(offer.preview)
                    .font(PlainpostTokens.Typography.callout)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .lineLimit(1)
            }
            Spacer(minLength: PlainpostTokens.Spacing.m)
            if let discard {
                Button("Discard", role: .destructive, action: discard)
                    .accessibilityIdentifier("compose.discardParkedDraft")
            }
            Button("Continue Draft", action: continueDraft)
                .buttonStyle(.plainpost(.primary))
                .accessibilityIdentifier("compose.continueDraft")
        }
        .padding(PlainpostTokens.Spacing.m)
        .modifier(ContinueDraftPanel(drawsPanel: drawsPanel))
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("compose.parkedDraft")
    }

    /// A section of the Mac reader's card stack draws no panel of its own.
    private var drawsPanel: Bool {
        #if os(macOS)
        readerStackEdges == nil
        #else
        true
        #endif
    }
}

/// Continue Draft's own panel: the Mac's outside the reader's card stack; the iPhone's opaque over the mail, as the
/// Auto Draft card is.
private struct ContinueDraftPanel: ViewModifier {
    let drawsPanel: Bool

    func body(content: Content) -> some View {
        if drawsPanel {
            #if os(iOS)
            content.background {
                RoundedRectangle(cornerRadius: PlainpostTokens.Metrics.floatingCardRadius, style: .continuous)
                    .fill(Color(uiColor: .secondarySystemGroupedBackground))
                    .shadow(color: .black.opacity(0.12), radius: 12, y: 4)
            }
            .overlay(
                RoundedRectangle(cornerRadius: PlainpostTokens.Metrics.floatingCardRadius, style: .continuous)
                    .strokeBorder(PlainpostTokens.Palette.hairline)
            )
            #else
            content.plainpostSurface(.panel)
            #endif
        } else {
            content
        }
    }
}

/// Keeps the coordinator's offer for the shown conversation current, on both apps: it reads the conversation's saved
/// reply as the thread shows, as its messages or drafts change, and as the saved replies (`ReplyDraftMarkers`) do.
struct ThreadDraftOfferRefresh: ViewModifier {
    @ObservedObject var compose: ComposeCoordinator
    @ObservedObject var markers: ReplyDraftMarkers
    let thread: ThreadDetailModel?

    private struct Key: Equatable {
        let messages: [String]
        let drafts: [String]
        let saved: Set<String>
    }

    func body(content: Content) -> some View {
        content.task(id: Key(
            messages: thread?.messages.map(\.id) ?? [],
            drafts: thread?.drafts.map { "\($0.id)|\($0.localDraftID ?? "")" } ?? [],
            saved: markers.threadIDs
        )) {
            compose.refreshDraftOffer(in: thread)
        }
    }
}
