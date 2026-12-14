#if os(macOS)
import PlainpostCore
import SwiftUI

/// The drawer's contents, inside the `MailDrawer` chrome: the account picker on the drawer's
/// top row (beside the pin), then the scope's sections (`MailDrawerModel`). Only the mailbox the
/// list shows takes the selection fill; the account scope is the picker's checkmark. Icons are
/// grey at one weight, the selected row's in the accent; counts sit right-aligned in grey.
struct MailDrawerList: View {
    let scope: MailAccountScope
    let accounts: [MailboxAccountSection]
    let sections: [MailDrawerSection]
    let selection: MailDrawerItem?
    let selectScope: (MailAccountScope) -> Void
    let select: (MailDrawerItem) -> Void
    @AppStorage(CollapsedMailboxAccounts.storageKey) private var collapsedAccounts = CollapsedMailboxAccounts()
    @AppStorage(CollapsedDrawerSections.storageKey) private var collapsedSections = CollapsedDrawerSections()
    @Environment(\.openSettings) private var openSettings
    /// The floating drawer's keyboard cursor (↑↓ and ↩); nil for the pinned drawer.
    @Environment(MailDrawerKeyCursor.self) private var keyCursor: MailDrawerKeyCursor?

    init(
        scope: MailAccountScope, accounts: [MailboxAccountSection], sections: [MailDrawerSection],
        selection: MailDrawerItem?, selectScope: @escaping (MailAccountScope) -> Void,
        select: @escaping (MailDrawerItem) -> Void
    ) {
        self.scope = scope
        self.accounts = accounts
        self.sections = sections
        self.selection = selection
        self.selectScope = selectScope
        self.select = select
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            accountPicker
                .frame(height: MailDrawerMetrics.headerHeight)
                .padding(.leading, PlainpostTokens.Spacing.s)
                // The drawer's pin sits at the row's trailing end (`MailDrawer`).
                .padding(.trailing, MailDrawerMetrics.pinReservedWidth)
                // 12 pt from the switcher to the first mailbox: the scope heads the drawer.
                .padding(.bottom, MailDrawerMetrics.headerSpaceBelow)
            ScrollView {
                VStack(alignment: .leading, spacing: 1) {
                    accountFixRows
                    ForEach(Array(mailSections.enumerated()), id: \.element.id) { index, section in
                        sectionView(section, isFirst: index == 0)
                    }
                }
                .padding(.horizontal, PlainpostTokens.Spacing.s)
                // Over the pinned footer, at least the fade's height, so the last row clears it.
                .padding(.bottom, footerSections.isEmpty ? MailDrawerMetrics.bottomPadding : MailDrawerMetrics.footerFadeHeight)
            }
            .scrollEdgeEffectHidden(true, for: .top)
            // Rows scrolled under the pinned footer fade out above its hairline, never a
            // half-clipped row against it.
            .mask {
                VStack(spacing: 0) {
                    Color.black
                    if !footerSections.isEmpty {
                        LinearGradient(colors: [.black, .black.opacity(0)], startPoint: .top, endPoint: .bottom)
                            .frame(height: MailDrawerMetrics.footerFadeHeight)
                    }
                }
            }
            // Agent's tooling sits at the foot, quieter than the mail above it.
            if !footerSections.isEmpty {
                VStack(alignment: .leading, spacing: 1) {
                    ForEach(footerSections) { section in
                        sectionView(section, isFirst: false)
                    }
                }
                .padding(.horizontal, PlainpostTokens.Spacing.s)
                .padding(.bottom, MailDrawerMetrics.bottomPadding)
            }
        }
        // The keyboard steps through the rows as shown: the mail sections, then the footer.
        .onChange(of: keyboardRows, initial: true) { _, rows in keyCursor?.rows = rows }
        .onChange(of: selection, initial: true) { _, selection in keyCursor?.selection = selection }
        .onAppear { keyCursor?.open = select }
    }

    private var keyboardRows: [MailDrawerItem] {
        MailDrawerModel.keyboardRows(mailSections + footerSections, isCollapsed: isCollapsed)
    }

    private var mailSections: [MailDrawerSection] { sections.filter { !$0.isFooter } }
    private var footerSections: [MailDrawerSection] { sections.filter(\.isFooter) }

    /// The scope as one control: "All accounts ⌄" or the account's name, its menu listing All
    /// accounts and each account with a checkmark on the current one. The accounts' own folders
    /// show once, as the sections under All accounts; ⌃0 to ⌃9 stay in the Navigate menu.
    private var accountPicker: some View {
        let title = scope.accountID.flatMap { id in accounts.first { $0.id == id }?.title } ?? "All accounts"
        return MailHeaderMenu {
            Toggle("All accounts", isOn: scopeBinding(.all))
                .accessibilityIdentifier("mail.drawer.scope.all")
            if !accounts.isEmpty { Divider() }
            ForEach(accounts) { account in
                Toggle(account.status.message.map { "\(account.title) — \($0)" } ?? account.title,
                       isOn: scopeBinding(.account(account.id)))
                    .accessibilityIdentifier("mail.drawer.scope.\(account.id.rawValue)")
            }
        } label: {
            HStack(spacing: PlainpostTokens.Spacing.s) {
                Image(systemName: scope == .all ? "tray.2" : "person.crop.circle")
                    .font(MailDrawerMetrics.iconFont)
                    .frame(width: MailDrawerMetrics.iconWidth)
                Text(title)
                    .font(MailDrawerMetrics.switcherFont)
                    .foregroundStyle(Color.primary)
                    .lineLimit(1)
                    .truncationMode(.middle)
                Image(systemName: "chevron.up.chevron.down")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs, weight: .semibold))
                if accounts.contains(where: { $0.status.message != nil }) {
                    Image(systemName: "exclamationmark.triangle")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs))
                        .help("An account can't sync")
                }
            }
            .padding(.horizontal, PlainpostTokens.Spacing.s)
            .frame(height: MailHeaderMetrics.controlSize)
        }
        .help("Show mail from all accounts or one")
        .accessibilityLabel("Accounts, \(title)")
        .accessibilityIdentifier("shell.drawer.accountPicker")
    }

    private func scopeBinding(_ rowScope: MailAccountScope) -> Binding<Bool> {
        Binding(get: { scope == rowScope }, set: { on in if on, scope != rowScope { selectScope(rowScope) } })
    }

    /// An account that can't sync says so under the picker; its row opens what fixes it.
    @ViewBuilder
    private var accountFixRows: some View {
        ForEach(accounts) { account in
            if let link = account.settingsLink {
                settingsRow(link)
                    .accessibilityIdentifier("mailboxes.account-settings.\(account.id.rawValue)")
            }
        }
    }

    /// The Settings window on the account's page.
    private func settingsRow(_ link: AccountSyncSettingsLink) -> some View {
        Button {
            SettingsSectionRequests.shared.request(destination: link.destination)
            openSettings()
        } label: {
            PlainpostRow(icon: .symbol(link.systemImage), title: link.title, style: .sidebar)
        }
        .buttonStyle(.plain)
        .accessibilityElement(children: .combine)
    }

    @ViewBuilder
    private func sectionView(_ section: MailDrawerSection, isFirst: Bool) -> some View {
        let collapsed = isCollapsed(section)
        VStack(alignment: .leading, spacing: 1) {
            if let title = section.title {
                header(title, section: section, collapsed: collapsed)
            } else if !isFirst {
                Divider().padding(.vertical, PlainpostTokens.Spacing.s).padding(.horizontal, 6)
            }
            if !collapsed {
                ForEach(section.rows) { row in
                    rowView(row, quiet: section.isFooter)
                }
            }
        }
    }

    @ViewBuilder
    private func header(_ title: String, section: MailDrawerSection, collapsed: Bool) -> some View {
        let label = HStack(spacing: PlainpostTokens.Spacing.xs) {
            Text(title)
                .lineLimit(1)
            if let symbol = section.titleSymbol {
                // The AI's sparkle, optically centred on the title, not a text glyph on its baseline.
                Image(systemName: symbol)
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xs))
                    .accessibilityHidden(true)
            }
        }
        .font(PlainpostTokens.Typography.sectionHeader)
        .foregroundStyle(.secondary)
        if section.isCollapsible {
            Button {
                setCollapsed(!collapsed, section)
            } label: {
                HStack(spacing: PlainpostTokens.Spacing.xs) {
                    label
                    Spacer(minLength: 0)
                    // Its trailing edge on the counts' (both 8 pt in from the row).
                    Image(systemName: "chevron.right")
                        .font(.caption2.weight(.semibold))
                        .foregroundStyle(.tertiary)
                        .rotationEffect(.degrees(collapsed ? 0 : 90))
                }
                .padding(.horizontal, PlainpostTokens.Spacing.s)
                .padding(.top, MailDrawerMetrics.sectionSpaceAbove)
                .padding(.bottom, MailDrawerMetrics.sectionSpaceBelow)
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel(title)
            .accessibilityValue(collapsed ? "Collapsed" : "Expanded")
            // One id scheme with the iPhone: an account's group is `mailboxes.account.<id>`.
            .accessibilityIdentifier(section.accountID.map { "mailboxes.account.\($0.rawValue)" }
                ?? "mailboxes.section.\(section.id)")
        } else {
            label
                .padding(.horizontal, PlainpostTokens.Spacing.s)
                .padding(.top, MailDrawerMetrics.sectionSpaceAbove)
                .padding(.bottom, MailDrawerMetrics.sectionSpaceBelow)
                .accessibilityAddTraits(.isHeader)
        }
    }

    /// Whether a collapsible section shows only its header: an account's as
    /// `CollapsedMailboxAccounts` keeps, any other's as `CollapsedDrawerSections` does.
    private func isCollapsed(_ section: MailDrawerSection) -> Bool {
        guard section.isCollapsible else { return false }
        if let accountID = section.accountID { return collapsedAccounts.contains(accountID) }
        return collapsedSections.contains(section.id)
    }

    private func setCollapsed(_ collapsed: Bool, _ section: MailDrawerSection) {
        if let accountID = section.accountID {
            collapsedAccounts.setCollapsed(collapsed, for: accountID)
        } else {
            collapsedSections.setCollapsed(collapsed, for: section.id)
        }
    }

    /// A mailbox row. A `quiet` one (Agent's tooling) has its title in secondary grey.
    private func rowView(_ row: MailDrawerRow, quiet: Bool = false) -> some View {
        let selected = row.item == selection
        let disabled: Bool = if case .unavailable = row.item { true } else { false }
        let tone: PlainpostRowTone = row.isAlert ? .alert : quiet ? .quiet : .standard
        return Button { select(row.item) } label: {
            // An Auto Label leads with its own hue, so labels are told apart and match their
            // chips. Not Sent keeps a primary title: only its glyph and count carry the red, so
            // it flags mail that didn't go out without outshouting the selected row.
            PlainpostRow(
                icon: row.showsLabelDot ? .dot(MailLabelTint.color(for: row.title)) : .symbol(row.systemImage),
                title: row.title, style: .sidebar, tone: tone, isSelected: selected,
                keyboardCursor: keyCursor?.item == row.item && !selected
            ) {
                PlainpostRowCount(count: row.count, style: .sidebar, tone: tone)
            }
        }
        .buttonStyle(.plain)
        .disabled(disabled)
        .help(disabled ? "This account has no \(row.title) folder" : "")
        .accessibilityElement(children: .combine)
        .accessibilityAddTraits(selected ? .isSelected : [])
        .accessibilityIdentifier(row.accessibilityIdentifier)
    }
}

