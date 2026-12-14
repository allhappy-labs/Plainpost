import SwiftUI

/// One row of a `MailRowList`: what it shows, what it does when opened, and its actions.
struct MailRowListItem: Identifiable {
    let id: String
    var content: MailRowContent
    var accessibilityIdentifier: String
    var accessibilityHint: String?
    var actions: [MailRowAction] = []
    let open: () -> Void
    #if os(iOS)
    /// Where the row pushes on the iPhone, in place of `open` (Agent Approvals' review).
    var route: MobileRoute?
    #endif
}

/// A run of rows under an optional title, which reads like the main list's date headers.
struct MailRowListSection: Identifiable {
    /// Also its title's accessibility identifier ("reminders.section.comingBack").
    let id: String
    var title: String?
    var items: [MailRowListItem]
}

/// A line above the rows that says why the list may be stale ("Couldn't reach …").
struct MailRowListNotice {
    var text: String
    var systemImage = "exclamationmark.triangle"
    var identifier: String
}

/// Every special list on both apps (Drafts, Not Sent, Scheduled, Reminders, Agent Approvals) as
/// the mail list shows its conversations: the same rows, the same section titles as its date
/// headers, the same insets and fills, no row rules on the Mac. The lists only map their items
/// to `MailRowListItem`s; nothing about how a list looks lives in them.
///
/// The Mac draws `MailContentRow` inside the table's 9 pt margins, sized by the list's width
/// (wide past 900 pt, else the two-line narrow row), clear of a panel over its trailing side;
/// the iPhone draws `MobileMailRow` in a plain list, with the actions in its swipes.
struct MailRowList<Top: View, Empty: View>: View {
    let sections: [MailRowListSection]
    var notice: MailRowListNotice?
    /// A quiet line after the rows (Drafts: where other apps' drafts are).
    var footer: String?
    /// The Mac's focused or chosen row: the selected fill and bar, kept in view.
    var selectedID: String?
    var accessibilityIdentifier: String
    @ViewBuilder var top: () -> Top
    @ViewBuilder var empty: () -> Empty

    #if os(macOS)
    @Environment(\.mailboxTrailingOverlayInset) private var overlayInset
    @Environment(\.mailboxRowsUncapped) private var rowsUncapped
    @State private var width: CGFloat = 0
    #endif

    private var isEmpty: Bool { sections.allSatisfy(\.items.isEmpty) }

    var body: some View {
        list
            .overlay {
                // Not with a notice: nothing listed then doesn't mean there is nothing.
                if isEmpty, notice == nil { empty() }
            }
            .accessibilityIdentifier(accessibilityIdentifier)
    }

    #if os(macOS)
    /// The table's margin around the rows (`MacMailRowNativePainter.rowInset`).
    private static var margin: CGFloat { MacMailRowNativePainter.rowInset }

    private var widthClass: MailboxListWidthClass {
        MailboxListWidthClass.resolve(availableWidth: width - overlayInset)
    }

    /// Clear of a panel over the list, and no wider than the main list's rows.
    private var trailingInset: CGFloat {
        overlayInset + MailboxListMetrics.rowWidthCapInset(rowsWidth: width - overlayInset - 2 * Self.margin, uncapped: rowsUncapped)
    }

