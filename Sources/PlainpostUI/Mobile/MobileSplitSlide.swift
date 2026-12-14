#if os(iOS)
import PlainpostCore
import SwiftUI

/// The iPhone list's conversations under their date headers ("Today", "Yesterday", "October"), as
/// the Mac list groups them: the mail list and the split pill's page of a neighbouring split lay
/// out the same rows the same way, so the page doesn't jump when the list takes over from it.
struct MobileDatedRows<Row: View>: View {
    let rows: [MessageRowModel]
    @ViewBuilder let row: (MessageRowModel, _ isLast: Bool) -> Row
    @Environment(\.plainpostNow) private var plainpostNow
    @Environment(\.calendar) private var calendar
    @Environment(\.locale) private var locale

    var body: some View {
        let lastRowID = rows.last?.id
        ForEach(MailListDateGrouping.sections(rows, now: plainpostNow(), calendar: calendar, locale: locale)) { section in
            // The title sits with its group: close over the first row, apart from the one above.
            let firstRowID = section.title == nil ? nil : section.rows.first?.id
            Section {
                ForEach(section.rows) { item in
                    row(item, item.id == lastRowID)
                        .listRowInsets(.top, item.id == firstRowID ? MailListDateHeaderMetrics.phoneFirstRowTopInset : nil)
                        // A group's last row keeps its divider, which a plain list drops at a section's end.
                        .listRowSeparator(.visible, edges: .bottom)
                }
            } header: {
                if let title = section.title {
                    Text(title)
                        .font(.footnote.weight(.semibold))
                        .foregroundStyle(.secondary)
                        .textCase(nil)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(.top, MailListDateHeaderMetrics.phoneSpaceAbove)
                        .padding(.bottom, MailListDateHeaderMetrics.phoneSpaceBelow)
                        .padding(.horizontal, MailListDateHeaderMetrics.phoneLeadingInset)
                        // Pinned under the bar, rows pass under the header's title, not its text;
                        // above that the bar's backdrop shows and fades out (no hard edge).
                        .background { MobileDateHeaderBackdrop() }
                        .listRowInsets(EdgeInsets())
                        .accessibilityAddTraits(.isHeader)
                        .accessibilityIdentifier("mailbox.dateHeader.\(section.id)")
                }
            }
        }
    }
}

/// The iPhone mail list's own look: a plain list, its first date header 16 pt under the bar's
/// buttons (`topInset` is the safe area the bar leaves), no air between sections.
struct MobileMailListChrome: ViewModifier {
    let topInset: CGFloat

    func body(content: Content) -> some View {
        content
            .listStyle(.plain)
            .environment(\.defaultMinListHeaderHeight, 0)
            // No extra air between sections: the date header's own inset is the gap.
            .listSectionSpacing(0)
            // The list starts where the bar's buttons end, not at the bar's taller edge, so the first
            // date header and a pinned one sit 16 pt under the buttons.
            // A plain list's own air above its first section goes: the header's inset is the gap.
            .contentMargins(.top, 0, for: .scrollContent)
            .safeAreaInset(edge: .top, spacing: 0) {
                Color.clear.frame(height: max(0, topInset - MailListDateHeaderMetrics.phoneBarStrip))
                    .allowsHitTesting(false)
            }
            .ignoresSafeArea(.container, edges: .top)
    }
}

/// What the page of a neighbouring split needs from the list it sits beside: the list's own empty
/// state and filters, and where its rows start.
struct MobileSplitPreviewContext: Equatable {
    let kind: MobileMailbox
    let unreadOnly: Bool
    let titles: [InboxSplitID: String]
    let overlays: [String: OptimisticMailboxOverlay]
    let topInset: CGFloat
}

/// The Inbox list following a drag on the split pill (`InboxSplitLiveSwipe`): it slides with the
/// finger, and the neighbouring split's page slides in beside it (with Reduce Motion, fades in over
/// it). Only this modifier reads the drag, so a drag frame moves the two pages and redraws nothing else.
struct MobileSplitSlide: ViewModifier {
    let swipe: InboxSplitLiveSwipe
    let previews: InboxSplitPreviews
    let context: MobileSplitPreviewContext

    func body(content: Content) -> some View {
        content
            .offset(x: swipe.offset)
            .overlay {
                if swipe.showsPreview, let target = swipe.target {
                    MobileSplitPreviewPage(
                        page: previews.page(target), split: target, context: context
                    )
                    .equatable()
                    .opacity(swipe.previewOpacity)
                    .offset(x: swipe.previewOffset)
                }
            }
            .onGeometryChange(for: CGFloat.self, of: { $0.size.width }) { swipe.pageWidth = $0 }
    }
}

/// A neighbouring split's top rows, laid out as the list lays out its own: a picture of the list
/// the drag goes to. Not interactive, and hidden from VoiceOver; the list it becomes reads aloud.
/// Equatable, so a drag frame, which only moves it, never lays its list out again.
struct MobileSplitPreviewPage: View, Equatable {
    let page: InboxSplitPreviews.Page
    let split: InboxSplitID
    let context: MobileSplitPreviewContext

    var body: some View {
        List {
            switch page {
            case .loading:
                ForEach(0..<6, id: \.self) { index in
                    MobileMessageRow(row: .mobilePlaceholder(index)).redacted(reason: .placeholder)
                        .listRowInsets(.leading, MobileMessageRow.leadingListInset)
                }
            case let .rows(rows):
                MobileDatedRows(rows: visibleRows(rows)) { row, _ in
                    MobileMessageRow(row: row, text: MailRowText(row: row))
                        .listRowInsets(.leading, MobileMessageRow.leadingListInset)
                        .listRowBackground(Color.clear)
                }
            }
        }
        .modifier(MobileMailListChrome(topInset: context.topInset))
        .scrollDisabled(true)
        .overlay {
            if case let .rows(rows) = page, visibleRows(rows).isEmpty {
                emptyState
            }
        }
        .background(Color(uiColor: .systemBackground))
        .allowsHitTesting(false)
        .accessibilityHidden(true)
    }

    private func visibleRows(_ rows: [MessageRowModel]) -> [MessageRowModel] {
        InboxSplitPreviews.visible(rows, hiding: context.overlays, unreadOnly: context.unreadOnly)
    }

    /// The list's own empty state for this split.
    private var emptyState: some View {
        let title = context.titles[split]
        let glyph = context.kind.emptyStateGlyph(unreadOnly: context.unreadOnly, splitTitle: title)
        let state = context.kind.emptyState(unreadOnly: context.unreadOnly, splitTitle: title)
        return EmptyState(state.title, systemImage: glyph.systemImage, message: state.detail, tint: glyph.tint)
    }
}
#endif
