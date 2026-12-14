import SwiftUI

extension SettingsRootList {
    /// The list a selection-driven host shows. Mac: Plainpost's own sidebar, drawn by hand, not
    /// a sidebar `List`: macOS 26 bolds every text in the chosen row, so an account's subtitle
    /// went semibold (r2, r10), whatever font it was given. iPad: the system's sidebar list.
    @ViewBuilder var selectionList: some View {
        #if os(macOS)
        SettingsSidebar(selection: $selection, groups: sidebarGroups)
        #else
        List(selection: $selection) { groups }
            .listStyle(.sidebar)
            .scrollContentBackground(.hidden)
            .settingsSidebarRowSize()
        #endif
    }

    #if os(macOS)
    /// The Mac sidebar's groups and rows, in order: the accounts and Add Account, then each
    /// titled group's pages.
    var sidebarGroups: [SettingsSidebarGroup] {
        shownGroups.map { group in
            SettingsSidebarGroup(
                id: group.rawValue,
                title: group.title,
                items: (group == .accounts
                    ? accountRows.map(SettingsSidebarItem.init(account:)) + [SettingsSidebarItem(section: .accounts)]
                    : []) + sections(in: group).map(SettingsSidebarItem.init(section:))
            )
        }
    }
    #endif
}

#if os(macOS)
struct SettingsSidebarItem: Identifiable, Equatable {
    let destination: PlainpostSettingsDestination
    let title: String
    var subtitle: String?
    let systemImage: String
    let accessibilityIdentifier: String
    var needsAttention = false
    var id: PlainpostSettingsDestination { destination }

    init(account row: SettingsAccountRow) {
        destination = row.destination
        title = row.title
        subtitle = row.subtitle
        systemImage = SettingsSymbols.account
        accessibilityIdentifier = row.accessibilityIdentifier
        needsAttention = row.needsAttention
    }

    init(section: PlainpostSettingsSection) {
        destination = .section(section)
        title = section.title
        systemImage = section.systemImage
        accessibilityIdentifier = SettingsRootList.identifier(section)
    }
}

struct SettingsSidebarGroup: Identifiable {
    let id: String
    let title: String?
    let items: [SettingsSidebarItem]
}

/// The Mac settings sidebar: System Settings' metrics (28 pt rows, 16 pt glyphs, 11 pt
/// group headers) with the drawer's selection (one accent-tinted fill, 6 pt radius). Only the
/// chosen row's title goes semibold; its subtitle stays regular grey. ↑ and ↓ move the choice.
struct SettingsSidebar: View {
    @Binding var selection: PlainpostSettingsDestination?
    let groups: [SettingsSidebarGroup]
    @FocusState private var isFocused: Bool

    static let rowHeight: CGFloat = 28
    static let accountRowHeight: CGFloat = 40

    private var items: [SettingsSidebarItem] { groups.flatMap(\.items) }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 0) {
                ForEach(groups) { group in
                    if let title = group.title {
                        // In line with the rows' glyphs: the row's own inset plus a point.
                        Text(title)
                            .font(PlainpostTokens.Typography.sectionHeader)
                            .foregroundStyle(PlainpostTokens.Palette.tertiaryText)
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .padding(EdgeInsets(
                                top: group.id == groups.first?.id ? 4 : 14,
                                leading: PlainpostTokens.Spacing.s + 1,
                                bottom: PlainpostTokens.Spacing.xs,
                                trailing: 0
                            ))
                            .accessibilityAddTraits(.isHeader)
                    }
                    ForEach(group.items) { item in
                        row(item)
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        // The column's margins as the scroll view's content margins: padding on the content
        // itself was dropped, so rows and headers ran to the window's edge.
        .contentMargins(.horizontal, PlainpostTokens.Spacing.s + PlainpostTokens.Spacing.xxs, for: .scrollContent)
        .contentMargins(.top, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs, for: .scrollContent)
        .contentMargins(.bottom, PlainpostTokens.Spacing.m, for: .scrollContent)
        .scrollContentBackground(.hidden)
        .focusable()
        .focusEffectDisabled()
        .focused($isFocused)
        .onKeyPress(.downArrow) { move(by: 1) }
        .onKeyPress(.upArrow) { move(by: -1) }
    }

    private func move(by offset: Int) -> KeyPress.Result {
        guard let next = Self.destination(from: selection, by: offset, in: items.map(\.destination)) else {
            return .ignored
        }
        selection = next
        return .handled
    }

    /// The row ↑ (-1) or ↓ (+1) chooses: clamped at the ends; with nothing chosen, the first
    /// (↓) or the last (↑).
    static func destination(
        from current: PlainpostSettingsDestination?, by offset: Int, in destinations: [PlainpostSettingsDestination]
    ) -> PlainpostSettingsDestination? {
        guard !destinations.isEmpty else { return nil }
        let index = destinations.firstIndex { $0 == current } ?? (offset > 0 ? -1 : destinations.count)
        return destinations[min(max(index + offset, 0), destinations.count - 1)]
    }

    private func row(_ item: SettingsSidebarItem) -> some View {
        let isSelected = selection == item.destination
        return Button {
            selection = item.destination
            isFocused = true
        } label: {
            HStack(spacing: PlainpostTokens.Spacing.s) {
                IconTile(symbol: item.systemImage, size: .small, style: .glyph(isSelected: isSelected))
                VStack(alignment: .leading, spacing: 1) {
                    Text(item.title)
                        .font(PlainpostTokens.Typography.body.weight(isSelected ? .semibold : .regular))
                        .foregroundStyle(PlainpostTokens.Palette.primaryText)
                        .lineLimit(1)
                        .truncationMode(.middle)
                    if let subtitle = item.subtitle {
                        SettingsAccountSubtitle(text: subtitle)
                    }
                }
                Spacer(minLength: 0)
                if item.needsAttention {
                    SettingsAttentionMark()
                }
            }
            .padding(.horizontal, PlainpostTokens.Spacing.s)
            .frame(height: item.subtitle == nil ? Self.rowHeight : Self.accountRowHeight)
            .frame(maxWidth: .infinity, alignment: .leading)
            .background {
                if isSelected {
                    RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control, style: .continuous)
                        .fill(PlainpostTokens.Palette.selectionFill)
                }
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .help(item.title)
        .accessibilityIdentifier(item.accessibilityIdentifier)
        .accessibilityAddTraits(isSelected ? .isSelected : [])
    }
}
#endif

