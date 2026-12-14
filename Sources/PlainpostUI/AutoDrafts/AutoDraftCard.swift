import PlainpostCore
import SwiftUI

/// "✦ Auto Draft", on both apps: the alternatives as chips (only when there is more than one),
/// the chosen text (about six lines; a longer draft scrolls inside), Edit and Discard, in
/// compose's violet. There is no Send here; nothing leaves without going through the composer.
/// The iPhone shows it over the conversation's glass rows, the Mac under the last message.
struct AutoDraftCard: View {
    @ObservedObject var model: AutoDraftCardModel
    /// Where the card may show (`ComposeCoordinator.autoDraftPlacement(in:)`); nil: always.
    var placement: AutoDraftCardPlacement?
    let edit: () -> Void
    #if os(iOS)
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    #else
    @Environment(\.readerStackEdges) private var readerStackEdges
    #endif

    var body: some View {
        if let draft = model.draft, placement?.showsCard(draftMessageID: draft.messageID.rawValue) ?? true {
            card(draft)
        }
    }

    private func card(_ draft: AutoDraft) -> some View {
        VStack(alignment: .leading, spacing: Metrics.spacing) {
            HStack(spacing: 6) {
                Image(systemName: "sparkles").foregroundStyle(PlainpostTokens.Palette.accent)
                    .accessibilityHidden(true)
                Text("Auto Draft").font(.subheadline.weight(.semibold))
                if showsProviderCaption {
                    Text(model.providerCaption).font(.caption).foregroundStyle(.secondary)
                }
                Spacer(minLength: 0)
            }
            .accessibilityElement(children: .combine)
            if AutoDraftCardModel.showsChips(replyCount: draft.replies.count) {
                ScrollView(.horizontal, showsIndicators: false) {
                    HStack(spacing: 6) {
                        ForEach(Array(draft.replies.enumerated()), id: \.offset) { index, reply in
                            chip(reply.label, index: index)
                        }
                    }
                }
            }
            text
            // Edit and Discard together at the leading edge on the Mac; on an iPhone one under the
            // other, full width.
            ActionButtonRow(spreads: false) {
                Button("Discard") { try? model.discard() }
                    .buttonStyle(.plainpost(.secondary))
                    .accessibilityIdentifier("autoDraft.discard")
            } primary: {
                Button("Edit", action: edit)
                    .buttonStyle(.plainpost(.primary))
                    #if os(macOS)
                    .help("Edit (R)")
                    #endif
                    .accessibilityIdentifier("autoDraft.edit")
            }
            .controlSize(.regular)
        }
        .padding(14)
        .background { background }
        .overlay(RoundedRectangle(cornerRadius: Metrics.cornerRadius, style: .continuous).strokeBorder(stroke))
        #if os(macOS)
        .focusable()
        .focusEffectDisabled()
        .onKeyPress(.leftArrow) { model.moveSelection(by: -1); return .handled }
        .onKeyPress(.rightArrow) { model.moveSelection(by: 1); return .handled }
        #endif
        .accessibilityElement(children: .contain)
        .accessibilityIdentifier("autoDraft.card")
    }

    /// At accessibility sizes the iPhone's card keeps to the draft; who wrote it is in Settings › AI.
    private var showsProviderCaption: Bool {
        #if os(iOS)
        !dynamicTypeSize.isAccessibilitySize
        #else
        true
        #endif
    }

    @ViewBuilder
    private var background: some View {
        #if os(iOS)
        // Opaque, not glass: the draft is read over the mail, which mustn't show through it.
        RoundedRectangle(cornerRadius: Metrics.cornerRadius, style: .continuous)
            .fill(Color(uiColor: .secondarySystemGroupedBackground))
            .shadow(color: .black.opacity(0.12), radius: 12, y: 4)
        #else
        // In the reader it is a section of the thread's one card, which draws the card.
        RoundedRectangle(cornerRadius: Metrics.cornerRadius, style: .continuous)
            .fill(readerStackEdges == nil ? Color.secondary.opacity(0.07) : .clear)
        #endif
    }

    private var stroke: Color {
        #if os(macOS)
        readerStackEdges == nil ? Metrics.stroke : .clear
        #else
        Metrics.stroke
        #endif
    }

    private var text: some View {
        let body = Text(AutoDraftText.rendered(model.selectedBody ?? ""))
            .font(.callout)
            #if os(macOS)
            .textSelection(.enabled)
            #endif
            .fixedSize(horizontal: false, vertical: true)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityIdentifier("autoDraft.body")
        return ViewThatFits(in: .vertical) {
            body
            ScrollView { body }
        }
        .frame(maxHeight: Metrics.bodyMaxHeight)
    }

    private func chip(_ label: String, index: Int) -> some View {
        let selected = model.selectedIndex == index
        return Button { model.select(index) } label: {
            Text(label)
                .font(Metrics.chipFont)
                .lineLimit(1)
                .padding(.horizontal, Metrics.chipPadding)
                .frame(minHeight: Metrics.chipHeight)
                .background(Capsule().fill(selected ? PlainpostTokens.Palette.accent.opacity(0.16) : PlainpostTokens.Palette.softFill))
                .foregroundStyle(selected ? PlainpostTokens.Palette.accent : .primary)
                .contentShape(Capsule())
        }
        .buttonStyle(.plain)
        .accessibilityAddTraits(selected ? .isSelected : [])
        .accessibilityIdentifier("autoDraft.chip.\(index)")
    }

    private enum Metrics {
        /// About six lines; a longer draft scrolls inside, so the card never covers the mail.
        static var bodyMaxHeight: CGFloat { AutoDraftCardModel.bodyMaxHeight }
        static let spacing = PlainpostTokens.Metrics.floatingCardSpacing
        static let cornerRadius = PlainpostTokens.Metrics.floatingCardRadius
        static let stroke = PlainpostTokens.Palette.hairline
        static let chipFont = PlainpostTokens.Typography.callout
        static let chipPadding = PlainpostTokens.Metrics.chipHorizontalPadding
        static let chipHeight = PlainpostTokens.Metrics.chipHeight
    }
}

/// Where the card shows, on both apps: for the conversation's last message, with no reply
/// open or set aside there. `ComposeCoordinator.autoDraftPlacement(in:)` makes it.
struct AutoDraftCardPlacement {
    let lastMessageID: String?
    let composerOpen: Bool
    let hasParkedDraft: Bool

    func showsCard(draftMessageID: String?) -> Bool {
        AutoDraftCardModel.showsCard(
            draftMessageID: draftMessageID, lastMessageID: lastMessageID,
            composerOpen: composerOpen, hasParkedDraft: hasParkedDraft
        )
    }
}