/// Keeps a window's account scope true to its accounts and its mail list. The account list
/// stays loaded for the window, drawer shown or not, so ⌃1 to ⌃9 always know the accounts. A
/// stored scope whose account is gone falls back to All accounts; a restored account scope
/// opens its inbox once the accounts load; an open folder whose account left closes; mail the scope doesn't list widens it to All
/// accounts, so the drawer always highlights what the list shows.
struct MailAccountScopeTracking: ViewModifier {
    @ObservedObject var directory: MailboxDirectoryModel
    let mailbox: MailboxController
    @Binding var scopeRawValue: String
    let selection: MailDrawerItem
    /// Whether the list may move to the scope's inbox: it shows mail, and no notification has
    /// scoped it to an account inbox.
    let opensRestoredScope: Bool
    let showsSmartInbox: Bool
    let open: (MailDrawerItem) -> Void

    func body(content: Content) -> some View {
        content
            .onAppear { directory.setVisible(true, host: .mailList) }
            .onDisappear { directory.setVisible(false, host: .mailList) }
            .onChange(of: directory.sections.map(\.id), initial: true) { _, ids in
                guard !ids.isEmpty else { return }
                // A folder whose account left closes, drawer shown or not.
                mailbox.reconcileFolder(withDirectory: directory.sections, listsSingleAccount: true)
                let scope = MailAccountScope.resolve(rawValue: scopeRawValue, accounts: ids)
                if scope.rawValue != scopeRawValue { scopeRawValue = scope.rawValue }
                guard scope != .all, opensRestoredScope,
                      MailDrawerModel.scope(scope, showing: selection, accounts: directory.sections) != scope,
                      let inbox = MailDrawerModel.inbox(for: scope, accounts: directory.sections, showsSmartInbox: showsSmartInbox)
                else { return }
                open(inbox)
            }
            .onChange(of: selection) { _, selection in
                let accounts = directory.sections
                guard !accounts.isEmpty else { return }
                let scope = MailAccountScope.resolve(rawValue: scopeRawValue, accounts: accounts.map(\.id))
                let kept = MailDrawerModel.scope(scope, showing: selection, accounts: accounts)
                if kept.rawValue != scopeRawValue { scopeRawValue = kept.rawValue }
            }
    }
}

