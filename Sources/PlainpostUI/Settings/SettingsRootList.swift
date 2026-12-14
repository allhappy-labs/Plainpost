import PlainpostAccountRuntime
import PlainpostAccounts
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
import SwiftUI

/// One mail account in the settings root: a direct account, or a Node account when a Sync Node
/// owns mail. Node accounts replace the direct rows.
struct SettingsAccountRow: Identifiable, Equatable {
    let destination: PlainpostSettingsDestination
    let title: String
    let subtitle: String
    let needsAttention: Bool
    var id: PlainpostSettingsDestination { destination }

    /// Node mailbox IDs are 32 raw bytes, so Node rows are identified by their provider address
    /// (the same key the iOS mail-account switcher uses).
    var accessibilityIdentifier: String {
        switch destination {
        case .section(let section): SettingsRootList.identifier(section)
        case .account(let id): "settings.account.\(id.rawValue)"
        case .nodeAccount: "settings.node-account.\(title)"
        }
    }

    static func rows(
        directAccounts: [Account],
        needsReauthorization: (AccountID) -> Bool,
        authenticationMethod: (AccountID) -> AccountAuthenticationMethod?,
        nodeAccounts: [NodeMailAccount],
        viaSyncNode: (AccountID) -> Bool = { _ in false }
    ) -> [SettingsAccountRow] {
        if !nodeAccounts.isEmpty {
            return nodeAccounts.map {
                SettingsAccountRow(destination: .nodeAccount($0.logicalMailboxID), title: $0.providerIdentity,
                                   subtitle: "Via \(NodeWording.current.productName)", needsAttention: $0.state != .ready)
            }
        }
        return directAccounts.map { account in
            SettingsAccountRow(
                destination: .account(account.id),
                title: account.email.rawValue,
                subtitle: viaSyncNode(account.id)
                    ? "Via \(NodeWording.current.productName)" : providerName(account, method: authenticationMethod(account.id)),
                needsAttention: needsReauthorization(account.id)
            )
        }
    }

    @MainActor
    static func rows(accountSetup: AccountSetupViewModel, host: PlainpostSettingsHost) -> [SettingsAccountRow] {
        rows(
            directAccounts: accountSetup.accounts,
            needsReauthorization: accountSetup.needsReauthorization,
            authenticationMethod: { accountSetup.accountAuthentications[$0]?.method },
            nodeAccounts: host.nodeMailAccounts,
            viaSyncNode: { accountSetup.syncNodeSignIns[$0] != nil }
        )
    }

    /// The page Settings should show for `current` given the account rows now listed.
    ///
    /// - A nil selection, or an account page whose account is gone, falls back to the first
    ///   account with a page here (or Add Account when there are none).
    /// - `promotingAddAccount` moves a default Add Account selection to the first account once
    ///   accounts arrive; the caller passes it only when it chose Add Account itself.
    static func reconciledDestination(
        current: PlainpostSettingsDestination?,
        rows: [SettingsAccountRow],
        promotingAddAccount: Bool = false
    ) -> PlainpostSettingsDestination {
        let fallback = rows.first?.destination ?? .section(.accounts)
        guard let current else { return fallback }
        switch current {
        case .account, .nodeAccount:
            return rows.contains { $0.destination == current } ? current : fallback
        case .section(.accounts) where promotingAddAccount:
            return fallback
        case .section:
            return current
        }
    }

    static func providerName(_ account: Account, method: AccountAuthenticationMethod?) -> String {
        if method == .microsoftOAuth || MailProviderProfile.microsoft.matches(account) { return "Microsoft" }
        if MailProviderProfile.gmail.matches(account) { return "Gmail" }
        if MailProviderProfile.icloud.matches(account) { return "iCloud" }
        // A password account: its provider's name, or else its address's domain. Never "IMAP".
        return MailProviderCatalog.name(forHost: account.imapHost) ?? domain(of: account)
    }

    /// A Node account's provider. The app knows no host for it, so the address's domain stands
    /// in for one: a known provider's name, or else the domain. Never "IMAP".
    static func providerName(nodeAccount account: NodeMailAccount) -> String {
        if account.providerKind == "gmail" { return "Gmail" }
        let domain = domain(ofAddress: account.providerIdentity)
        return MailProviderCatalog.name(forHost: domain) ?? domain
    }

    private static func domain(of account: Account) -> String {
        domain(ofAddress: account.email.rawValue)
    }

    private static func domain(ofAddress address: String) -> String {
        guard let at = address.lastIndex(of: "@") else { return address }
        return address[address.index(after: at)...].lowercased()
    }
}

/// How a settings row opens its page.
enum SettingsRootListNavigation: Equatable {
    /// Rows are tagged and drive the `selection` binding: the Mac sidebar and the iPad split
    /// view column.
    case selection
    /// Rows push `MobileRoute.settingsDestination` onto the iPhone navigation stack.
    case push
}

/// The settings root. Accounts come first, then the Mail, Plainpost and Advanced groups.
struct SettingsRootList: View {
    @Environment(\.plainpostSettingsHost) private var settingsHost
    @Binding var selection: PlainpostSettingsDestination?
    let accountRows: [SettingsAccountRow]
    let navigation: SettingsRootListNavigation

    init(
        selection: Binding<PlainpostSettingsDestination?>,
        accountRows: [SettingsAccountRow],
        navigation: SettingsRootListNavigation
    ) {
        self._selection = selection
        self.accountRows = accountRows
        self.navigation = navigation
    }

