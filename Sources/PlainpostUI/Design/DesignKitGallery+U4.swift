#if DEBUG
import SwiftUI

/// The U4 kit (mail and shell) in the gallery: rows in every style and state, the search
/// fields, the list row's chrome and the selection bar. Hover states a screenshot can't reach
/// are drawn from the look models.
struct DesignKitGalleryU4: View {
    @State private var query = "parcel"
    @FocusState private var paletteFocused: Bool

    var body: some View {
        #if os(macOS)
        HStack(alignment: .top, spacing: PlainpostTokens.Spacing.xxl) {
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) {
                rows
                listRows
            }
            .frame(width: 660, alignment: .leading)
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) {
                searchFields
                selectionBar
            }
            .frame(width: 620, alignment: .leading)
        }
        #else
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxl) {
            rows
            listRows
            searchFields
            selectionBar
        }
        #endif
    }

    private var rows: some View {
        section("Rows · PlainpostRow") {
            caption("sidebar: rest · hover · keyboard · selected · quiet · alert · label dot")
            VStack(alignment: .leading, spacing: 1) {
                PlainpostRow(icon: .symbol("tray"), title: "Inbox", style: .sidebar) { PlainpostRowCount(count: 12, style: .sidebar) }
                PlainpostRow(icon: .symbol("star"), title: "Starred", style: .sidebar)
                    .background(PlainpostTokens.RowSelection.hover, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control))
                PlainpostRow(icon: .symbol("checkmark.circle"), title: "Done", style: .sidebar, keyboardCursor: true)
                PlainpostRow(icon: .symbol("paperplane"), title: "Sent", style: .sidebar, isSelected: true)
                PlainpostRow(icon: .symbol("checklist"), title: "Agent Approvals", style: .sidebar, tone: .quiet) {
                    PlainpostRowCount(count: 2, style: .sidebar, tone: .quiet)
                }
                PlainpostRow(icon: .symbol("exclamationmark.circle"), title: "Not Sent", style: .sidebar, tone: .alert) {
                    PlainpostRowCount(count: 1, style: .sidebar, tone: .alert)
                }
                PlainpostRow(icon: .dot(MailLabelTint.color(for: "Receipts")), title: "Receipts", style: .sidebar)
            }
            .frame(width: 240)
            caption("palette: rest · highlighted with keycap · subtitle")
            VStack(alignment: .leading, spacing: 0) {
                PlainpostRow(systemImage: "square.and.pencil", title: "Compose", style: .palette) { Keycap("C", on: .overlay) }
                PlainpostRow(systemImage: "tray.and.arrow.down", title: "Move to…", style: .palette, isSelected: true) {
                    Keycap("↩", on: .overlay)
                }
                PlainpostRow(systemImage: "tag.fill", title: "Receipts", subtitle: "Added by a rule", style: .palette)
            }
            .padding(PlainpostTokens.Spacing.xs)
            .frame(width: 420)
            .plainpostSurface(.overlay, radius: PlainpostTokens.Radius.card)
            caption("list · command (iPhone)")
            VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                PlainpostRow(icon: .symbol("folder"), title: "Archive", style: .list) { PlainpostRowCount(count: 3, style: .list) }
                PlainpostRow(icon: nil, title: "All accounts", style: .list) { PlainpostRowCheckmark(isOn: true) }
                PlainpostRow(systemImage: "magnifyingglass", title: "Search", style: .command)
            }
            .frame(width: 320)
        }
    }

    private var listRows: some View {
        section("List row chrome · listRowChrome") {
            ForEach(Array(listStates.enumerated()), id: \.offset) { _, state in
                let look = ListRowChromeLook.look(selected: state.selected, inSelection: state.inSelection, hovered: state.hovered)
                Text(state.title)
                    .font(PlainpostTokens.Typography.body)
                    .padding(.leading, PlainpostTokens.Spacing.l)
                    .frame(width: 420, height: 38, alignment: .leading)
                    .background { if let fill = look.fill { fill } }
                    .overlay(alignment: .leading) {
                        if look.showsBar {
                            PlainpostTokens.Palette.selectionBar.frame(width: PlainpostTokens.Shell.selectionBarWidth)
                        }
                    }
            }
        }
    }

    private var listStates: [(title: String, selected: Bool, inSelection: Bool, hovered: Bool)] {
        [("rest", false, false, false), ("hovered", false, false, true), ("in the bulk selection", false, true, false),
         ("selected", true, false, false)]
    }

    private var searchFields: some View {
        section("Search fields · SearchField") {
            caption("inline: rest · focused")
            SearchField(style: .inline, clear: {}) { Text("parcel").frame(maxWidth: .infinity, alignment: .leading) }
                .frame(width: 360)
            SearchField(style: .inline, isFocused: true, clear: {}) { Text("from:maria").frame(maxWidth: .infinity, alignment: .leading) }
                .frame(width: 360)
            caption("palette")
            SearchField("Move to folder…", text: $query, isFocused: $paletteFocused)
                .frame(width: 420)
                .plainpostSurface(.overlay, radius: PlainpostTokens.Radius.card)
            #if os(iOS)
            caption("glass (Command)")
            SearchField(style: .glass) { TextField("Tap to type…", text: .constant("")) }
                .frame(width: 320)
            #endif
        }
    }

    private var selectionBar: some View {
        section("Selection bar · MailSelectionBar") {
            MailSelectionBar(model: MailSelectionBarModel(count: 3, allStarred: false), perform: { _ in }, clear: {})
                .frame(width: 600)
        }
    }

    private func section<Content: View>(_ title: String, @ViewBuilder content: () -> Content) -> some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.m) {
            SectionHeader(title.uppercased())
            content()
        }
    }

    private func caption(_ text: String) -> some View {
        Text(text)
            .font(PlainpostTokens.Typography.caption)
            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
    }
}
#endif