/// Hands Starred's count to the drawer, following the model as the old sidebar's row did.
struct StarredCountReader<Content: View>: View {
    @ObservedObject var model: StarredCountModel
    @ViewBuilder let content: (Int?) -> Content

    var body: some View { content(model.count) }
}

/// The drawer's spacing and icons.
enum MailDrawerMetrics {
    /// The top row: the account picker and the pin.
    static let headerHeight: CGFloat = 40
    /// What the pin takes at the top row's trailing end.
    static let pinReservedWidth: CGFloat = MailHeaderMetrics.controlSize + 14
    /// A row's glyph: 15 pt type, about 16 pt of symbol, in a 20 pt column (`PlainpostRow(.sidebar)`).
    static let iconFont = PlainpostTokens.Typography.glyph(PlainpostRowLook.look(.sidebar).iconSize)
    static let iconWidth: CGFloat = PlainpostRowLook.look(.sidebar).iconColumnWidth
    // A row's height is `PlainpostRow(.sidebar)`'s: 13 pt text at a 26 pt pitch, a compact
    // nav list beside the list's 38 pt rows (r7).
    /// The fade at the foot of the scrolling rows, over the pinned footer: taller than a row,
    /// so a row there fades out whole rather than reading as sliced by the footer's hairline
    /// (r9: "Sent" under Work cut by the divider).
    static let footerFadeHeight: CGFloat = 32
    /// The counts' trailing edge, in from the drawer's: the rows' 8 pt inset and their 8 pt
    /// padding. The pin's glyph centres on the counts column there.
    static let countsTrailingInset: CGFloat = 16
    /// The pin's trailing padding: its 28 pt tile's glyph centred 7 pt inside the counts'
    /// trailing edge, over a two-digit count.
    static let pinTrailingPadding: CGFloat = countsTrailingInset + 7 - MailHeaderMetrics.controlSize / 2
    /// The account switcher's title: a step above the 13 pt rows, so the scope heads the drawer.
    static let switcherFont = PlainpostTokens.Typography.headerTab.weight(.semibold)
    /// Between the switcher's row and the first mailbox, beyond the row's own 6 pt under the
    /// control: 12 pt in all.
    static let headerSpaceBelow: CGFloat = 6
    /// Under the drawer's last row, clear of the window's bottom edge.
    static let bottomPadding: CGFloat = 16
    /// Air above a section's header and under it: groups part clearly against 26 pt rows.
    static let sectionSpaceAbove: CGFloat = 20
    static let sectionSpaceBelow: CGFloat = 4
}

/// The floating drawer's keyboard cursor: ↑ and ↓ move it through the shown rows
/// (`MailDrawerModel.step`), starting from the row the list shows; ↩ opens its row. The
/// overlay owns it and its keys; the drawer's list tells it its rows and how to open one.
@MainActor @Observable
final class MailDrawerKeyCursor {
    /// The row the cursor is on; nil until the first ↑ or ↓.
    var item: MailDrawerItem?
    var rows: [MailDrawerItem] = []
    var selection: MailDrawerItem?
    var open: ((MailDrawerItem) -> Void)?

    func move(by delta: Int) {
        item = MailDrawerModel.step(from: item, selection: selection, by: delta, in: rows)
    }

    /// Opens the cursor's row (the shown one before any ↑↓).
    func openCursor() {
        guard let target = item ?? selection else { return }
        open?(target)
    }

    func reset() { item = nil }
}
#endif