    var body: some View {
        switch navigation {
        case .selection:
            selectionList
        case .push:
            List { groups }
                #if os(iOS)
                .listStyle(.insetGrouped)
                #endif
        }
    }

    @ViewBuilder var groups: some View {
        ForEach(shownGroups) { group in
            Section {
                if group == .accounts {
                    ForEach(accountRows) { row in
                        link(row.destination, id: row.accessibilityIdentifier) {
                            SettingsAccountRowLabel(
                                row: row, isSelected: isSelected(row.destination), isSidebar: navigation == .selection)
                        }
                    }
                    link(.section(.accounts), id: Self.identifier(.accounts)) {
                        Label { Text(PlainpostSettingsSection.accounts.title) } icon: {
                            IconTile(
                                symbol: PlainpostSettingsSection.accounts.systemImage, size: .small,
                                style: .glyph(isSelected: isSelected(.section(.accounts)))
                            )
                        }
                    }
                }
                ForEach(sections(in: group)) { section in
                    link(.section(section), id: Self.identifier(section)) {
                        Label { Text(section.title) } icon: {
                            IconTile(symbol: section.systemImage, size: .small, style: .glyph(isSelected: isSelected(.section(section))))
                        }
                    }
                }
            } header: {
                if let title = group.title { Text(title) }
            }
        }
    }

    /// The groups as sections. The sidebar (`.selection`) has no untitled group: one draws a
    /// header-sized gap with no header (r6, two reviewers), so its rows (Advanced) end the group
    /// before it. Pushed lists keep it as its own inset group.
    var shownGroups: [PlainpostSettingsGroup] {
        guard navigation == .selection else { return PlainpostSettingsGroup.allCases }
        return PlainpostSettingsGroup.allCases.filter { $0.title != nil }
    }

    func sections(in group: PlainpostSettingsGroup) -> [PlainpostSettingsSection] {
        guard navigation == .selection else { return group.sections }
        let all = PlainpostSettingsGroup.allCases
        guard let index = all.firstIndex(of: group) else { return group.sections }
        let following = all[all.index(after: index)...].prefix { $0.title == nil }
        return group.sections + following.flatMap(\.sections)
    }

    /// Only the Mac sidebar marks its chosen row's glyph; pushed rows have no selection.
    private func isSelected(_ destination: PlainpostSettingsDestination) -> Bool {
        navigation == .selection && selection == destination
    }

    @ViewBuilder
    private func link<L: View>(
        _ destination: PlainpostSettingsDestination,
        id: String,
        @ViewBuilder label: () -> L
    ) -> some View {
        switch navigation {
        case .selection:
            // Not `Optional(destination)`: a List with an optional selection matches tags of the
            // wrapped type, and otherwise falls back to the ForEach ID, which only account rows share.
            label().tag(destination).accessibilityIdentifier(id)
        case .push:
            NavigationLink(value: MobileRoute.settingsDestination(destination)) { label() }
                .accessibilityIdentifier(id)
        }
    }

    static func identifier(_ section: PlainpostSettingsSection) -> String {
        "settings.section.\(section.rawValue)"
    }
}

private struct SettingsAccountRowLabel: View {
    let row: SettingsAccountRow
    var isSelected = false
    /// A sidebar column (the Mac, the iPad) keeps the address to one line; the iPhone's pushed
    /// list has the width for a second.
    var isSidebar = true

    var body: some View {
        HStack {
            Label {
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                    if isSidebar {
                        // The middle goes first, so the domain stays readable in a narrow sidebar.
                        Text(row.title).lineLimit(1).truncationMode(.middle)
                    } else {
                        Text(identifier: row.title).identifierWrapping()
                    }
                    SettingsAccountSubtitle(text: row.subtitle)
                }
            } icon: {
                IconTile(symbol: SettingsSymbols.account, size: .small, style: .glyph(isSelected: isSelected))
            }
            .help(row.title)
            Spacer(minLength: 0)
            if row.needsAttention {
                SettingsAttentionMark()
            }
        }
    }
}

public extension PlainpostSettingsDestination {
    /// The page title: the section title, or the address of the selected account.
    @MainActor
    func title(accountSetup: AccountSetupViewModel, nodeAccounts: [NodeMailAccount]) -> String {
        switch self {
        case .section(let section):
            section.title
        case .account(let id):
            accountSetup.accounts.first { $0.id == id }?.email.rawValue ?? PlainpostSettingsSection.accounts.title
        case .nodeAccount(let id):
            nodeAccounts.first { $0.logicalMailboxID == id }?.providerIdentity ?? PlainpostSettingsSection.accounts.title
        }
    }
}

/// An account page's heading: the account's name as the title and its address beside the
/// provider under it, so the title doesn't repeat the sidebar's address (r10). An account with
/// no name of its own (or its address as its name) is titled by its address.
struct SettingsAccountHeading: Equatable {
    let title: String
    let subtitle: String

    init(title: String, subtitle: String) {
        self.title = title
        self.subtitle = subtitle
    }

    init(name: String?, email: String, provider: String) {
        let name = name?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        if name.isEmpty || name.caseInsensitiveCompare(email) == .orderedSame {
            title = email
            subtitle = provider
        } else {
            title = name
            subtitle = provider.isEmpty ? email : "\(email) · \(provider)"
        }
    }
}
