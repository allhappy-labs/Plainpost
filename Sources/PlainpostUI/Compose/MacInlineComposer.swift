#if os(macOS)
import PlainpostCore
import SwiftUI

/// The Mac's reply in the thread: the compose surface as a card under the message it answers.
/// ✕ closes it (the draft is kept), ⌥⌘↩ moves it into a window.
struct MacInlineComposer: View {
    let composer: ComposerViewModel
    let aiMenu: ComposeAIMenuModel?
    let suggestions: RecipientSuggestionProvider
    let close: () -> Void
    let popOut: () -> Void
    let discard: () -> Void
    var takesAIDraftOnOpen: () -> Bool = { false }
    /// The mailbox window this reply is in: it marks the conversation Done after ⇧⌘↩.
    var doneOriginWindowID: UUID? = nil
    /// ↩ ▾: Reply, Reply All or Forward in place.
    var replyModes: ReplyModeControls? = nil
    @Environment(\.colorScheme) private var colorScheme
    @Environment(\.readerStackEdges) private var readerStackEdges

    var body: some View {
        ComposeSurface(
            composer: composer,
            aiMenu: aiMenu,
            suggestions: suggestions,
            style: .inline,
            close: close,
            popOut: popOut,
            doneOriginWindowID: doneOriginWindowID,
            takesAIDraftOnOpen: takesAIDraftOnOpen,
            discard: discard,
            replyModes: replyModes
        )
        // No fixed height: the body sizes to its text (`ComposeBodySizing.grows`), 80 pt of
        // writing room empty and up to 60% of the reader, so an empty reply isn't a tall blank card.
        // In the reader it is a section of the thread's one card (`ReaderCardStack`), which
        // draws the card. Elsewhere, a card lifted off the reader at the reader's message-card
        // radius: a step lighter with a 1 pt edge in dark, white with a light edge and a soft
        // shadow in light.
        .modifier(InlineReplyOwnCard(drawsCard: readerStackEdges == nil, colorScheme: colorScheme))
        // People mailed since the history was read show up, and new groups count.
        .task { await suggestions.refreshIfStale() }
    }
}

/// The inline reply's own card, outside the reader's card stack only.
private struct InlineReplyOwnCard: ViewModifier {
    let drawsCard: Bool
    let colorScheme: ColorScheme

    func body(content: Content) -> some View {
        if drawsCard {
            content
                .clipShape(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous))
                .overlay {
                    RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous)
                        .strokeBorder(PlainpostTokens.Palette.cardStroke, lineWidth: 1)
                }
                .shadow(color: .black.opacity(colorScheme == .dark ? 0.28 : 0.06), radius: 12, y: 3)
                .padding(.vertical, 4)
        } else {
            content
        }
    }
}

#endif
