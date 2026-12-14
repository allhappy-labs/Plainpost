import PlainpostAccountRuntime
import PlainpostCore
import PlainpostNodeTransport
import SwiftUI

/// A mail account the Sync Node owns: read-only, since the Node manages its sign-in and sync,
/// except Sign In Again for a Gmail account the Node can no longer sign in to.
struct NodeAccountSettingsPage: View {
    let account: NodeMailAccount
    @Environment(\.plainpostSettingsHost) private var host

    var body: some View {
        PlainpostForm(layout: .page) {
            // The same header as a direct account's page.
            AccountPageHeaderSection(heading: SettingsAccountHeading(
                title: account.providerIdentity,
                subtitle: "\(SettingsAccountRow.providerName(nodeAccount: account)) · Via \(NodeWording.current.productName)"))
            FormSection("Sync", footer: Self.footer(account.state)) {
                let health = SyncNodeAccountHealth(account.state)
                let status = FormRow("Status") {
                    FormStatus(health.statusKind, health.title)
                        .accessibilityIdentifier("settings.node-account.status")
                }
                if let nodeAccounts = host.syncNodeAccounts, let signInAgain = host.syncNodeSignInAgain {
                    SyncNodeSignInAgainControl(email: account.providerIdentity, nodeAccounts: nodeAccounts, model: signInAgain) {
                        status
                    }
                } else {
                    status
                }
            }
        }
        .task { await host.syncNodeAccounts?.refresh() }
    }

    /// The same on both platforms and the same words as the Sync Node page's account list.
    static func footer(_ state: NodeSyncMailAccountState) -> String? {
        SyncNodeAccountHealth(state).detail
    }

    static func status(_ state: NodeSyncMailAccountState) -> String {
        SyncNodeAccountHealth(state).title
    }
}
