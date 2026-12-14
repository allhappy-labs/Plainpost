import SwiftUI

extension View {
    /// A settings form. Mac: Plainpost's own grouped style (`SettingsFormStyle`): white cards
    /// with a hairline on the grey settings canvas, 38 pt rows, a left-aligned 640 pt column.
    /// The native grouped `Form` on macOS 26 won't take a card fill or border, so its groups
    /// vanished on light (r6, r10). iOS: the system's inset-grouped form.
    func settingsFormStyle() -> some View {
        #if os(macOS)
        formStyle(SettingsFormStyle())
        #else
        formStyle(.grouped)
        #endif
    }
}

#if os(macOS)
/// The Mac settings form: each `Section` is a `SettingsGroup` card under its 12 pt header, with
/// its footer under the card; a section with no rows (a page header) draws no card. Controls
/// stay native: toggles, pickers and labelled values lay out as rows (label left, control
/// right) through the row styles this applies.
///
/// `layout` `.page` is a Settings page's 640 pt column from the sidebar; `.sheet` fills a sheet
/// with its margins (`PlainpostForm(layout: .sheet)`).
struct SettingsFormStyle: FormStyle {
    var layout: PlainpostFormLayout = .page

    func makeBody(configuration: Configuration) -> some View {
        ScrollView {
            VStack(alignment: .leading, spacing: SettingsGroupSpacing.betweenGroups) {
                ForEach(sections: configuration.content) { section in
                    SettingsFormSection(section: section)
                }
            }
            .frame(maxWidth: layout == .page ? SettingsGroupMetrics.columnWidth : .infinity, alignment: .leading)
            .padding(.leading, layout == .page ? SettingsGroupMetrics.columnLeading : SettingsGroupMetrics.sheetMargin)
            .padding(.trailing, layout == .page ? SettingsGroupMetrics.columnTrailing : SettingsGroupMetrics.sheetMargin)
            .padding(.top, layout == .page ? SettingsGroupMetrics.columnTop : SettingsGroupMetrics.sheetMargin)
            .padding(.bottom, layout == .page ? SettingsGroupMetrics.columnBottom : SettingsGroupMetrics.sheetMargin)
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .scrollContentBackground(.hidden)
        .background(PlainpostTokens.Palette.settingsCanvas)
        .labeledContentStyle(SettingsRowLabeledContentStyle())
        .environment(\.settingsRowLayout, true)
    }
}

/// The Mac settings column's measures.
enum SettingsGroupMetrics {
    /// The cards' widest (System Settings' column, r10).
    static let columnWidth: CGFloat = 640
    /// The column's gutter from the sidebar's edge.
    static let columnLeading: CGFloat = 32
    static let columnTrailing: CGFloat = 24
    /// The column's margins above the page header and under the last group.
    static let columnTop: CGFloat = PlainpostTokens.Spacing.xl
    static let columnBottom: CGFloat = PlainpostTokens.Spacing.xxl + PlainpostTokens.Spacing.s
    /// A sheet's margins round the form (`PlainpostFormLayout.sheet`).
    static let sheetMargin: CGFloat = 20
    /// The settings window's content width: the sidebar, its hairline, and the column with its
    /// margins, so the column fills the page with nothing left over on the right.
    static var windowWidth: CGFloat {
        SettingsWorkspace.sidebarWidth + 1 + columnLeading + columnWidth + columnTrailing
    }
    /// A row's height: 36–40 pt, as System Settings' (r10: 50 pt rows read as iPhone).
    static let rowHeight: CGFloat = 38
    static let rowHorizontalInset: CGFloat = 12
    static let cornerRadius: CGFloat = PlainpostTokens.Radius.card
}

private struct SettingsFormSection: View {
    let section: SectionConfiguration