    private var list: some View {
        ScrollViewReader { proxy in
            ScrollView {
                LazyVStack(alignment: .leading, spacing: 0) {
                    top()
                    if let notice {
                        noticeLine(notice)
                            .padding(.trailing, trailingInset)
                    }
                    let metrics = MailboxListMetrics.resolve(widthClass)
                    ForEach(Array(sections.enumerated()), id: \.element.id) { index, section in
                        if !section.items.isEmpty {
                            if let title = section.title {
                                MailListDateHeader(title: title)
                                    .frame(height: MailListDateHeaderMetrics.height(isFirst: index == firstShownSection))
                                    .padding(.horizontal, Self.margin)
                                    .padding(.trailing, trailingInset)
                                    .accessibilityIdentifier(section.id)
                            }
                            ForEach(section.items) { item in
                                MailContentRow(content: item.content, widthClass: widthClass, selected: item.id == selectedID,
                                               actions: item.actions, open: item.open)
                                    .frame(height: metrics.fixedRowHeight)
                                    .padding(.horizontal, Self.margin)
                                    .padding(.trailing, trailingInset)
                                    .accessibilityIdentifier(item.accessibilityIdentifier)
                                    .accessibilityHint(item.accessibilityHint.map { Text($0) } ?? Text(""))
                                    .id(item.id)
                            }
                        }
                    }
                    if let footer, !isEmpty {
                        // Under the rows, where their senders start, as quiet as a date header.
                        HStack(spacing: 0) {
                            Color.clear.frame(width: MailListDateHeaderMetrics.leadingInset + Self.margin, height: 1)
                            Text(footer)
                                .font(PlainpostTokens.Typography.footnote)
                                .foregroundStyle(MailListDateHeaderMetrics.color)
                                .lineLimit(2)
                            Spacer(minLength: Self.margin)
                        }
                        .padding(.top, MailListDateHeaderMetrics.spaceAbove)
                        .padding(.bottom, 12)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
            }
            .onChange(of: selectedID) { _, id in
                if let id { withAnimation(.easeOut(duration: 0.12)) { proxy.scrollTo(id) } }
            }
        }
        .scrollContentBackground(.hidden)
        .background(PlainpostTokens.Palette.canvas)
        .onGeometryChange(for: CGFloat.self) { $0.size.width } action: { width = $0 }
    }

    /// The first section a title shows for: its header takes the first header's air.
    private var firstShownSection: Int? {
        sections.firstIndex { !$0.items.isEmpty }
    }
    #else
    private var list: some View {
        List {
            top()
            if let notice {
                noticeLine(notice)
                    .listRowInsets(EdgeInsets())
                    .listRowSeparator(.hidden)
                    .listRowBackground(Color.clear)
            }
            ForEach(sections) { section in
                if !section.items.isEmpty {
                    let firstID = section.title == nil ? nil : section.items.first?.id
                    Section {
                        ForEach(section.items) { item in
                            row(item)
                                .listRowInsets(.top, item.id == firstID ? MailListDateHeaderMetrics.phoneFirstRowTopInset : nil)
                                .listRowSeparator(.visible, edges: .bottom)
                        }
                    } header: {
                        if let title = section.title {
                            // As the mailbox's date headers.
                            Text(title)
                                .font(.footnote.weight(.semibold))
                                .foregroundStyle(.secondary)
                                .textCase(nil)
                                .frame(maxWidth: .infinity, alignment: .leading)
                                .padding(.top, MailListDateHeaderMetrics.phoneSpaceAbove)
                                .padding(.bottom, MailListDateHeaderMetrics.phoneSpaceBelow)
                                .padding(.horizontal, MailListDateHeaderMetrics.phoneLeadingInset)
                                .background(Color(uiColor: .systemBackground))
                                .listRowInsets(EdgeInsets())
                                .accessibilityAddTraits(.isHeader)
                                .accessibilityIdentifier(section.id)
                        }
                    }
                }
            }
            if let footer, !isEmpty {
                Text(footer)
                    .font(.footnote)
                    .foregroundStyle(.secondary)
                    .listRowSeparator(.hidden)
            }
        }
        .listStyle(.plain)
        .environment(\.defaultMinListHeaderHeight, 0)
        .listSectionSpacing(0)
    }

    private func row(_ item: MailRowListItem) -> some View {
        Group {
            if let route = item.route {
                NavigationLink(value: route) { rowLabel(item) }
            } else {
                Button(action: item.open) { rowLabel(item) }.buttonStyle(.plain)
            }
        }
        .accessibilityIdentifier(item.accessibilityIdentifier)
        .listRowInsets(.leading, MobileMessageRow.leadingListInset)
        .swipeActions(edge: .leading, allowsFullSwipe: false) { swipes(item, edge: .leading) }
        .swipeActions(edge: .trailing, allowsFullSwipe: false) { swipes(item, edge: .trailing) }
        .contextMenu { MailRowActionMenu(actions: item.actions) }
    }

    private func rowLabel(_ item: MailRowListItem) -> some View {
        MobileMailRow(content: item.content)
            .equatable()
            .accessibilityElement(children: .combine)
            .accessibilityHint(item.accessibilityHint.map { Text($0) } ?? Text(""))
    }

    @ViewBuilder
    private func swipes(_ item: MailRowListItem, edge: HorizontalEdge) -> some View {
        ForEach(item.actions.filter { $0.swipeEdge == edge }) { action in
            Button(role: action.role, action: action.perform) {
                Label(action.title, systemImage: action.systemImage)
            }
            .tint(action.swipeTint)
            .disabled(!action.isEnabled)
            .accessibilityIdentifier("\(action.id).swipe")
        }
    }
    #endif

    /// The list's stale-data strip, edge to edge above the rows, as the mail list's notices.
    private func noticeLine(_ notice: MailRowListNotice) -> some View {
        PlainpostNotice(.warning, message: notice.text, systemImage: notice.systemImage, style: .strip)
            .accessibilityIdentifier(notice.identifier)
    }
}

extension MailRowList where Top == EmptyView {
    init(
        sections: [MailRowListSection], notice: MailRowListNotice? = nil, footer: String? = nil, selectedID: String? = nil,
        accessibilityIdentifier: String, @ViewBuilder empty: @escaping () -> Empty
    ) {
        self.init(sections: sections, notice: notice, footer: footer, selectedID: selectedID,
                  accessibilityIdentifier: accessibilityIdentifier, top: { EmptyView() }, empty: empty)
    }
}
