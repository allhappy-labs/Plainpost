#if os(iOS)
import PlainpostCore
import SwiftUI

/// What the nav's avatar shows: the account in view, or a glyph for all accounts.
struct MobileNavAvatar: Equatable {
    /// Nil for all accounts together.
    var address: String?
    var displayName: String?

    static let allAccounts = MobileNavAvatar(address: nil, displayName: nil)
}

/// One entry in the bottom nav's long-press account switcher menu.
struct MobileNavAccountOption: Equatable, Identifiable {
    let id: String
    let scope: MailAccountScope
    let title: String
}

/// The floating glass bar on the Mail list, Calendar and Search: Mail, Calendar, Ask Mail, Search
/// and the avatar. Ask Mail opens its sheet rather than switching tabs. Custom rather than a
/// `TabView`, since a tab can't take a long-press, and since the Mail stack must never be rebuilt
/// around a tab switch.
struct MobileBottomNav: View {
    /// The bar's own height. A row of 44 pt targets inside the capsule's padding.
    static let height: CGFloat = 52
    /// What a screen under the nav leaves free at its bottom edge.
    static let reservedHeight: CGFloat = height + 8

    @Binding var selection: MobileShellTab
    let avatar: MobileNavAvatar
    let askMail: () -> Void
    let openAccounts: () -> Void
    /// Several accounts to switch between. Without them the avatar is a plain button.
    let accountOptions: [MobileNavAccountOption]
    let selectedScope: MailAccountScope
    let selectScope: (MailAccountScope) -> Void

    var body: some View {
        HStack(spacing: 0) {
            item(.mail, title: "Mail", systemImage: "tray.fill", id: "mail")
            item(.calendar, title: "Calendar", systemImage: "calendar", id: "calendar")
            Button(action: askMail) {
                Image(systemName: "sparkles")
                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xl))
                    .foregroundStyle(Color.secondary)
                    .frame(maxWidth: .infinity, minHeight: 44)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityLabel("Ask Mail")
            .accessibilityShowsLargeContentViewer { Label("Ask Mail", systemImage: "sparkles") }
            .accessibilityIdentifier("mail.nav.ask-mail")
            item(.search, title: "Search", systemImage: "magnifyingglass", id: "search")
            MobileNavAvatarMenu(
                avatar: avatar,
                accountOptions: accountOptions,
                selectedScope: selectedScope,
                openAccounts: openAccounts,
                selectScope: selectScope
            )
            .equatable()
        }
        .padding(4)
        .frame(maxWidth: 360)
        .glassEffect(.regular, in: Capsule())
        .padding(.bottom, 8)
    }

    private func item(_ tab: MobileShellTab, title: String, systemImage: String, id: String) -> some View {
        Button {
            selection = tab
        } label: {
            Image(systemName: systemImage)
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xl, weight: selection == tab ? .semibold : .regular))
                .foregroundStyle(selection == tab ? Color.primary : Color.secondary)
                .frame(maxWidth: .infinity, minHeight: 44)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(title)
        .accessibilityShowsLargeContentViewer { Label(title, systemImage: systemImage) }
        .accessibilityAddTraits(selection == tab ? .isSelected : [])
        .accessibilityIdentifier("mail.nav.\(id)")
    }
}

/// Isolated avatar/account-switcher menu: equatable on visible avatar + account options so
/// shell redraws don't rebuild an open glass `Menu` or swallow its taps.
private struct MobileNavAvatarMenu: View, Equatable {
    let avatar: MobileNavAvatar
    let accountOptions: [MobileNavAccountOption]
    let selectedScope: MailAccountScope
    let openAccounts: () -> Void
    let selectScope: (MailAccountScope) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.avatar == rhs.avatar
            && lhs.accountOptions == rhs.accountOptions
            && lhs.selectedScope == rhs.selectedScope
    }

    var body: some View {
        if !accountOptions.isEmpty {
            Menu {
                ForEach(accountOptions) { option in
                    Button {
                        selectScope(option.scope)
                    } label: {
                        if selectedScope == option.scope {
                            Label(option.title, systemImage: "checkmark")
                        } else {
                            Text(option.title)
                        }
                    }
                    .accessibilityIdentifier("mail.nav.scope.\(option.id)")
                }
            } label: {
                avatarLabel
            } primaryAction: {
                openAccounts()
            }
            .accessibilityLabel("Accounts")
            .accessibilityHint("Long press to switch account")
            .accessibilityIdentifier("mail.nav.avatar")
        } else {
            Button(action: openAccounts) { avatarLabel }
                .buttonStyle(.plain)
                .accessibilityLabel("Accounts")
                .accessibilityIdentifier("mail.nav.avatar")
        }
    }

    private var avatarLabel: some View {
        avatarImage
            .accessibilityHidden(true)
            .frame(maxWidth: .infinity, minHeight: 44)
            .contentShape(Rectangle())
    }

    @ViewBuilder
    private var avatarImage: some View {
        if let address = avatar.address {
            MailSenderAvatar(sender: address, displayName: avatar.displayName, size: 28)
        } else {
            Image(systemName: "person.2.circle.fill")
                .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxl))
                .foregroundStyle(.secondary)
        }
    }
}
#endif