    var body: some View {
        VStack(alignment: .leading, spacing: SettingsGroupSpacing.headerToCard) {
            if !section.header.isEmpty {
                section.header
                    .font(PlainpostTokens.Typography.sectionHeader)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .padding(.leading, SettingsGroupMetrics.rowHorizontalInset)
            }
            if !section.content.isEmpty {
                SettingsGroup {
                    ForEach(section.content) { row in
                        if row.id != section.content.first?.id {
                            SettingsGroupDivider()
                        }
                        SettingsGroupRow { row }
                    }
                }
            }
            if !section.footer.isEmpty {
                section.footer
                    .font(PlainpostTokens.Typography.footnote)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .fixedSize(horizontal: false, vertical: true)
                    .padding(.horizontal, section.content.isEmpty ? 0 : SettingsGroupMetrics.rowHorizontalInset)
                    .padding(.top, section.content.isEmpty ? 0 : 2)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
        }
    }
}

/// One settings group: a 10 pt rounded card on the settings canvas, white with a hairline on
/// light, a raised grey on dark, rows split by inset hairlines.
struct SettingsGroup<Content: View>: View {
    @ViewBuilder var content: Content
    @Environment(\.colorSchemeContrast) private var systemContrast
    @Environment(\.mailAccessibilityPreviewOverrides) private var previewOverrides

    var body: some View {
        let increasedContrast = previewOverrides.increasedContrast ?? (systemContrast == .increased)
        let shape = RoundedRectangle(cornerRadius: PlainpostTokens.Radius.card, style: .continuous)
        VStack(alignment: .leading, spacing: 0) { content }
            .frame(maxWidth: .infinity, alignment: .leading)
            .background(shape.fill(PlainpostTokens.Palette.cardSurface))
            .overlay {
                shape.strokeBorder(
                    increasedContrast ? PlainpostTokens.Palette.primaryText.opacity(0.55) : PlainpostTokens.Palette.cardStroke,
                    lineWidth: increasedContrast ? 2 : 1
                )
            }
            .clipShape(shape)
    }
}

/// A row in a `SettingsGroup`: 38 pt at least, 12 pt in from the card's edges.
struct SettingsGroupRow<Content: View>: View {
    @ViewBuilder var content: Content

    var body: some View {
        content
            .font(PlainpostTokens.Typography.body)
            .frame(maxWidth: .infinity, minHeight: SettingsGroupMetrics.rowHeight - 14, alignment: .leading)
            .padding(.horizontal, SettingsGroupMetrics.rowHorizontalInset)
            .padding(.vertical, 7)
    }
}

/// The hairline between two rows of a group, inset from the leading edge as System Settings'.
struct SettingsGroupDivider: View {
    var body: some View {
        Rectangle()
            .fill(PlainpostTokens.Palette.stackDivider)
            .frame(height: 1)
            .padding(.leading, SettingsGroupMetrics.rowHorizontalInset)
    }
}

/// A labelled value as a settings row: the label (and a secondary line under it, when the
/// label has two texts) on the left, the value trailing in secondary text.
struct SettingsRowLabeledContentStyle: LabeledContentStyle {
    func makeBody(configuration: Configuration) -> some View {
        HStack(alignment: .center, spacing: PlainpostTokens.Spacing.l) {
            SettingsRowLabel { configuration.label }
            Spacer(minLength: 0)
            configuration.content
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .multilineTextAlignment(.trailing)
        }
    }
}

/// A row's label: the first text primary, any further ones (a subtitle) 11 pt secondary under it.
struct SettingsRowLabel<Content: View>: View {
    @ViewBuilder var content: Content

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
            Group(subviews: content) { subviews in
                ForEach(subviews) { subview in
                    if subview.id == subviews.first?.id {
                        subview.foregroundStyle(PlainpostTokens.Palette.primaryText)
                    } else {
                        subview
                            .font(PlainpostTokens.Typography.caption)
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            .fixedSize(horizontal: false, vertical: true)
                    }
                }
            }
        }
    }
}

extension EnvironmentValues {
    /// Set inside `SettingsFormStyle`: controls lay out as full-width settings rows.
    @Entry var settingsRowLayout = false
}
#endif
