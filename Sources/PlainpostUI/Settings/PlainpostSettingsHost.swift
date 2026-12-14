import Foundation
import PlainpostAccountRuntime
import PlainpostCore
import SwiftUI

/// Pieces of Settings that only the host app can build: the Node-account page, the Node mail
/// list and the moves to the Sync Node.
public struct PlainpostSettingsHost: Sendable {
    public var nodeMailAccounts: [NodeMailAccount] = []
    public var useSyncNodeForAccount: (@MainActor (AccountID) -> Void)?
    /// The Sync Node page's "Move All Accounts to Sync Node"; nil where the host can't move
    /// accounts.
    public var syncNodeAccountMove: SyncNodeAccountMoveModel?
    /// The Sync Node page's list of the Node's mail accounts and how each is doing.
    public var syncNodeAccounts: SyncNodeAccountsModel?
    /// Sign In Again for a Gmail account the Node can't sign in to; nil where the host can't
    /// run it.
    public var syncNodeSignInAgain: SyncNodeSignInAgainModel?
    /// When this device last mirrored the Sync Node an account syncs through without a
    /// failure; nil before the first pass or for a Direct account.
    public var syncNodeLastSyncedAt: (@MainActor @Sendable (AccountID) async -> Date?)?
    /// The Sync Node page of a device in a Node account, and the entry points (Set Up a Sync
    /// Node, Join with a Code) for a device with none; nil where the host has no Node-account
    /// runner.
    public var nodeAccountPage: NodeAccountPageModel?
    /// Settings › Signatures' library; nil where the host has none.
    public var signatures: SignaturesViewModel?
    /// Turning on Plainpost Sync, its start-over banner and Settings › Plainpost Sync; nil where
    /// the host has none.
    public var plainpostSync: PlainpostSyncModel?
    /// "Connect Google Calendar" for a Direct Google account's calendar (SPEC-H 8.1): which accounts are Google
    /// accounts, and Google's calendar-only consent. Nil where the host can't ask Google.
    public var calendarGoogleConsent: CalendarGoogleConsent?
    /// The Go mail core's directory (`Core/` beside the app database), whose crash reports and fault logs
    /// Settings › Advanced › Mail Engine shows and shares (FFI-3); nil where the host has none.
    public var coreDiagnosticsDirectory: URL?
    /// Settings › Privacy › Connected clients: the MCP clients the person approved, over the service's core channel
    /// (agent-actions slice 7). Mac only: MCP and the CLI don't exist on the iPhone, so its host leaves it nil.
    public var mcpClients: MCPClientsModel?
    public init() {}
}

private struct PlainpostSettingsHostKey: EnvironmentKey {
    static let defaultValue = PlainpostSettingsHost()
}

public extension EnvironmentValues {
    var plainpostSettingsHost: PlainpostSettingsHost {
        get { self[PlainpostSettingsHostKey.self] }
        set { self[PlainpostSettingsHostKey.self] = newValue }
    }
}

public extension View {
    func plainpostSettingsHost(_ host: PlainpostSettingsHost) -> some View {
        environment(\.plainpostSettingsHost, host)
    }
}
