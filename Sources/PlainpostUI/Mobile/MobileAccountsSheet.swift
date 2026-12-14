#if os(iOS)
import PlainpostCore
import SwiftUI

/// The avatar's sheet: each account, Add Account and Settings. Choosing an account narrows the
/// mail to it; that's a filter, so nothing is rebuilt.
struct MobileAccountsSheet: View {
    let accounts: [Account]
    @Binding var scope: MailAccountScope
    let offersScopeChoice: Bool
    let addAccount: () -> Void
    let openSettings: () -> Void
    let close: () -> Void

    var body: some View {
        PlainpostSheet("Accounts", closeIdentifier: "mail.accounts.close", onClose: close) {
            List {
                if offersScopeChoice {
                    Section {
                        scopeRow(.all, title: "All accounts", id: "all", account: nil)
                    }
                }
                Section {
                    ForEach(accounts, id: \.id) { account in
                        scopeRow(.account(account.id), title: account.email.rawValue, id: "account.\(account.id.rawValue)", account: account)
                    }
                }
                Section {
                    Button("Add Account", systemImage: "plus.circle", action: addAccount)
                        .accessibilityIdentifier("mail.accounts.add")
                    Button("Settings", systemImage: "gearshape", action: openSettings)
                        .accessibilityIdentifier("mail.accounts.settings")
                }
            }
        }
    }

    private func scopeRow(_ value: MailAccountScope, title: String, id: String, account: Account?) -> some View {
        Button {
            if offersScopeChoice { scope = value }
            close()
        } label: {
            PlainpostRow(title: title, style: .list) {
                if let account {
                    MailSenderAvatar(sender: account.email.rawValue, displayName: account.displayName, size: 28)
                        .accessibilityHidden(true)
                } else {
                    Image(systemName: "person.2.circle.fill")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxl))
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .accessibilityHidden(true)
                }
            } accessory: {
                PlainpostRowCheckmark(isOn: offersScopeChoice && scope == value)
            }
        }
        .accessibilityAddTraits(scope == value ? .isSelected : [])
        .accessibilityIdentifier("mail.accounts.\(id)")
    }
}
#endif
