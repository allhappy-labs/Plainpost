// Design-snapshot fixtures for the Settings "Sync Node" page and a Node-backed mail
// account page. The Sync Node page runs over an inert runner that answers every
// command with one fixed state, so no Sync Node is needed. Part of the
// PlainpostDesignSnapshot target only; no product code depends on this file.
import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostNodeTransport
import PlainpostServiceIPC
import SwiftUI
@_spi(DesignPreview) import PlainpostUI

/// Answers every Node-account command with `state`.
private struct DesignNodeTrustRunner: PlainpostNodeTrustPerforming {
    let state: PlainpostNodeAccountState

    func performNodeTrustCommand(_ command: PlainpostNodeTrustCommand) async throws -> PlainpostNodeTrustReply {
        PlainpostNodeTrustReply(state: state)
    }
}

/// An empty Server Setup slot.
private struct DesignProfileStore: SyncNodeBootstrapProfileStoring {
    func load() throws -> SyncNodeBootstrapProfile? { nil }
    func importProfile(_ profile: SyncNodeBootstrapProfile) throws {}
    func retire(expectedCapabilityID: Data) throws {}
}

/// A Sync Node page model in `state`, loaded.
@MainActor
func syncNodePage(_ state: PlainpostNodeAccountState) async -> NodeAccountPageModel {
    let page = NodeAccountPageModel(dependencies: .init(
        performer: DesignNodeTrustRunner(state: state),
        authenticator: NoopLocalApprovalAuthenticator(),
        deviceLabel: "Olha’s MacBook Pro",
        profileStore: DesignProfileStore()
    ))
    await page.refresh()
    return page
}

/// A device whose membership went missing with its Node-backed accounts kept: Reconnect is offered.
let designNodeAccountMissing: PlainpostNodeAccountState = {
    var state = PlainpostNodeAccountState.none
    state.membershipMissing = true
    state.membershipMissingSince = Date(timeIntervalSince1970: 1_794_474_611)
    return state
}()

/// This Mac and an iPhone in a Node account, as the Devices list shows them.
let designNodeAccountMember = PlainpostNodeAccountState(
    membership: .member, hasSession: true, host: "node.example.ts.net",
    devices: [
        .init(id: "d1", platform: "macos", label: "Olha’s MacBook Pro", isThisDevice: true),
        .init(id: "d2", platform: "ios", label: "Olha’s iPhone", isThisDevice: false),
    ],
    sync: .current
)

@MainActor
func syncNodeStatusViewModel(reachability: String = "reachable") throws -> SyncNodeSettingsViewModel {
    SyncNodeSettingsViewModel(
        snapshot: SyncNodeSettingsSnapshot(
            version: "node-9.4.1", reachability: reachability, syncLag: "2s",
            storage: "1500000000/10000000000 bytes", provider: "gmail-identity",
            mailboxAssignments: ["Inbox"], backup: "verified",
            endpoint: "https://node.example", updateStatus: "Current"
        ),
        // Only to make `canOperate` true, so Status shows its Last Backup row
        // and the page offers Erase Sync Node; never invoked in a snapshot.
        operationsController: SyncNodeOperationsController(client: DesignInertOperationsClient())
    )
}

private struct DesignInertOperationsClient: SyncNodeOperationsClient {
    func status() async throws -> SyncNodeStatus { throw AccountRuntimeError.secretUnavailable }
    func backup() async throws -> SyncNodeStatus { throw AccountRuntimeError.secretUnavailable }
}

/// The Sync Node Settings page, with the sidebar beside it (Settings always
/// composes both).
@MainActor
func syncNodeSettingsPreview(page: NodeAccountPageModel, nodeSettings: SyncNodeSettingsViewModel? = nil) -> AnyView {
    let accountSetup = AccountSetupViewModel.connectedPreview()
    var host = PlainpostSettingsHost()
    host.nodeAccountPage = page
    return AnyView(
        SettingsWorkspace(
            selection: .constant(.section(.syncNode)),
            accountSetup: accountSetup,
            nodeSettings: nodeSettings,
            aiProviderSettings: .preview(),
            aiIndexStatus: InboxViewModel.designPreview().aiIndexStatus,
            auditLog: .preview(),
            mailRules: .preview(),
            mailLabels: .preview(),
            maintenance: .preview(accountSetup: accountSetup)
        )
        .plainpostSettingsHost(host)
    )
}

/// A Node-backed mail account's own settings page (`NodeAccountSettingsPage`,
/// reached through the `.nodeAccount` destination and the settings host).
@MainActor
func nodeAccountPreview(state: NodeSyncMailAccountState) -> AnyView {
    guard let mailboxID = LogicalMailboxID(rawValue: Data(repeating: 0x5A, count: 32)) else {
        return AnyView(Text("Could not build a design LogicalMailboxID"))
    }
    let account = NodeMailAccount(
        logicalMailboxID: mailboxID,
        providerIdentity: "oleh@example.com",
        providerKind: "gmail",
        isPrimary: true,
        state: state,
        mailboxes: [
            SyncNodeProviderMailbox(displayName: "Inbox", mailboxHandle: "INBOX", role: "inbox", logicalMailboxID: mailboxID)
        ]
    )
    let accountSetup = AccountSetupViewModel.connectedPreview()
    var host = PlainpostSettingsHost()
    host.nodeMailAccounts = [account]
    return AnyView(
        SettingsWorkspace(
            selection: .constant(.nodeAccount(mailboxID)),
            accountSetup: accountSetup,
            aiProviderSettings: .preview(),
            aiIndexStatus: InboxViewModel.designPreview().aiIndexStatus,
            auditLog: .preview(),
            mailRules: .preview(),
            mailLabels: .preview(),
            maintenance: .preview(accountSetup: accountSetup)
        )
        .plainpostSettingsHost(host)
    )
}
